package manage

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"reflect"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	catalogwire "github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/catalogrules"
	"github.com/open-rails/openrails/internal/catalogrules/syntax"
	"github.com/open-rails/openrails/internal/currency"
	"github.com/open-rails/openrails/internal/history"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/idempotency"
	"github.com/open-rails/openrails/internal/modules/ledger"
	"github.com/open-rails/openrails/internal/shared/apperr"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

const applyCatalogOperation = "catalog_documents.apply"

type catalogApplyReplay struct {
	Digest  string                             `json:"digest"`
	Receipt *billing.CatalogApplicationReceipt `json:"receipt"`
}

// ApplyCatalog applies a catalog document: each object it declares is made
// to match it, whole, and each live product and price key it does not
// declare is archived. Nothing is written to a provider's catalog: provider
// prices are read from their provider, and the only provider write publishes
// the Solana plan a recurring price of ours sells on, before local mutation.
// Objects apply independently: one that fails is named in the receipt's
// Failed, and the call answers the receipt with a *CatalogApplyError. A
// merchant whose catalog is the dashboard's refuses it.
func (s *Service) ApplyCatalog(ctx context.Context, document catalogwire.Application) (*billing.CatalogApplicationReceipt, error) {
	if err := document.Validate(); err != nil {
		return nil, apperr.New(http.StatusBadRequest, billing.CodeInvalidRequestBody, err.Error())
	}
	return s.applyCatalog(ctx, document, "", nil, "")
}

// ApplyCatalogWithKey applies a catalog document under idempotencyKey when
// non-empty: a retry with the same key and document replays its receipt; the
// same key with another document is refused with idempotency_key_reused.
func (s *Service) ApplyCatalogWithKey(ctx context.Context, idempotencyKey string, document catalogwire.Application) (*billing.CatalogApplicationReceipt, error) {
	key := strings.TrimSpace(idempotencyKey)
	if key == "" {
		return s.ApplyCatalog(ctx, document)
	}
	key, err := idempotency.RequireKey(key)
	if err != nil {
		return nil, err
	}
	if err := document.Validate(); err != nil {
		return nil, apperr.New(http.StatusBadRequest, billing.CodeInvalidRequestBody, err.Error())
	}
	if s == nil || s.rt.Idempotency == nil {
		return nil, apperr.New(http.StatusServiceUnavailable, billing.CodeServiceUnavailable, "catalog apply unavailable")
	}
	sum, err := document.CanonicalDigest()
	if err != nil {
		return nil, apperr.New(http.StatusBadRequest, billing.CodeInvalidRequestBody, err.Error())
	}
	digest := hex.EncodeToString(sum[:])
	claim, rec, err := s.rt.Idempotency.Begin(ctx, applyCatalogOperation, key)
	if err != nil {
		return nil, fmt.Errorf("claim idempotency key: %w", err)
	}
	if claim == nil {
		if rec == nil || rec.Status != idempotency.StatusSucceeded {
			return nil, apperr.New(http.StatusConflict, billing.CodeIdempotencyKeyInUse, "request with this Idempotency-Key is in progress")
		}
		var first catalogApplyReplay
		if err := json.Unmarshal(rec.Result, &first); err != nil {
			return nil, fmt.Errorf("read idempotency key: %w", err)
		}
		if first.Digest != digest {
			return nil, apperr.New(http.StatusUnprocessableEntity, billing.CodeIdempotencyKeyReused, "the Idempotency-Key was first sent with another catalog document")
		}
		if len(first.Receipt.Failed) > 0 {
			return first.Receipt, &CatalogApplyError{Receipt: first.Receipt}
		}
		return first.Receipt, nil
	}
	work, stop := claim.Hold(ctx)
	receipt, err := s.applyCatalog(work, document, "", claim, digest)
	stop()
	var failed *CatalogApplyError
	if err != nil && !errors.As(err, &failed) {
		_ = claim.Fail(ctx, err)
	}
	return receipt, err
}

