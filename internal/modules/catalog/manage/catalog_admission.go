package manage

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"maps"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/open-rails/openrails/internal/catalogrules"
	"github.com/open-rails/openrails/internal/catalogrules/syntax"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/modules/ledger"
	"github.com/open-rails/openrails/internal/shared/apperr"

	"github.com/open-rails/openrails/billing"
	catalogwire "github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/destructive"
	"github.com/open-rails/openrails/internal/merchant"
)

type catalogAdmissionKey struct{}
type catalogAdmission struct {
	before   catalogState
	targets  map[catalogObject]bool
	action   *destructive.Action
	finished bool
}

type catalogClassification func(context.Context, *Service, catalogState) ([]catalogObject, error)

// catalogCommand plans under a read lock, releases it, and admits the whole
// affected set before a provider call or a catalog transaction. The commit
// rechecks the admitted targets and its actual changed targets; nested effects
// reuse this admission instead of spending another unit. A concurrent edit
// that moves the plan releases the admission as no-effect and plans again.
func catalogCommand[T any](ctx context.Context, s *Service, target string, terms any, origin string, plan catalogClassification, write func(context.Context, *Service) (T, error)) (out T, err error) {
	for attempt := 1; ; attempt++ {
		out, err = catalogCommandOnce(ctx, s, target, terms, origin, plan, write)
		if !errors.Is(err, errCatalogSnapshotMoved) {
			return out, err
		}
		if attempt == maxCatalogSnapshotAttempts {
			return out, apperr.New(409, billing.CodeCatalogRevisionConflict, "the catalog kept changing during this edit; retry")
		}
	}
}

func catalogCommandOnce[T any](ctx context.Context, s *Service, target string, terms any, origin string, plan catalogClassification, write func(context.Context, *Service) (T, error)) (out T, err error) {
	if _, ok := ctx.Value(catalogAdmissionKey{}).(*catalogAdmission); ok {
		return write(ctx, s)
	}
	if s.catalog.writeLocked {
		return out, errors.New("catalog write has no outer command admission")
	}
	scope, err := catalogReadLocked(ctx, s, func(ctx context.Context, read *Service) (*catalogAdmission, error) {
		if err := read.refuseOtherWriter(); err != nil {
			return nil, err
		}
		mid, err := merchant.Require(ctx)
		if err != nil {
			return nil, err
		}
		before, err := read.catalogState(ctx, read.catalogDatabase().Gen(ctx), mid.UUID())
		if err != nil {
			return nil, err
		}
		objects, err := plan(ctx, read, before)
		if err != nil {
			return nil, err
		}
		targets := make(map[catalogObject]bool, len(objects))
		for _, obj := range objects {
			targets[obj] = true
		}
		return &catalogAdmission{before: before, targets: targets}, nil
	})
	if err != nil {
		return out, err
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return out, err
	}
	if len(scope.targets) > 0 {
		admissions := s.rt.DestructiveAdmissions
		if admissions == nil {
			return out, errors.New("catalog destructive admission is not wired")
		}
		digest := destructive.Digest(terms)
		revisions := make([]any, 0, len(scope.targets))
		for _, obj := range slices.SortedFunc(maps.Keys(scope.targets), compareCatalogObjects) {
			var revision int64
			if state := scope.before[obj]; state != nil {
				revision = state.revision
			}
			revisions = append(revisions, struct {
				Target   string
				Revision int64
			}{obj.String(), revision})
		}
		// The key names its principal: concurrent equal edits by two actors are
		// separate commands, and the one that changes nothing releases its unit.
		principal := []string{"automation", origin}
		var actor destructive.Actor
		if origin == "" {
			if actor, err = destructive.ActorFromContext(ctx); err != nil {
				return out, err
			}
			principal = []string{actor.Issuer, actor.ID}
		}
		command := destructive.Command{MerchantID: mid.UUID(), Kind: destructive.CatalogChange, Target: target,
			Key: "catalog:" + destructive.Digest([]any{target, digest, revisions, principal}), Digest: digest, Units: int64(len(scope.targets)), Actor: actor}
		var action destructive.Action
		if origin != "" {
			action, err = admissions.AdmitAutonomous(ctx, command, origin)
		} else {
			action, err = admissions.Admit(ctx, command)
		}
		if err != nil {
			return out, err
		}
		scope.action = &action
		if _, err = admissions.Start(ctx, mid.UUID(), action.ID); err != nil {
			return out, err
		}
	}
	ctx = context.WithValue(ctx, catalogAdmissionKey{}, scope)
	out, err = write(ctx, s)
	if scope.action != nil && !scope.finished {
		finish, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		// The counted effect is the catalog commit, which carries its FinishTx;
		// a provider call before it only finds or creates an unlinked remote
		// object. An unfinished command changed nothing and releases its unit.
		// A commit whose reply was lost already recorded success, which stands.
		err = errors.Join(err, s.rt.DestructiveAdmissions.Finish(finish, mid.UUID(), scope.action.ID, destructive.OutcomeNoEffect, ""))
	}
	return out, err
}

