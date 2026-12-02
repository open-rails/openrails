package service

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	catalogwire "github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/reconcile"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

// catalogPlan carries the declarations admitted at one locked catalog revision.
type catalogPlan struct {
	document  catalogwire.Application
	conflicts []billing.CatalogConflict
	renamed   map[string]json.RawMessage
}

func planCatalogApplication(params catalogwire.Application, live catalogState, revision int64) (catalogPlan, error) {
	plan := catalogPlan{document: catalogwire.Application{
		SchemaVersion: params.SchemaVersion,
		Products:      make(map[string]catalogwire.ApplyProduct, len(params.Products)),
		Meters:        make(map[string]catalogwire.ApplyMeter, len(params.Meters)),
		Limits:        make(map[string]catalogwire.ApplyLimit, len(params.Limits)),
	}, conflicts: []billing.CatalogConflict{}}
	if len(params.EntitlementReplacements) > 0 {
		renamed, err := renamedProducts(live, params.EntitlementReplacements)
		if err != nil {
			return plan, err
		}
		if len(renamed) > 0 {
			if params.ExpectedCatalogRevision != nil && *params.ExpectedCatalogRevision == revision {
				plan.renamed = renamed
				plan.document.EntitlementReplacements = params.EntitlementReplacements
			} else {
				plan.conflicts = append(plan.conflicts, billing.CatalogConflict{
					Object: billing.CatalogObjectEntitlementReplacements, Key: "entitlement_replacements",
					ExpectedRevision: params.ExpectedCatalogRevision, CurrentRevision: &revision,
				})
			}
		}
	}
	plan.planGrants(params, live, revision)
	for _, key := range slices.Sorted(maps.Keys(params.Products)) {
		decl := params.Products[key]
		obj := productObject(key)
		fields, err := documentProductFields(key, decl)
		if err != nil {
			return plan, err
		}
		current := live[obj]
		effective := current
		if entitlements, renamed := plan.renamed[key]; renamed && decl.Entitlements.Set {
			afterReplacement := *current
			afterReplacement.fields = maps.Clone(current.fields)
			afterReplacement.fields["entitlements"] = entitlements
			effective = &afterReplacement
		}
		apply := (effective == nil || !catalogFieldsEqual(effective, fields)) &&
			plan.admit(obj, current, decl.ExpectedRevision, nil)
		if !apply && live[obj] == nil {
			continue
		}
		product := decl
		product.Prices, product.ProviderPrices = nil, nil
		if !apply {
			product = catalogwire.ApplyProduct{}
		}
		for _, name := range slices.Sorted(maps.Keys(decl.Prices)) {
			price := decl.Prices[name]
			obj := priceObject(key, name)
			if plan.admit(obj, live[obj], price.ExpectedRevision, func(st *catalogObjectState) bool {
				return bytes.Equal(st.fields["kind"], catalogJSON(price.Kind)) &&
					(price.Kind == catalogwire.PriceMetered || string(st.fields["provider"]) == "null") &&
					(price.ID == "" || price.ID == st.publicID.String()) &&
					catalogFieldsEqual(st, documentPriceFields(price))
			}) {
				if product.Prices == nil {
					product.Prices = map[string]catalogwire.ApplyPrice{}
				}
				product.Prices[name] = price
			}
		}
		for _, name := range slices.Sorted(maps.Keys(decl.ProviderPrices)) {
			price := decl.ProviderPrices[name]
			obj := priceObject(key, name)
			if plan.admit(obj, live[obj], price.ExpectedRevision, func(st *catalogObjectState) bool {
				return providerDeclarationEqual(st, price)
			}) {
				if product.ProviderPrices == nil {
					product.ProviderPrices = map[string]catalogwire.ApplyProviderPrice{}
				}
				product.ProviderPrices[name] = price
			}
		}
		children := len(product.Prices) + len(product.ProviderPrices)
		// A price-only wrapper with no admitted children needs no product write.
		if current == nil && !decl.DisplayName.Set && children == 0 && len(decl.Prices)+len(decl.ProviderPrices) > 0 {
			continue
		}
		if apply || children > 0 {
			plan.document.Products[key] = product
		}
	}
	for _, key := range slices.Sorted(maps.Keys(params.Meters)) {
		decl := params.Meters[key]
		obj := meterObject(key)
		if plan.admit(obj, live[obj], decl.ExpectedRevision, func(st *catalogObjectState) bool {
			return catalogFieldsEqual(st, documentMeterFields(key, decl))
		}) {
			plan.document.Meters[key] = decl
		}
	}
	for _, key := range slices.Sorted(maps.Keys(params.Limits)) {
		decl := params.Limits[key]
		obj := limitObject(key)
		fields, err := documentLimitFields(key, decl)
		if err != nil {
			return plan, err
		}
		if plan.admit(obj, live[obj], decl.ExpectedRevision, func(st *catalogObjectState) bool {
			return catalogFieldsEqual(st, fields)
		}) {
			plan.document.Limits[key] = decl
		}
	}
	return plan, nil
}