// ApplyOperatorCatalog applies a catalog file for trusted operator tooling,
// which carries no verified identity. Its substantive changes are admitted on
// the merchant's autonomous budget.
func (s *Service) ApplyOperatorCatalog(ctx context.Context, document catalogwire.Application) (*billing.CatalogApplicationReceipt, error) {
	return s.applyCatalog(history.WithSource(ctx, billing.LogSourceCLI), document, "operator_catalog", nil, "")
}

func (s *Service) applyCatalog(ctx context.Context, params catalogwire.Application, origin string, claim *idempotency.Claim, requestDigest string) (*billing.CatalogApplicationReceipt, error) {
	if err := params.Validate(); err != nil {
		return nil, apperr.Invalidf("%s", err)
	}
	// The operator path does not cross HTTP. Freeze the same bounded wire
	// representation so nested billing normalization cannot mutate its caller,
	// and explicit nil collections have exactly the remote transport semantics.
	wire, err := json.Marshal(params)
	if err != nil {
		return nil, apperr.Invalidf("%s", err)
	}
	normalized, err := catalogwire.ParseApplicationJSON(wire)
	if err != nil {
		return nil, apperr.Invalidf("%s", err)
	}
	params = *normalized
	// Refused at its own path in the document, before any terms are read.
	if err := s.checkCatalogUnits(ctx, params); err != nil {
		return nil, err
	}
	reg, err := s.merchantUnits(ctx)
	if err != nil {
		return nil, err
	}
	for _, productKey := range slices.Sorted(maps.Keys(params.Products)) {
		product := params.Products[productKey]
		for _, key := range slices.Sorted(maps.Keys(product.Prices)) {
			price := product.Prices[key]
			for i, entry := range price.Schedule {
				code := catalogwire.Currency(moneyutil.NormalizeCurrency(string(entry.Currency.Value)))
				stored, err := meteredTerms(reg, billing.CreatePriceParams{Key: key, Kind: price.Kind, Currency: code, Metered: entry.Metered})
				if err != nil {
					return nil, fmt.Errorf("product %q price %q schedule[%d]: %w", productKey, key, i, err)
				}
				price.Schedule[i].Metered, err = stored.Wire(reg, code)
				if err != nil {
					return nil, err
				}
				if entry.Currency.Set {
					price.Schedule[i].Currency = catalogwire.Value(code)
				}
			}
			if price.Metered == nil {
				continue
			}
			stored, err := meteredTerms(reg, billing.CreatePriceParams{
				Key: key, Kind: price.Kind, Currency: price.Currency.Value, Metered: price.Metered,
			})
			if err == nil {
				price.Metered, err = stored.Wire(reg, price.Currency.Value)
			}
			if err != nil {
				return nil, fmt.Errorf("product %q price %q: %w", productKey, key, err)
			}
			product.Prices[key] = price
		}
	}
	digest, err := params.CanonicalDigest()
	if err != nil {
		return nil, err
	}
	scales, err := s.normalizeDocumentAmounts(ctx, &params)
	if err != nil {
		return nil, err
	}
	id := fmt.Sprintf("sha256:%x", digest)
	applier := *s
	applier.catalog.applying = true
	for attempt := 1; ; attempt++ {
		prepared, err := applier.prepareCatalogApplication(ctx, params)
		if err != nil {
			return nil, err
		}
		receipt, err := catalogCommandOnce(ctx, &applier, "catalog/application", params, origin, applicationAdmissionPlan(prepared), func(ctx context.Context, s *Service) (*billing.CatalogApplicationReceipt, error) {
			return s.commitCatalogApplication(ctx, id, params, prepared, scales, claim, requestDigest)
		})
		if errors.Is(err, errCatalogSnapshotMoved) {
			if attempt == maxCatalogSnapshotAttempts {
				return nil, apperr.New(409, billing.CodeCatalogRevisionConflict, "catalog kept changing during the declarative application; retry")
			}
			continue
		}
		if err == nil && len(receipt.Failed) > 0 {
			return receipt, &CatalogApplyError{Receipt: receipt}
		}
		return receipt, err
	}
}