func substantiveCatalogField(kind billing.CatalogObjectKind, field string) bool {
	return kind != billing.CatalogObjectProduct || field != "display_name" && field != "description"
}

func substantiveCatalogTargets(before, after catalogState) []catalogObject {
	changed := map[catalogObject]bool{}
	for obj, old := range before {
		next := after[obj]
		if next == nil {
			changed[obj] = true
			continue
		}
		for _, field := range catalogFields[obj.kind] {
			if substantiveCatalogField(obj.kind, field) && !bytes.Equal(old.fields[field], next.fields[field]) {
				changed[obj] = true
				break
			}
		}
	}
	// A new object is additive: it changes no existing customer's billing or
	// access, so creating one is never destructive.
	return slices.SortedFunc(maps.Keys(changed), compareCatalogObjects)
}

// sameCatalogTargets reports whether every admitted target is as planned.
// Unrelated concurrent edits do not move a plan; an unplanned effect is
// caught by the commit's changed-target check.
func sameCatalogTargets(admission *catalogAdmission, now catalogState) bool {
	for obj := range admission.targets {
		if !reflect.DeepEqual(admission.before[obj], now[obj]) {
			return false
		}
	}
	return true
}

func catalogObjectWithProductID(state catalogState, id billing.ProductID) (catalogObject, *catalogObjectState, error) {
	for obj, value := range state {
		if obj.kind == billing.CatalogObjectProduct && value.productID == id.UUID() {
			return obj, value, nil
		}
	}
	return catalogObject{}, nil, ErrProductNotFound
}

func catalogFieldsChanged(obj catalogObject, old *catalogObjectState, fields map[string]json.RawMessage) bool {
	if old == nil {
		return false
	}
	for field, value := range fields {
		if substantiveCatalogField(obj.kind, field) && !bytes.Equal(old.fields[field], value) {
			return true
		}
	}
	return false
}

func productEditFields(ctx context.Context, s *Service, req UpdateProductRequest) (map[string]json.RawMessage, error) {
	fields := map[string]json.RawMessage{}
	if req.DisplayName != nil {
		fields["display_name"] = catalogJSON(*req.DisplayName)
	}
	if req.Description != nil {
		fields["description"] = catalogJSON(*req.Description)
	}
	if req.SetCreditGrant {
		credit := json.RawMessage("null")
		if req.CreditGrant != nil {
			reg, err := s.registryFor(ctx, string(req.CreditGrant.Currency))
			if err != nil {
				return nil, err
			}
			if credit, err = declaredCredit(reg, req.CreditGrant); err != nil {
				return nil, err
			}
		}
		fields["credit_grant"] = credit
	}
	if req.SetEntitlements {
		keys, err := syntax.NormalizeEntitlements(req.Entitlements)
		if err != nil {
			return nil, apperr.Invalidf("%s", err)
		}
		keys = append([]string{}, keys...)
		slices.Sort(keys)
		fields["entitlements"] = catalogJSON(keys)
	}
	if req.SetRequiredEntitlements {
		keys, err := syntax.NormalizeRequiredEntitlements(req.RequiredEntitlements)
		if err != nil {
			return nil, apperr.Invalidf("%s", err)
		}
		fields["required_entitlements"] = catalogJSON(append([]string{}, keys...))
	}
	if req.SetTierGroup {
		fields["tier_group"] = catalogOptionalText(req.TierGroup)
	}
	if req.TierRank != nil {
		fields["tier_rank"] = catalogJSON(*req.TierRank)
	}
	if req.SetOwnership {
		var value *string
		if req.Ownership != "" {
			v := string(req.Ownership)
			value = &v
		}
		fields["ownership"] = catalogOptionalText(value)
	}
	if req.SetTaxCode {
		fields["tax_code"] = catalogOptionalText(req.TaxCode)
	}
	if req.SetShippingProfile {
		fields["shipping_profile"] = catalogOptionalText(req.ShippingProfile)
	}
	if req.SetShippingSpec {
		shipSpec := json.RawMessage("null")
		if req.ShippingSpec != nil {
			shipSpec = catalogJSON(*req.ShippingSpec)
		}
		fields["shipping_spec"] = shipSpec
	}
	if req.Archived != nil {
		fields["archived"] = catalogJSON(*req.Archived)
	}
	return fields, nil
}

