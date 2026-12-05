package service

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"sort"
	"strings"

	"github.com/google/uuid"
	"github.com/open-rails/openrails/billing"
	catalogwire "github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/merchants"
	"github.com/open-rails/openrails/internal/modules/solana/recurring"
	railreg "github.com/open-rails/openrails/internal/rails"
	"github.com/open-rails/openrails/internal/shared/apperr"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
	"github.com/open-rails/openrails/internal/shared/uuidutil"
)

// catalogApplicationPreparation is what a document needs from outside the
// catalog transaction: the Solana plans its recurring prices sell on, its
// provider prices' terms read from their providers, and the objects that
// failed or applied with a caveat.
type catalogApplicationPreparation struct {
	revision int64
	plan     catalogPlan
	// links are our prices' bindings: Solana plans, and those of superseded
	// PSPs kept by id.
	links     map[[2]string]map[string]map[string]string
	providers map[[2]string]*providerPrice
	accounts  map[uuid.UUID]merchants.PSPScope
	warnings  []billing.CatalogWarning
	failed    []billing.CatalogFailure
	// refused are the failed objects, by product key and price key ("" for
	// the product itself).
	refused map[[2]string]bool
	// solana are the Solana plans to publish once the application is
	// admitted, on solanaAccount.
	solana        []solanaPlanCheck
	solanaAccount *merchants.PSPScope
}

// publishesPlan reports a price whose Solana plan the application publishes.
func (p *catalogApplicationPreparation) publishesPlan(productKey, key string) bool {
	for _, check := range p.solana {
		if check.productKey == productKey && check.key == key {
			return true
		}
	}
	return false
}

// unpublished records a price whose Solana plan is not published: one that
// sells only on Solana fails, another sells without it.
func (p *catalogApplicationPreparation) unpublished(check solanaPlanCheck, err error) {
	reason := err.Error()
	if isNoCranker(err) {
		reason = "the deployment lists no solana.crankers to own its plan"
	}
	if check.solanaOnly {
		p.fail(check.productKey, check.key, fmt.Errorf("it sells only on Solana and cannot: %s", reason))
	} else {
		p.warn(check.productKey, check.key, "price %q of product %q is not sold on Solana: %s", check.key, check.productKey, reason)
	}
}

// solanaPublisher reports why the deployment cannot publish a Solana plan:
// a check that cannot publish is no admission target.
func (s *Service) solanaPublisher(ctx context.Context) error {
	if s.rt == nil || s.rt.SolanaPlanService == nil {
		return recurring.ErrNoCranker
	}
	_, err := s.rt.SolanaPlanService.Publisher(ctx)
	return err
}

// publishSolanaPlans publishes the prepared Solana plans. It runs after
// admission: a refused application spends nothing on chain.
func (s *Service) publishSolanaPlans(ctx context.Context, prepared *catalogApplicationPreparation) error {
	if len(prepared.solana) == 0 {
		return nil
	}
	ctx, release, err := s.pin(ctx)
	if err != nil {
		return err
	}
	defer release()
	account := prepared.solanaAccount
	for _, check := range prepared.solana {
		link, err := s.solanaPlanLink(ctx, solanaAccount{key: account.Key, id: account.ID}, check.request, check.priceID, nil)
		if err != nil {
			prepared.unpublished(check, err)
			continue
		}
		prepared.links[[2]string{check.productKey, check.key}][account.Key] = link
		prepared.accounts[account.ID] = *account
	}
	prepared.solana = nil
	prepared.plan.document = withoutRefused(prepared.plan.document, prepared.refused)
	return nil
}

// solanaPlanCheck is a recurring price of ours whose Solana plan the
// preparation finds or publishes.
type solanaPlanCheck struct {
	productKey, key string
	request         billing.CreatePriceParams
	priceID         uuid.UUID
	solanaOnly      bool
}

// providerPriceCheck is a declared provider price whose terms the
// preparation reads.
type providerPriceCheck struct {
	product *models.Product
	key     string
	decl    catalogwire.ApplyProviderPrice
	current *models.Price
}

func (p *catalogApplicationPreparation) warn(productKey, key string, format string, args ...any) {
	p.warnings = append(p.warnings, billing.CatalogWarning{Key: key, ProductKey: productKey, Message: fmt.Sprintf(format, args...)})
}