// A concurrent catalog edit invalidates prepared provider references. Retry
// from a fresh snapshot.
var errCatalogSnapshotMoved = errors.New("catalog changed after preparation")

const maxCatalogSnapshotAttempts = 3

// commitCatalogApplication applies the declarations approved from the same
// locked snapshot, each object in a savepoint of its own.
func (s *Service) commitCatalogApplication(ctx context.Context, id string, document catalogwire.Application, prepared *catalogApplicationPreparation, scales map[string]int, claim *idempotency.Claim, requestDigest string) (*billing.CatalogApplicationReceipt, error) {
	return catalogMutation(ctx, s, func(ctx context.Context, scoped *Service) (*billing.CatalogApplicationReceipt, error) {
		mid, err := merchant.Require(ctx)
		if err != nil {
			return nil, err
		}
		q := scoped.catalogDatabase().Gen(ctx)
		revision, err := q.GetCatalogRevision(ctx, mid.UUID())
		if err != nil {
			return nil, err
		}
		// Prepared links and accounts describe the snapshot at that revision.
		if revision != prepared.revision {
			return nil, errCatalogSnapshotMoved
		}
		if err := scoped.revalidateCatalogApplicationProviders(ctx, prepared); err != nil {
			return nil, err
		}
		plan := prepared.plan
		// A settings edit that removes a unit also takes this lock.
		if err := scoped.checkCatalogUnits(ctx, document); err != nil {
			return nil, err
		}
		if err := scoped.sameUnitScales(ctx, scales); err != nil {
			return nil, err
		}
		if err := q.SetCatalogBatchMerchant(ctx, mid.String()); err != nil {
			return nil, err
		}
		scoped.catalog.localOnly = true
		scoped.catalog.preparedLinks = prepared.links
		scoped.catalog.preparedProviders = prepared.providers
		receipt := &billing.CatalogApplicationReceipt{ApplicationID: id, BaseRevision: revision,
			EntitlementChanges: []billing.EntitlementChange{}, Changes: []billing.CatalogChange{}, Failed: prepared.failed, Warnings: prepared.warnings}
		scoped.catalog.applicationID = receipt.ApplicationID
		scoped.catalog.keyChanges = &receipt.EntitlementChanges
		if pairs := plan.document.EntitlementReplacements; len(pairs) > 0 {
			replacements := catalogObject{kind: billing.CatalogObjectEntitlementReplacements, key: "entitlement_replacements"}
			if _, err := scoped.applyCatalogObject(ctx, receipt, replacements, func(ctx context.Context, s *Service) error {
				return s.replaceEntitlements(ctx, pairs, receipt)
			}); err != nil {
				return nil, err
			}
		}
		meters, err := scoped.applyCatalogMeters(ctx, plan.document.Meters, receipt)
		if err != nil {
			return nil, err
		}
		if err := scoped.lockApplicationSchedules(ctx, q, mid.UUID(), plan); err != nil {
			return nil, err
		}
		// What leaves sale goes first: what takes its place, such as a
		// product's one live price on a meter, finds it free.
		if err := scoped.archiveUndeclared(ctx, plan.archive, receipt); err != nil {
			return nil, err
		}
		if err := scoped.applyCatalogProducts(ctx, plan, receipt); err != nil {
			return nil, err
		}
		if err := scoped.applyCatalogAllowances(ctx, plan.document, receipt); err != nil {
			return nil, err
		}
		if err := scoped.applyCatalogGrants(ctx, plan.document, receipt); err != nil {
			return nil, err
		}
		for _, meter := range meters {
			if err := ledger.ValidateMeteredPriceForMeter(ctx, q, mid.UUID(), meter); err != nil {
				if errors.Is(err, ledger.ErrMeterPriceConflict) {
					return nil, apperr.New(409, billing.CodeMeterPriceConflict, err.Error()).WithParam("meters." + meter.Key)
				}
				return nil, err
			}
		}
		after, err := scoped.catalogState(ctx, q, mid.UUID())
		if err != nil {
			return nil, err
		}
		changes, err := catalogApplyChanges(ctx, q, mid.UUID(), scoped.catalog.before, after)
		if err != nil {
			return nil, err
		}
		receipt.Changes = changes
		receipt.ProductsChanged, receipt.PricesChanged = 0, 0
		for _, change := range changes {
			switch change.Object {
			case billing.CatalogObjectProduct:
				receipt.ProductsChanged++
			case billing.CatalogObjectPrice:
				receipt.PricesChanged++
			}
		}
		receipt.AppliedRevision = revision
		if len(changes) > 0 {
			if receipt.AppliedRevision, err = q.AdvanceCatalogRevision(ctx, mid.UUID()); err != nil {
				return nil, err
			}
		}
		if err := q.SetCatalogBatchMerchant(ctx, ""); err != nil {
			return nil, err
		}
		if claim != nil {
			stored, err := json.Marshal(catalogApplyReplay{Digest: requestDigest, Receipt: receipt})
			if err != nil {
				return nil, err
			}
			if err := claim.CompleteInTx(ctx, scoped.catalogDatabase().Tx(), stored); err != nil {
				return nil, fmt.Errorf("settle idempotency key: %w", err)
			}
		}
		return receipt, nil
	})
}