// planGrants admits the document's granted keys: a list not yet stored, or
// one it changes at the catalog revision it expects; an equal list changes
// nothing.
func (p *catalogPlan) planGrants(params catalogwire.Application, live catalogState, revision int64) {
	grants := map[string][]string{}
	if params.DefaultEntitlements.Set {
		grants[""] = params.DefaultEntitlements.Value
	}
	maps.Copy(grants, params.TierEntitlements)
	for _, tier := range slices.Sorted(maps.Keys(grants)) {
		keys := append([]string{}, slices.Sorted(slices.Values(grants[tier]))...)
		current := live[grantObject(tier)]
		switch {
		case current != nil && bytes.Equal(current.fields["entitlements"], catalogJSON(keys)):
		case current == nil || params.ExpectedCatalogRevision != nil && *params.ExpectedCatalogRevision == revision:
			if tier == "" {
				p.document.DefaultEntitlements = catalogwire.Value(keys)
				continue
			}
			if p.document.TierEntitlements == nil {
				p.document.TierEntitlements = map[string][]string{}
			}
			p.document.TierEntitlements[tier] = keys
		default:
			p.conflicts = append(p.conflicts, billing.CatalogConflict{Object: billing.CatalogObjectGrant, Key: tier,
				ExpectedRevision: params.ExpectedCatalogRevision, CurrentRevision: &revision})
		}
	}
}

// admit leaves an equal stale declaration out of execution altogether. An
// exact precondition can also authorize changes derived from provider state.
func (p *catalogPlan) admit(obj catalogObject, live *catalogObjectState, expected *int64, equal func(*catalogObjectState) bool) bool {
	rev := int64(0)
	var current *int64
	if live != nil {
		rev = live.revision
		current = &rev
	}
	if live == nil && (expected == nil || *expected == 0) || live != nil && expected != nil && *expected > 0 && *expected == rev {
		return true
	}
	if live != nil && equal != nil && equal(live) {
		return false
	}
	p.conflicts = append(p.conflicts, billing.CatalogConflict{
		Object: obj.kind, Key: obj.ownKey(), ProductKey: obj.productKey(),
		ExpectedRevision: expected, CurrentRevision: current,
	})
	return false
}

func catalogFieldsEqual(st *catalogObjectState, fields map[string]json.RawMessage) bool {
	for name, value := range fields {
		if !bytes.Equal(st.fields[name], value) {
			return false
		}
	}
	return true
}

// A stale provider declaration can only agree with the local record. It is
// never authorized to fetch terms, move bindings or alter inherited access.
func providerDeclarationEqual(st *catalogObjectState, decl catalogwire.ApplyProviderPrice) bool {
	rail := st.binding[models.RailKeyRail]
	if checkProviderPriceRail(decl.PSP, rail, decl) != nil {
		return false
	}
	provider := decl.References()
	provider["psp"] = decl.PSP
	if !bytes.Equal(st.fields["provider"], catalogJSON(provider)) {
		return false
	}
	current, err := documentProviderPrice(st)
	if err != nil || current == nil {
		return false
	}
	if decl.OneOff != (string(current["one_off"]) == "true") ||
		decl.AccessDurationHours.Set != (string(st.fields["provider_access_default"]) == "false") {
		return false
	}
	if decl.AccessDurationHours.Set {
		var access *int
		if !decl.AccessDurationHours.Null {
			access = &decl.AccessDurationHours.Value
		}
		if !bytes.Equal(st.fields["access_duration_hours"], catalogJSON(access)) {
			return false
		}
	}
	interval := st.fields["billing_interval_hours"]
	if decl.OneOff {
		interval = current["billing_interval_hours"]
	}
	if decl.BillingIntervalHours != nil && !bytes.Equal(interval, catalogJSON(decl.BillingIntervalHours)) {
		return false
	}
	fields := map[string]json.RawMessage{}
	currency := string(decl.Currency)
	if currency == "" && rail == string(models.RailNMI) {
		currency = "USD"
	}
	if currency != "" {
		fields["currency"] = catalogJSON(moneyutil.NormalizeCurrency(currency))
	}
	if decl.UnitAmount != nil {
		fields["unit_amount"] = catalogOptionalMoney(decl.UnitAmount)
	}
	if rail == string(models.RailCCBill) {
		fields["trial_unit_amount"] = catalogOptionalMoney(decl.TrialUnitAmount)
		fields["trial_duration_hours"] = catalogJSON(decl.TrialDurationHours)
	}
	if decl.Archived.Set {
		fields["archived"] = catalogJSON(decl.Archived.Value)
	}
	return catalogFieldsEqual(st, fields)
}