func productEditPlan(id billing.ProductID, req UpdateProductRequest) catalogClassification {
	return func(ctx context.Context, s *Service, state catalogState) ([]catalogObject, error) {
		obj, old, err := catalogObjectWithProductID(state, id)
		if err != nil {
			return nil, err
		}
		if err = checkRevision(obj.String(), req.ExpectedRevision, old.revision); err != nil {
			return nil, err
		}
		fields, err := productEditFields(ctx, s, req)
		if err != nil {
			return nil, err
		}
		if catalogFieldsChanged(obj, old, fields) {
			return []catalogObject{obj}, nil
		}
		return nil, nil
	}
}

// statePlans are a price object's stored Solana plans.
func statePlans(state *catalogObjectState) map[string]map[string]string {
	var plans map[string]map[string]string
	if state != nil {
		_ = json.Unmarshal(state.hidden, &plans)
	}
	return plans
}

func applicationAdmissionPlan(prepared *catalogApplicationPreparation) catalogClassification {
	return func(ctx context.Context, s *Service, state catalogState) ([]catalogObject, error) {
		mid, err := merchant.Require(ctx)
		if err != nil {
			return nil, err
		}
		revision, err := s.catalogDatabase().Gen(ctx).GetCatalogRevision(ctx, mid.UUID())
		if err != nil {
			return nil, err
		}
		if revision != prepared.revision {
			return nil, errCatalogSnapshotMoved
		}
		plan := prepared.plan
		targets := map[catalogObject]bool{}
		// A declaration its write refuses changes nothing: no target.
		for key, product := range plan.document.Products {
			obj := productObject(key)
			if fields, err := documentProductFields(key, product, plan.units); err == nil && plan.fields[key] && catalogFieldsChanged(obj, state[obj], fields) {
				targets[obj] = true
			}

			for name, price := range product.Prices {
				obj := priceObject(key, name)
				fields, err := documentPriceFields(price, plan.units)
				if err == nil && catalogFieldsChanged(obj, state[obj], fields) || !sameCatalogLinks(statePlans(state[obj]), prepared.links[[2]string{key, name}]) {
					targets[obj] = true
				}
			}
			for name, price := range product.ProviderPrices {
				obj := priceObject(key, name)
				if catalogFieldsChanged(obj, state[obj], documentProviderPriceFields(price, prepared.providers[[2]string{key, name}])) {
					targets[obj] = true
				}
			}
		}
		for key, meter := range plan.document.Meters {
			obj := meterObject(key)
			if catalogFieldsChanged(obj, state[obj], documentMeterFields(key, meter)) {
				targets[obj] = true
			}
		}
		for key, allowance := range plan.document.Allowances {
			obj := allowanceObject(key)
			if fields, err := documentAllowanceFields(key, allowance, plan.units); err == nil && catalogFieldsChanged(obj, state[obj], fields) {
				targets[obj] = true
			}
		}
		if plan.document.DefaultEntitlements.Set {
			obj := grantObject()
			if catalogFieldsChanged(obj, state[obj], map[string]json.RawMessage{"entitlements": catalogJSON(plan.document.DefaultEntitlements.Value)}) {
				targets[obj] = true
			}
		}
		for key := range plan.renamed {
			targets[productObject(key)] = true
		}
		for _, obj := range plan.archive {
			targets[obj] = true
		}
		return slices.SortedFunc(maps.Keys(targets), compareCatalogObjects), nil
	}
}