// applyCatalogObject writes one object of a document in a savepoint of the
// application's transaction. A write that refuses it (or would let two
// recurring products grant one key) rolls back that object alone and fails
// it in the receipt; the others apply. Any other error aborts the whole.
func (s *Service) applyCatalogObject(ctx context.Context, receipt *billing.CatalogApplicationReceipt, obj catalogObject, write func(context.Context, *Service) error) (bool, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return false, err
	}
	keyChanges := len(*s.catalog.keyChanges)
	inner := *s
	err = s.catalog.tx.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		inner.catalog.tx = s.catalog.tx.NewWithPgxTx(tx)
		q := inner.catalog.tx.Gen(ctx)
		overlaps, err := readCatalogOverlaps(ctx, q, mid.UUID(), false)
		if err != nil {
			return err
		}
		if err := write(ctx, &inner); err != nil {
			return err
		}
		return overlaps.refuseNew(ctx, q, mid.UUID())
	})
	if err == nil {
		s.catalog.renames = inner.catalog.renames
		return true, nil
	}
	*s.catalog.keyChanges = (*s.catalog.keyChanges)[:keyChanges]
	if code, _ := billing.ErrorCodeFrom(err); code == billing.CodeMeteredPriceOverlap || !isRefusal(err) {
		return false, err
	}
	receipt.Failed = append(receipt.Failed, catalogFailure(obj, err))
	return false, nil
}

func catalogFailure(obj catalogObject, err error) billing.CatalogFailure {
	return billing.CatalogFailure{Object: obj.kind, Key: obj.ownKey(), ProductKey: obj.productKey(), Message: err.Error()}
}