// fail leaves a price (or, keyed "", a product) out of the application.
func (p *catalogApplicationPreparation) fail(productKey, key string, err error) {
	obj := productObject(productKey)
	if key != "" {
		obj = priceObject(productKey, key)
	}
	p.failed = append(p.failed, catalogFailure(obj, err))
	p.refused[[2]string{productKey, key}] = true
}

// prepareCatalogApplication reads what the document needs from outside the
// catalog: its provider prices' terms, and the Solana plans of its recurring
// prices that need publishing, which publishSolanaPlans does after admission.
// Snapshot collection and the final commit each fence the merchant, but no
// transaction spans provider I/O, so a failed read or publish leaves the
// catalog untouched.
func (s *Service) prepareCatalogApplication(ctx context.Context, params catalogwire.Application) (*catalogApplicationPreparation, error) {
	var solanaChecks []solanaPlanCheck
	var providerChecks []providerPriceCheck
	var accounts []merchants.PSPScope
	prepared, err := catalogReadLocked(ctx, s, func(ctx context.Context, scoped *Service) (*catalogApplicationPreparation, error) {
		mid, err := merchant.Require(ctx)
		if err != nil {
			return nil, err
		}
		if err := scoped.refuseOtherWriter(); err != nil {
			return nil, err
		}
		q := scoped.catalogDatabase().Gen(ctx)
		revision, err := q.GetCatalogRevision(ctx, mid.UUID())
		if err != nil {
			return nil, err
		}
		out := &catalogApplicationPreparation{revision: revision, links: map[[2]string]map[string]map[string]string{},
			providers: map[[2]string]*providerPrice{}, accounts: map[uuid.UUID]merchants.PSPScope{}, warnings: []billing.CatalogWarning{},
			failed: []billing.CatalogFailure{}, refused: map[[2]string]bool{}}
		live, err := scoped.catalogState(ctx, q, mid.UUID())
		if err != nil {
			return nil, err
		}
		units, err := scoped.merchantUnits(ctx)
		if err != nil {
			return nil, err
		}
		out.plan, err = planCatalogApplication(params, live, scoped.rt.EventStore != nil, units)
		if err != nil {
			return nil, err
		}
		if err := scoped.refuseUsageCatalog(params); err != nil {
			return nil, err
		}
		params = out.plan.document
		if accounts, err = merchants.Of(scoped.catalogDatabase()).PSPScopes(ctx, mid); err != nil {
			return nil, err
		}
		for _, productKey := range slices.Sorted(maps.Keys(params.Products)) {
			declared := params.Products[productKey]
			product, err := scoped.GetProductByKey(ctx, productKey)
			if err != nil && !errors.Is(err, billing.ErrNotFound) {
				return nil, err
			}
			if product == nil {
				product = &billing.Product{ID: billing.ProductID(uuidutil.DeterministicID(uuidutil.DeterministicNamespace, mid.UUID().String(), productKey)), Key: productKey, DisplayName: declared.DisplayName.Value}
			}
			product.CreditGrant = nil
			if declared.CreditGrant.Set && !declared.CreditGrant.Null {
				product.CreditGrant = &declared.CreditGrant.Value
			}
			credit, err := normalizeCreditGrant(product.CreditGrant)
			if isRefusal(err) {
				out.fail(productKey, "", err)
				for _, key := range slices.Sorted(maps.Keys(declared.Prices)) {
					out.fail(productKey, key, fmt.Errorf("its product %q did not apply", productKey))
				}
				for _, key := range slices.Sorted(maps.Keys(declared.ProviderPrices)) {
					out.fail(productKey, key, fmt.Errorf("its product %q did not apply", productKey))
				}
				continue
			}
			if err != nil {
				return nil, err
			}
			product.CreditGrant = credit
			product.Archived = declared.Archived.Value
			prices, err := scoped.ListPricesByProduct(ctx, product.ID, false)
			if err != nil {
				return nil, err
			}
			byKey := map[string][]billing.Price{}
			byID := map[string]billing.Price{}
			for _, p := range prices {
				byKey[p.Key] = append(byKey[p.Key], p)
				byID[p.ID.String()] = p
			}
			for _, priceKey := range slices.Sorted(maps.Keys(declared.Prices)) {
				check, err := scoped.preparePrice(ctx, out, accounts, product, priceKey, declared.Prices[priceKey], byKey, byID)
				if isRefusal(err) {
					out.fail(productKey, priceKey, err)
					continue
				}
				if err != nil {
					return nil, err
				}
				if check != nil {
					solanaChecks = append(solanaChecks, *check)
				}
			}
			var storedCredit *models.CreditGrant
			if len(declared.ProviderPrices) > 0 && product.CreditGrant != nil {
				storedCredit, err = scoped.storedCreditGrant(ctx, product.CreditGrant)
				if isRefusal(err) {
					for _, key := range slices.Sorted(maps.Keys(declared.ProviderPrices)) {
						out.fail(productKey, key, err)
					}
					continue
				}
				if err != nil {
					return nil, err
				}
			}
			for _, priceKey := range slices.Sorted(maps.Keys(declared.ProviderPrices)) {
				var current *models.Price
				if versions := byKey[priceKey]; len(versions) > 0 {
					if versions[0].Provider == nil {
						out.fail(productKey, priceKey, apperr.Invalidf("price key %q of product %q is one of ours: a provider price takes a key of its own", priceKey, productKey))
						continue
					}
					prices, err := scoped.requirePriceService()
					if err != nil {
						return nil, err
					}
					if current, err = scoped.currentPriceVersion(ctx, prices, product.ID.UUID(), priceKey); err != nil {
						return nil, err
					}
				}
				providerChecks = append(providerChecks, providerPriceCheck{product: &models.Product{ID: product.ID.UUID(), Key: product.Key, Archived: product.Archived, CreditGrant: storedCredit}, key: priceKey, decl: declared.ProviderPrices[priceKey], current: current})
			}
		}
		return out, nil
	})
	if err != nil {
		return nil, err
	}
	// A pinned connection carries scope only; it does not hold a transaction or
	// authored merchant lock while these provider calls run.
	ctx, release, err := s.pin(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	for _, check := range providerChecks {
		p, err := s.prepareProviderPrice(ctx, accounts, check.product, check.key, check.decl, check.current)
		if errors.Is(err, ErrProviderPriceUnreadable) || isRefusal(err) {
			prepared.fail(check.product.Key, check.key, err)
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("provider price %q of product %q: %w", check.key, check.product.Key, err)
		}
		if p.notice != "" {
			prepared.warn(check.product.Key, check.key, "provider price %q of product %q %s", check.key, check.product.Key, p.notice)
		}
		prepared.providers[[2]string{check.product.Key, check.key}] = p
		prepared.accounts[p.account.ID] = p.account
	}
	if len(solanaChecks) > 0 {
		if err := s.solanaPublisher(ctx); err != nil {
			for _, check := range solanaChecks {
				prepared.unpublished(check, err)
			}
		} else {
			prepared.solana, prepared.solanaAccount = solanaChecks, solanaPSP(accounts)
		}
	}
	prepared.plan.document = withoutRefused(prepared.plan.document, prepared.refused)
	return prepared, nil
}

// preparePrice checks a price of ours a document declares and records its
// links; it answers the Solana plan check of a recurring price that sells on
// Solana without one, which the application publishes once admitted.
func (s *Service) preparePrice(ctx context.Context, out *catalogApplicationPreparation, accounts []merchants.PSPScope, product *billing.Product, key string, decl catalogwire.ApplyPrice, byKey map[string][]billing.Price, byID map[string]billing.Price) (*solanaPlanCheck, error) {
	if prior := byKey[key]; len(prior) > 0 && prior[0].Provider != nil {
		return nil, apperr.Invalidf("price key %q of product %q is a provider price: declare it under provider_prices", key, product.Key)
	}
	reg, err := s.registryFor(ctx, string(decl.Currency.Value))
	if err != nil {
		return nil, err
	}
	current, request, err := catalogApplicationPriceRequest(reg, product, key, decl, byKey, byID)
	if err != nil {
		return nil, err
	}
	if err := validateCatalogPriceTerms(reg, &request); err != nil {
		return nil, err
	}
	if request.Metered != nil {
		return nil, nil
	}
	if err := validateCreditPrice(wireCreditSale(product.CreditGrant), request); err != nil {
		return nil, err
	}
	links := map[string]map[string]string{}
	var stored map[string]string
	if current != nil {
		if stored, err = s.storedPriceLinks(ctx, current.ID, links); err != nil {
			return nil, err
		}
	}
	out.links[[2]string{product.Key, key}] = links
	methods := request.SellVia
	solanaOnly := len(methods) == 1 && methods[0] == catalogwire.SellViaSolana
	if request.Archived || product.Archived {
		if stored != nil {
			links[stored[models.RailKeyPSPID]] = stored
		}
		return nil, nil
	}
	if why := sellViaRefusal(request, accounts, product.CreditGrant != nil); why != "" {
		return nil, apperr.Invalidf("it cannot sell: %s", why)
	}
	if request.BillingIntervalHours == nil || !sellsVia(methods, catalogwire.SellViaSolana) || solanaPSP(accounts) == nil {
		return nil, nil
	}
	if product.CreditGrant != nil && !railreg.SupportsRecurringCreditGrant(models.RailSolana) {
		return nil, nil
	}
	if why := solanaPlanRefusal(request); why != "" {
		if solanaOnly {
			return nil, apperr.Invalidf("it sells only on Solana, and %s", why)
		}
		return nil, nil
	}
	if stored != nil && stored[solanaKeyPlanPDA] != "" {
		links[stored[models.RailKeyPSPID]] = stored
		return nil, nil
	}
	priceID, err := s.catalogPriceStorageID(ctx, product.ID, request, current)
	if err != nil {
		return nil, err
	}
	return &solanaPlanCheck{productKey: product.Key, key: key, request: request, priceID: priceID, solanaOnly: solanaOnly}, nil
}

// storedPriceLinks are a stored version's bindings: those of superseded PSPs,
// kept by id for the subscriptions they still renew, go into retained; its
// current Solana plan is returned.
func (s *Service) storedPriceLinks(ctx context.Context, id billing.PriceID, retained map[string]map[string]string) (map[string]string, error) {
	prices, err := s.requirePriceService()
	if err != nil {
		return nil, err
	}
	stored, err := prices.GetByPublicID(ctx, id)
	if err != nil {
		return nil, err
	}
	var plan map[string]string
	for key, link := range stored.PSPLinks {
		if _, err := uuid.Parse(key); err == nil {
			retained[key] = cloneStringMap(link)
			continue
		}
		if link[models.RailKeyRail] == string(models.RailSolana) {
			plan = cloneStringMap(link)
		}
	}
	return plan, nil
}

// solanaPSP is the merchant's live Solana PSP, nil when it has none.
func solanaPSP(accounts []merchants.PSPScope) *merchants.PSPScope {
	for i, a := range accounts {
		if a.Rail == string(models.RailSolana) && a.Declared && !a.Archived && !a.Superseded {
			return &accounts[i]
		}
	}
	return nil
}

// sellsVia reports whether methods (nil: every method) include method.
func sellsVia(methods []catalogwire.SellVia, method catalogwire.SellVia) bool {
	return len(methods) == 0 || slices.Contains(methods, method)
}

// sellViaRefusal is why a price of ours restricted to some methods cannot
// sell through any of them, "" when one can. Unrestricted prices sell through
// whatever the merchant arms.
func sellViaRefusal(req billing.CreatePriceParams, accounts []merchants.PSPScope, hasCreditGrant bool) string {
	if len(req.SellVia) == 0 {
		return ""
	}
	recurring := req.BillingIntervalHours != nil || req.BillingIntervalMonths != nil
	recurringCredit := recurring && hasCreditGrant
	var why []string
	if slices.Contains(req.SellVia, catalogwire.SellViaCard) {
		card := false
		for _, a := range accounts {
			rail := models.Rail(a.Rail)
			if !a.Archived && a.Declared && !a.Superseded && railreg.SellsOnLocalTerms(rail) && railreg.CanSellNew(rail, recurring) && (!recurringCredit || railreg.SupportsRecurringCreditGrant(rail)) && moneyutil.RequireFiatCurrency(string(req.Currency)) == nil {
				card = true
			}
		}
		if card {
			return ""
		}
		why = append(why, "no card PSP of the merchant can sell it")
	}
	if slices.Contains(req.SellVia, catalogwire.SellViaSolana) {
		if recurringCredit && !railreg.SupportsRecurringCreditGrant(models.RailSolana) {
			why = append(why, "recurring credit_grant prices cannot sell on Solana")
		} else if solanaPSP(accounts) == nil {
			why = append(why, "the merchant declares no Solana PSP")
		} else {
			return ""
		}
	}
	return strings.Join(why, ", and ")
}

// catalogPriceStorageID is the stored id a declared price commits under: the
// version's with its terms, else the new terms' id.
func (s *Service) catalogPriceStorageID(ctx context.Context, productID billing.ProductID, req billing.CreatePriceParams, current *billing.Price) (uuid.UUID, error) {
	if current == nil {
		reg, err := s.registryFor(ctx, string(req.Currency))
		if err != nil {
			return uuid.Nil, err
		}
		terms, err := storedTerms(reg, req)
		if err != nil {
			return uuid.Nil, err
		}
		return terms.id(productID.UUID(), req.Key), nil
	}
	prices, err := s.requirePriceService()
	if err != nil {
		return uuid.Nil, err
	}
	stored, err := prices.GetByPublicID(ctx, current.ID)
	if err != nil {
		return uuid.Nil, err
	}
	return stored.ID, nil
}

func cloneStringMap(in map[string]string) map[string]string {
	out := map[string]string{}
	for k, v := range in {
		out[k] = v
	}
	return out
}
func selectCatalogApplicationPSP(accounts []merchants.PSPScope, key string, link map[string]string) (merchants.PSPScope, bool, error) {
	var selected merchants.PSPScope
	found := false
	for _, row := range accounts {
		rowKey := row.Key
		// A superseded PSP's label names another account; only its id selects it.
		if row.Superseded && link["psp_id"] != row.ID.String() {
			continue
		}
		if rawID := link["psp_id"]; rawID != "" {
			if row.ID.String() != rawID {
				continue
			}
			if rowKey != key {
				return selected, false, apperr.Invalidf("provider key and account id disagree")
			}
		}
		if rowKey != key {
			continue
		}
		if rail := link["rail"]; rail != "" && !strings.EqualFold(rail, row.Rail) {
			return selected, false, apperr.Invalidf("provider rail and account disagree")
		}
		if found {
			return selected, false, apperr.Invalidf("provider %q is ambiguous", key)
		}
		selected = row
		found = true
	}
	return selected, found, nil
}
func sameCatalogApplicationPSP(a, b merchants.PSPScope) bool {
	return a.ID == b.ID && a.Rail == b.Rail && a.Environment == b.Environment && a.AccountID == b.AccountID && a.Archived == b.Archived && a.Key == b.Key && reflect.DeepEqual(a.CustodianID, b.CustodianID) && a.Revision == b.Revision && reflect.DeepEqual(a.Settings, b.Settings)
}
func (s *Service) revalidateCatalogApplicationProviders(ctx context.Context, prepared *catalogApplicationPreparation) error {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	ids := make([]uuid.UUID, 0, len(prepared.accounts))
	for id := range prepared.accounts {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i].String() < ids[j].String() })
	for _, id := range ids {
		if _, err := s.catalogDatabase().Gen(ctx).LockCatalogApplicationPSP(ctx, gen.LockCatalogApplicationPSPParams{MerchantID: mid.UUID(), ID: id}); err != nil {
			return err
		}
		current, found, err := merchants.Of(s.catalogDatabase()).PSPScopeByID(ctx, mid, id)
		if err != nil {
			return err
		}
		if !found || !sameCatalogApplicationPSP(current, prepared.accounts[id]) {
			return fmt.Errorf("PSP %q changed while the application was prepared; retry: %w", prepared.accounts[id].Key, ErrCatalogConflict.WithParam("psps."+prepared.accounts[id].Key))
		}
	}
	return nil
}

func sameCatalogLinks(a, b map[string]map[string]string) bool {
	return len(a) == 0 && len(b) == 0 || reflect.DeepEqual(a, b)
}