func renamedProducts(live catalogState, pairs []catalogwire.EntitlementReplacement) (map[string]json.RawMessage, error) {
	out := map[string]json.RawMessage{}
	if len(pairs) == 0 {
		return out, nil
	}
	for obj, state := range live {
		if obj.kind != billing.CatalogObjectProduct {
			continue
		}
		var keys []string
		if err := json.Unmarshal(state.fields["entitlements"], &keys); err != nil {
			return nil, err
		}
		next := slices.Clone(keys)
		for _, pair := range pairs {
			if i := slices.Index(next, pair.From); i >= 0 {
				next = slices.Delete(next, i, i+1)
				if pair.To != "" && !slices.Contains(next, pair.To) {
					next = append(next, pair.To)
				}
			}
		}
		slices.Sort(next)
		if !slices.Equal(next, keys) {
			out[obj.key] = catalogJSON(next)
		}
	}
	return out, nil
}

// catalogApplyChanges records resulting revisions for the receipt. Writers
// already advance their rows. Product limits and meter projections are handled
// here when they changed without a direct row write.
func catalogApplyChanges(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, before, after catalogState) ([]billing.CatalogChange, error) {
	diff := diffCatalogState(before, after)
	revisions, err := stepUnmovedRevisions(ctx, q, merchantID, before, after, diff)
	if err != nil {
		return nil, err
	}
	changes := make([]billing.CatalogChange, 0, len(diff.changed))
	for _, obj := range slices.SortedFunc(maps.Keys(diff.changed), compareCatalogObjects) {
		fields := diff.changed[obj]
		if fields == nil {
			fields = []string{}
		}
		changes = append(changes, billing.CatalogChange{
			Object: obj.kind, Key: obj.ownKey(), ProductKey: obj.productKey(), Fields: fields, Revision: revisions[obj],
		})
	}
	return changes, nil
}

// FindingCatalogConflicts is the one finding that names the objects the
// latest catalog document skipped because its revisions were stale.
const FindingCatalogConflicts reconcile.FindingType = "life.catalog.conflicts"

const catalogConflictsSubject = "catalog"

// reportCatalogConflicts keeps the finding in step with the latest document:
// opened or updated while it skips objects, closed once one applies whole.
func (s *Service) reportCatalogConflicts(ctx context.Context, receipt *billing.CatalogApplicationReceipt) error {
	store := &reconcile.PGStore{DB: s.catalogDatabase()}
	if len(receipt.Conflicts) == 0 {
		return store.ResolveRaisedFinding(ctx, FindingCatalogConflicts, catalogConflictsSubject)
	}
	lines := make([]string, len(receipt.Conflicts))
	for i, conflict := range receipt.Conflicts {
		lines[i] = conflict.String()
	}
	_, err := store.RaiseFinding(ctx, reconcile.RaisedFinding{
		Type: FindingCatalogConflicts, SubjectKey: catalogConflictsSubject, Severity: reconcile.SeverityMedium,
		RecommendedAction: fmt.Sprintf("The catalog document %s skipped %d object(s) because their revisions changed. Read the live catalog and reapply the intended changes.", receipt.ApplicationID, len(receipt.Conflicts)),
		Evidence:          map[string]any{"application_id": receipt.ApplicationID, "conflicts": lines},
	})
	return err
}