func (s *Service) applyCatalogProducts(ctx context.Context, plan catalogPlan, receipt *billing.CatalogApplicationReceipt) error {
	params := plan.document
	// Enumerate all pages without public active/tier filtering. The merchant lock
	// makes the stable pagination snapshot safe while the eventual apply mutates it.
	existing := map[string]*billing.Product{}
	for cursor := ""; ; {
		page, err := s.listProducts(ctx, billing.ProductListParams{PageRequest: billing.PageRequest{Limit: billing.MaxPageLimit, Cursor: cursor}})
		if err != nil {
			return err
		}
		for i := range page.Items {
			p := page.Items[i]
			existing[p.Key] = &p
		}
		if page.Next == "" {
			break
		}
		cursor = page.Next
	}
	keys := slices.Sorted(maps.Keys(params.Products))
	written := map[string]*billing.Product{}
	for _, key := range keys {
		decl := params.Products[key]
		p := existing[key]
		if plan.fields[key] {
			if _, err := s.applyCatalogObject(ctx, receipt, productObject(key), func(ctx context.Context, s *Service) error {
				written, err := s.writeCatalogProduct(ctx, p, key, decl)
				if err == nil {
					p = written
				}
				return err
			}); err != nil {
				return err
			}
		}
		if p == nil {
			for _, name := range slices.Sorted(maps.Keys(decl.Prices)) {
				receipt.Failed = append(receipt.Failed, catalogFailure(priceObject(key, name), fmt.Errorf("its product %q did not apply", key)))
			}
			for _, name := range slices.Sorted(maps.Keys(decl.ProviderPrices)) {
				receipt.Failed = append(receipt.Failed, catalogFailure(priceObject(key, name), fmt.Errorf("its product %q did not apply", key)))
			}
			continue
		}
		written[key] = p
	}
	// Prices declared archived go first, as undeclared ones do.
	for _, archived := range []bool{true, false} {
		for _, key := range slices.Sorted(maps.Keys(written)) {
			decl := params.Products[key]
			ours := maps.Clone(decl.Prices)
			maps.DeleteFunc(ours, func(_ string, p catalogwire.ApplyPrice) bool { return p.Archived.Value != archived })
			providers := maps.Clone(decl.ProviderPrices)
			maps.DeleteFunc(providers, func(_ string, p catalogwire.ApplyProviderPrice) bool { return p.Archived.Value != archived })
			if err := s.applyCatalogPrices(ctx, written[key], ours, receipt); err != nil {
				return err
			}
			if err := s.applyCatalogProviderPrices(ctx, written[key], providers, receipt); err != nil {
				return err
			}
		}
	}
	return nil
}

// archiveUndeclared archives the live products and price keys the document
// does not declare, each alone.
func (s *Service) archiveUndeclared(ctx context.Context, archive []catalogObject, receipt *billing.CatalogApplicationReceipt) error {
	for _, obj := range archive {
		st := s.catalog.before[obj]
		if st == nil {
			continue
		}
		if _, err := s.applyCatalogObject(ctx, receipt, obj, func(ctx context.Context, s *Service) error {
			if obj.kind == billing.CatalogObjectProduct {
				archived := true
				_, err := s.patchProduct(ctx, billing.ProductID(st.productID), UpdateProductRequest{Archived: &archived, SkipRailSync: true})
				return err
			}
			if len(st.schedule) > 0 {
				products, err := s.requireProductService()
				if err != nil {
					return err
				}
				product, err := products.GetByID(ctx, st.productID)
				if err != nil {
					return err
				}
				return s.applyMeteredSchedule(ctx, product, obj.priceKey, catalogwire.ApplyPrice{Kind: catalogwire.PriceMetered, Archived: catalogwire.Value(true)})
			}
			_, err := s.DeactivatePrice(ctx, st.publicID)
			return err
		}); err != nil {
			return err
		}
	}
	return nil
}