func createProductPlan(req billing.CreateProductParams) catalogClassification {
	return func(_ context.Context, _ *Service, state catalogState) ([]catalogObject, error) {
		key := strings.TrimSpace(req.Key)
		if key == "" || strings.TrimSpace(req.DisplayName) == "" {
			return nil, apperr.Invalidf("key and display_name required")
		}
		if _, err := normalizeCreditGrant(req.CreditGrant); err != nil {
			return nil, err
		}
		if _, err := syntax.NormalizeEntitlements(req.Entitlements); err != nil {
			return nil, apperr.Invalidf("%s", err)
		}
		if _, err := syntax.NormalizeRequiredEntitlements(req.RequiredEntitlements); err != nil {
			return nil, apperr.Invalidf("%s", err)
		}
		return nil, nil
	}
}

func deleteProductPlan(id billing.ProductID, expected *int64) catalogClassification {
	return func(ctx context.Context, s *Service, state catalogState) ([]catalogObject, error) {
		obj, old, err := catalogObjectWithProductID(state, id)
		if err != nil {
			return nil, err
		}
		if err := checkRevision(obj.String(), expected, old.revision); err != nil {
			return nil, err
		}
		mid, err := merchant.Require(ctx)
		if err != nil {
			return nil, err
		}
		q := s.catalogDatabase().Gen(ctx)
		used, err := q.ProductHoldsReferences(ctx, gen.ProductHoldsReferencesParams{MerchantID: mid.UUID(), ProductID: id.UUID()})
		if err != nil {
			return nil, err
		}
		ids, err := q.ListProductPriceIDs(ctx, gen.ListProductPriceIDsParams{MerchantID: mid.UUID(), ProductID: id.UUID()})
		if err != nil {
			return nil, err
		}
		if !used && len(ids) > 0 {
			used, err = q.PricesHoldReferences(ctx, gen.PricesHoldReferencesParams{MerchantID: mid.UUID(), PriceIds: ids})
			if err != nil {
				return nil, err
			}
		}
		if used {
			return nil, ErrProductInUse
		}
		out := []catalogObject{obj}
		for child := range state {
			if child.kind == billing.CatalogObjectPrice && child.key == obj.key {
				out = append(out, child)
			}
		}
		return out, nil
	}
}

func priceEditPlan(id billing.PriceID, req UpdatePriceRequest) catalogClassification {
	return func(ctx context.Context, s *Service, state catalogState) ([]catalogObject, error) {
		prices, err := s.requirePriceService()
		if err != nil {
			return nil, err
		}
		current, err := prices.GetByPublicID(ctx, id)
		if err != nil {
			return nil, priceLookup(err)
		}
		product, _, err := catalogObjectWithProductID(state, billing.ProductID(current.ProductID))
		if err != nil {
			return nil, err
		}
		obj := priceObject(product.key, current.Key)
		if err = checkRevision(obj.String(), req.ExpectedRevision, current.KeyRevision); err != nil {
			return nil, err
		}
		changed := req.Archived != nil && *req.Archived != current.Archived ||
			req.SetSellVia && !slices.Equal(req.SellVia, current.SellVia) ||
			req.SetEffectiveUntil && current.Metered != nil && !sameTimePtr(current.EffectiveUntil, req.EffectiveUntil)
		if current.Metered != nil && req.Archived != nil && *req.Archived {
			changed = req.SetEffectiveUntil && !sameTimePtr(current.EffectiveUntil, req.EffectiveUntil) ||
				slices.ContainsFunc(state[obj].schedule, func(w meteredWindow) bool {
					return w.Until == nil || w.Until.After(s.meteredSafeTime())
				})
		}
		if changed {
			return []catalogObject{obj}, nil
		}
		return nil, nil
	}
}