// writeCatalogProduct creates the product key names, or makes p its
// declaration, whole.
func (s *Service) writeCatalogProduct(ctx context.Context, p *billing.Product, key string, decl catalogwire.ApplyProduct) (*billing.Product, error) {
	entitlements, err := syntax.NormalizeEntitlements(decl.Entitlements.Value)
	if err != nil {
		return nil, apperr.Invalidf("%s", err)
	}
	required, err := syntax.NormalizeRequiredEntitlements(decl.RequiredEntitlements.Value)
	if err != nil {
		return nil, apperr.Invalidf("%s", err)
	}
	// An omitted list is empty: a product's update refuses a null one.
	entitlements, required = append([]string{}, entitlements...), append([]string{}, required...)
	var credit *catalogwire.CreditGrantSpec
	if decl.CreditGrant.Set && !decl.CreditGrant.Null {
		credit = &decl.CreditGrant.Value
	}
	var tierGroup *string
	if decl.TierGroup.Value != "" {
		tierGroup = &decl.TierGroup.Value
	}
	var shipProfile *string
	if decl.ShippingProfile.Set && !decl.ShippingProfile.Null && strings.TrimSpace(decl.ShippingProfile.Value) != "" {
		v := strings.TrimSpace(decl.ShippingProfile.Value)
		shipProfile = &v
	}
	var shipSpec *catalogwire.ShippingSpec
	if decl.ShippingSpec.Set && !decl.ShippingSpec.Null {
		v := decl.ShippingSpec.Value
		shipSpec = &v
	}
	if p == nil {
		p, err = s.CreateProduct(ctx, billing.CreateProductParams{Key: key, DisplayName: decl.DisplayName.Value, Description: decl.Description.Value, Archived: decl.Archived.Value,
			TierGroup: tierGroup, TierRank: decl.TierRank.Value, Ownership: decl.Ownership.Value, ShippingProfile: shipProfile, ShippingSpec: shipSpec, Entitlements: entitlements, RequiredEntitlements: required, CreditGrant: credit})
	} else {
		req := UpdateProductRequest{SkipRailSync: true, DeferCreditPriceValidation: true,
			DisplayName: &decl.DisplayName.Value, Description: &decl.Description.Value, TierRank: &decl.TierRank.Value, Archived: &decl.Archived.Value,
			SetOwnership: true, Ownership: decl.Ownership.Value, SetShippingProfile: true, ShippingProfile: shipProfile, SetShippingSpec: true, ShippingSpec: shipSpec,
			SetEntitlements: true, Entitlements: entitlements,
			SetRequiredEntitlements: true, RequiredEntitlements: required, SetCreditGrant: true, CreditGrant: credit, SetTierGroup: true, TierGroup: tierGroup}
		if productApplicationChanges(p, req) {
			p, err = s.patchProduct(ctx, p.ID, req)
		}
	}
	if err != nil {
		return nil, err
	}
	if !p.Archived {
		if err := s.validateProductCreditUpdate(ctx, p.ID, wireCreditSale(p.CreditGrant)); err != nil {
			return nil, err
		}
	}
	return p, nil
}

func declaredOwnership(p *billing.Product) catalogwire.Ownership {
	if p.Ownership == nil {
		return ""
	}
	return *p.Ownership
}

func productApplicationChanges(p *billing.Product, r UpdateProductRequest) bool {
	return r.SetCreditGrant && !reflect.DeepEqual(r.CreditGrant, p.CreditGrant) || r.DisplayName != nil && *r.DisplayName != p.DisplayName || r.Description != nil && *r.Description != p.Description || r.TierRank != nil && *r.TierRank != p.TierRank || r.SetOwnership && r.Ownership != declaredOwnership(p) || r.SetShippingProfile && !reflect.DeepEqual(r.ShippingProfile, p.ShippingProfile) || r.SetShippingSpec && !reflect.DeepEqual(r.ShippingSpec, p.ShippingSpec) || r.Archived != nil && *r.Archived != p.Archived || r.SetTierGroup && !reflect.DeepEqual(r.TierGroup, p.TierGroup) || r.SetEntitlements && !slices.Equal(r.Entitlements, p.Entitlements) || r.SetRequiredEntitlements && !slices.Equal(r.RequiredEntitlements, p.RequiredEntitlements)
}

func (s *Service) applyCatalogPrices(ctx context.Context, product *billing.Product, declarations map[string]catalogwire.ApplyPrice, receipt *billing.CatalogApplicationReceipt) error {
	if len(declarations) == 0 {
		return nil
	}
	prices, err := s.ListPricesByProduct(ctx, product.ID, false)
	if err != nil {
		return err
	}
	byKey := map[string][]billing.Price{}
	byID := map[string]billing.Price{}
	for _, p := range prices {
		byKey[p.Key] = append(byKey[p.Key], p)
		byID[p.ID.String()] = p
	}
	for _, key := range slices.Sorted(maps.Keys(declarations)) {
		if _, err := s.applyCatalogObject(ctx, receipt, priceObject(product.Key, key), func(ctx context.Context, s *Service) error {
			return s.applyDeclaredPrice(ctx, product, key, declarations[key], byKey, byID)
		}); err != nil {
			return err
		}
	}
	return nil
}

// applyDeclaredPrice makes a price key of ours its declaration: a version
// with the declared terms, with its links, methods and archived state.
func (s *Service) applyDeclaredPrice(ctx context.Context, product *billing.Product, key string, decl catalogwire.ApplyPrice, byKey map[string][]billing.Price, byID map[string]billing.Price) error {
	if decl.Kind == catalogwire.PriceMetered {
		products, err := s.requireProductService()
		if err != nil {
			return err
		}
		stored, err := products.GetByID(ctx, product.ID.UUID())
		if err != nil {
			return err
		}
		return s.applyMeteredSchedule(ctx, stored, key, decl)
	}
	reg, err := s.registryFor(ctx, string(decl.Currency.Value))
	if err != nil {
		return err
	}
	current, req, err := catalogApplicationPriceRequest(reg, product, key, decl, byKey, byID)
	if err != nil {
		return err
	}
	preparedLinks, ok := s.catalog.preparedLinks[[2]string{product.Key, key}]
	if !ok {
		return fmt.Errorf("price %q has no prepared application state", key)
	}
	if current == nil {
		_, err := s.commandCreatePrice(ctx, req)
		return err
	}
	prices, err := s.requirePriceService()
	if err != nil {
		return err
	}
	stored, err := prices.GetByPublicID(ctx, current.ID)
	if err != nil {
		return err
	}
	if !sameCatalogLinks(stored.PSPLinks, preparedLinks) {
		if err := prices.UpdatePSPLinks(ctx, stored.ID, preparedLinks); err != nil {
			return err
		}
	}
	if !slices.Equal(stored.SellVia, req.SellVia) {
		if err := prices.SetSellVia(ctx, stored.ID, req.SellVia); err != nil {
			return err
		}
	}
	if current.Archived != req.Archived {
		if req.Archived {
			_, err = s.DeactivatePrice(ctx, current.ID)
		} else {
			_, err = s.ActivatePrice(ctx, current.ID)
		}
	}
	return err
}

// applyCatalogProviderPrices writes the prepared provider prices of a product.
func (s *Service) applyCatalogProviderPrices(ctx context.Context, product *billing.Product, declarations map[string]catalogwire.ApplyProviderPrice, receipt *billing.CatalogApplicationReceipt) error {
	if len(declarations) == 0 {
		return nil
	}
	products, err := s.requireProductService()
	if err != nil {
		return err
	}
	stored, err := products.GetByID(ctx, product.ID.UUID())
	if err != nil {
		return productLookup(err)
	}
	for _, key := range slices.Sorted(maps.Keys(declarations)) {
		prepared, ok := s.catalog.preparedProviders[[2]string{product.Key, key}]
		if !ok {
			return fmt.Errorf("provider price %q has no prepared application state", key)
		}
		if _, err := s.applyCatalogObject(ctx, receipt, priceObject(product.Key, key), func(ctx context.Context, s *Service) error {
			_, _, err := s.writeProviderPrice(ctx, stored, prepared)
			return err
		}); err != nil {
			return err
		}
	}
	return nil
}

// withoutRefused is the document without the objects preparation failed: a
// price, or a product (keyed "") with its prices.
func withoutRefused(params catalogwire.Application, refused map[[2]string]bool) catalogwire.Application {
	if len(refused) == 0 {
		return params
	}
	products := make(map[string]catalogwire.ApplyProduct, len(params.Products))
	for key, product := range params.Products {
		if refused[[2]string{key, ""}] {
			continue
		}
		prices, providers := maps.Clone(product.Prices), maps.Clone(product.ProviderPrices)
		for ref := range refused {
			if ref[0] == key {
				delete(prices, ref[1])
				delete(providers, ref[1])
			}
		}
		product.Prices, product.ProviderPrices = prices, providers
		products[key] = product
	}
	params.Products = products
	return params
}