func createPricePlan(req billing.CreatePriceParams) catalogClassification {
	return func(ctx context.Context, s *Service, state catalogState) ([]catalogObject, error) {
		req.Currency = catalogwire.Currency(ledger.NormalizeCurrency(string(req.Currency)))
		reg, err := s.registryFor(ctx, string(req.Currency))
		if err != nil {
			return nil, err
		}
		if err := knownCurrency(reg, req.Currency, "currency"); err != nil {
			return nil, err
		}
		if err := validateCatalogPriceTerms(reg, &req); err != nil {
			return nil, err
		}
		selectors := 0
		if !req.ProductID.IsZero() {
			selectors++
		}
		if req.ProductKey != "" {
			selectors++
		}
		if req.ProductData != nil {
			selectors++
		}
		if selectors != 1 {
			return nil, apperr.Invalidf("exactly one product selector is required")
		}
		productKey := strings.TrimSpace(req.ProductKey)
		targets := []catalogObject{}
		if req.ProductData != nil {
			productKey = strings.TrimSpace(req.ProductData.Key)
			if productKey == "" || strings.TrimSpace(req.ProductData.DisplayName) == "" {
				return nil, apperr.Invalidf("product_data requires key and display_name")
			}
		} else if !req.ProductID.IsZero() {
			obj, _, err := catalogObjectWithProductID(state, req.ProductID)
			if err != nil {
				return nil, err
			}
			productKey = obj.key
		}
		product := state[productObject(productKey)]
		if product == nil && req.ProductData == nil {
			return nil, ErrProductNotFound
		}
		key, _ := resolvePriceKey(&models.Product{Key: productKey}, req)
		obj := priceObject(productKey, key)
		old := state[obj]
		if old != nil {
			if err := checkRevision(obj.String(), req.ExpectedRevision, old.revision); err != nil {
				return nil, err
			}
		} else if req.ExpectedRevision != nil && *req.ExpectedRevision != 0 {
			return nil, ErrCatalogConflict
		}
		terms, err := storedTerms(reg, req)
		if err != nil {
			return nil, err
		}
		if terms.metered != nil {
			if old != nil {
				next := meteredWindow{From: req.EffectiveFrom, Until: req.EffectiveUntil, Currency: req.Currency, Metered: terms.metered}
				if req.Archived {
					if slices.ContainsFunc(old.schedule, func(w meteredWindow) bool { return sameWindowIdentity(w, next) }) {
						schedule := withdrawMeteredWindows(old.schedule, s.meteredSafeTime())
						if catalogFieldsChanged(obj, old, map[string]json.RawMessage{"schedule": catalogJSON(schedule)}) {
							targets = append(targets, obj)
						}
					}
				} else {
					if next.From == nil && next.Until == nil && len(old.schedule) > 0 {
						last := old.schedule[len(old.schedule)-1]
						next.From = last.From
						if last.Until == nil && sameWindowIdentity(last, next) {
							return targets, nil
						}
						next.From = nil
					}
					if catalogFieldsChanged(obj, old, map[string]json.RawMessage{"schedule": catalogJSON(meteredCreateWindows(old.schedule, next))}) {
						targets = append(targets, obj)
					}
				}
			}
			return targets, nil
		}
		fields := map[string]json.RawMessage{
			"currency": catalogJSON(req.Currency), "unit_amount": catalogMoney(terms.unitAmount), "access_duration_hours": catalogJSON(req.AccessDurationHours),
			"billing_interval_hours": catalogJSON(req.BillingIntervalHours), "billing_interval_months": catalogJSON(req.BillingIntervalMonths),
			"archived": catalogJSON(req.Archived), "customer_amount": catalogJSON(terms.customerAmount), "quantity": catalogJSON(req.Quantity),
		}
		if req.SellVia != nil {
			fields["sell_via"] = catalogJSON(req.SellVia)
		}
		if catalogFieldsChanged(obj, old, fields) {
			targets = append(targets, obj)
		}
		return targets, nil
	}
}

func meterEditPlan(spec catalogrules.Meter, expected *int64) catalogClassification {
	return func(ctx context.Context, s *Service, state catalogState) ([]catalogObject, error) {
		if err := catalogrules.ValidateMeter("meter", &spec); err != nil {
			return nil, err
		}
		obj := meterObject(spec.Key)
		old := state[obj]
		revision := int64(0)
		if old != nil {
			revision = old.revision
		}
		if err := checkRevision(obj.String(), expected, revision); err != nil {
			return nil, err
		}
		if catalogFieldsChanged(obj, old, catalogMeterValues(spec)) {
			return []catalogObject{obj}, nil
		}
		return nil, nil
	}
}