func (s *Service) applyCatalogMeters(ctx context.Context, declarations map[string]catalogwire.ApplyMeter, receipt *billing.CatalogApplicationReceipt) ([]catalogrules.Meter, error) {
	applied := make([]catalogrules.Meter, 0, len(declarations))
	for _, key := range slices.Sorted(maps.Keys(declarations)) {
		decl := declarations[key]
		meter := catalogrules.Meter{Key: key, EventType: decl.EventType.Value, ValueProperty: decl.ValueProperty.Value,
			Aggregation: decl.Aggregation.Value, Unit: decl.Unit.Value, Dimensions: decl.Dimensions.Value}
		ok, err := s.applyCatalogObject(ctx, receipt, meterObject(key), func(ctx context.Context, s *Service) error {
			err := s.ensureUsageMeter(ctx, meter, false)
			if errors.Is(err, ledger.ErrMeterInUse) {
				return apperr.New(http.StatusConflict, billing.CodeMeterInUse, fmt.Sprintf("meter %q has recorded usage and keeps its definition", key))
			}
			return err
		})
		if err != nil {
			return nil, err
		}
		if ok {
			applied = append(applied, meter)
		}
	}
	return applied, nil
}

// catalogApplicationPriceRequest is a price declaration's terms, whole, and
// the key's version that has them, if one does.
func catalogApplicationPriceRequest(reg currency.Registry, product *billing.Product, key string, decl catalogwire.ApplyPrice, byKey map[string][]billing.Price, byID map[string]billing.Price) (current *billing.Price, req billing.CreatePriceParams, err error) {
	if chain := byKey[key]; len(chain) > 0 && chain[0].Kind != decl.Kind {
		return nil, req, apperr.Invalidf("price key %q cannot change kind", key)
	}
	if product.Archived && decl.Archived.Set && !decl.Archived.Value {
		return nil, req, apperr.Invalidf("cannot explicitly activate price %q under archived product", key)
	}
	optional := func(f catalogwire.Field[int]) *int {
		if !f.Set || f.Null {
			return nil
		}
		return &f.Value
	}
	unitAmount := decl.UnitAmount.Value
	if unitAmount == "" {
		unitAmount = "0"
	}
	req = billing.CreatePriceParams{ProductID: product.ID, Key: key, Kind: catalogwire.PriceFixed, FixedPriceTerms: &billing.FixedPriceTerms{
		UnitAmount: unitAmount, AccessDurationHours: optional(decl.AccessDurationHours),
		BillingIntervalHours: optional(decl.BillingIntervalHours), BillingIntervalMonths: optional(decl.BillingIntervalMonths),
	}, Currency: catalogwire.Currency(ledger.NormalizeCurrency(string(decl.Currency.Value))), Archived: decl.Archived.Value}
	req.SellVia = decl.SellVia.Value
	if decl.CustomerAmount.Set && !decl.CustomerAmount.Null {
		req.CustomerAmount = &decl.CustomerAmount.Value
	}
	if decl.Quantity.Set && !decl.Quantity.Null {
		req.Quantity = &decl.Quantity.Value
	}
	// A recurring price's access follows its billing interval unless
	// declared; never forever.
	if (req.BillingIntervalHours != nil || req.BillingIntervalMonths != nil) && decl.AccessDurationHours.Set && decl.AccessDurationHours.Null {
		return nil, req, apperr.Invalidf("price %q: access_duration %s is for a one-off price; a recurring price's access follows its billing interval", key, catalogwire.AccessForever)
	}
	if req.BillingIntervalHours != nil && req.AccessDurationHours == nil {
		hours := *req.BillingIntervalHours
		req.AccessDurationHours = &hours
	}
	if decl.ID != "" {
		p, ok := byID[decl.ID]
		if !ok || p.Key != key || !samePriceTerms(p, req) {
			return nil, req, apperr.Invalidf("price id does not select this product/key and terms")
		}
		return &p, req, nil
	}
	// Terms are a version's identity: the version that has them, live or
	// archived, is the one the declaration names.
	for _, candidate := range byKey[key] {
		if samePriceTerms(candidate, req) {
			return &candidate, req, nil
		}
	}
	return nil, req, nil
}
