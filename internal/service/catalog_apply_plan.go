package service

import (
	"bytes"
	"context"
	"encoding/json"
	"maps"
	"slices"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	catalogwire "github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/currency"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

// catalogPlan is what applying a document changes, from one locked
// snapshot: each declaration that differs from the live object, whole, and
// each live product and price key the document does not declare, to
// archive. fields names the products whose own fields it writes; a product
// listed only for its prices keeps them.
type catalogPlan struct {
	document catalogwire.Application
	fields   map[string]bool
	renamed  map[string]json.RawMessage
	archive  []catalogObject
	// units are the merchant's own units, whose scales its allowances'
	// amounts take.
	units currency.Registry
}

func planCatalogApplication(params catalogwire.Application, live catalogState, usage bool, units currency.Registry) (catalogPlan, error) {
	plan := catalogPlan{units: units, document: catalogwire.Application{
		SchemaVersion: params.SchemaVersion,
		Products:      map[string]catalogwire.ApplyProduct{},
		Meters:        map[string]catalogwire.ApplyMeter{},
		Allowances:    map[string]catalogwire.ApplyAllowance{},
	}, fields: map[string]bool{}}
	renamed, err := renamedProducts(live, params.EntitlementReplacements)
	if err != nil {
		return plan, err
	}
	if len(renamed) > 0 {
		plan.renamed = renamed
		plan.document.EntitlementReplacements = params.EntitlementReplacements
	}
	plan.planGrants(params, live)
	for _, key := range slices.Sorted(maps.Keys(params.Products)) {
		decl := params.Products[key]
		// A declaration the apply refuses is planned, to fail on its own.
		fields, err := documentProductFields(key, decl)
		current := live[productObject(key)]
		if entitlements, ok := plan.renamed[key]; ok {
			replaced := *current
			replaced.fields = maps.Clone(current.fields)
			replaced.fields["entitlements"] = entitlements
			current = &replaced
		}
		product := decl
		product.Prices, product.ProviderPrices = nil, nil
		if err != nil || current == nil || !catalogFieldsEqual(current, fields) {
			plan.fields[key] = true
		}
		for name, price := range decl.Prices {
			if st := live[priceObject(key, name)]; st == nil || !priceDeclarationEqual(st, price) {
				product.Prices = putDeclaration(product.Prices, name, price)
			}
		}
		for name, price := range decl.ProviderPrices {
			if st := live[priceObject(key, name)]; st == nil || !providerDeclarationEqual(st, price) {
				product.ProviderPrices = putDeclaration(product.ProviderPrices, name, price)
			}
		}
		if plan.fields[key] || len(product.Prices)+len(product.ProviderPrices) > 0 {
			plan.document.Products[key] = product
		}
	}
	// What the document does not declare is archived, from the catalog's own
	// state: each live product, and each live price key of a product it
	// declares, but a metered one without the event store or a provider
	// price only an id names, which no document can declare.
	for obj, st := range live {
		if string(st.fields["archived"]) != "false" {
			continue
		}
		decl, declared := params.Products[obj.key]
		switch {
		case obj.kind == billing.CatalogObjectProduct && !declared:
		case obj.kind != billing.CatalogObjectPrice || !declared:
			continue
		case hasKey(decl.Prices, obj.priceKey) || hasKey(decl.ProviderPrices, obj.priceKey):
			continue
		case string(st.fields["kind"]) == `"metered"` && !usage:
			continue
		case len(st.fields["provider"]) > 0 && string(st.fields["provider"]) != "null":
			if current, err := documentProviderPrice(st); err != nil || current == nil {
				continue
			}
		}
		plan.archive = append(plan.archive, obj)
	}
	slices.SortFunc(plan.archive, compareCatalogObjects)
	for key, decl := range params.Meters {
		if st := live[meterObject(key)]; st == nil || !catalogFieldsEqual(st, documentMeterFields(key, decl)) {
			plan.document.Meters[key] = decl
		}
	}
	for key, decl := range params.Allowances {
		fields, err := documentAllowanceFields(key, decl, units)
		if st := live[allowanceObject(key)]; err != nil || st == nil || !catalogFieldsEqual(st, fields) {
			plan.document.Allowances[key] = decl
		}
	}
	return plan, nil
}

func hasKey[T any](m map[string]T, key string) bool {
	_, ok := m[key]
	return ok
}

func putDeclaration[T any](m map[string]T, key string, value T) map[string]T {
	if m == nil {
		m = map[string]T{}
	}
	m[key] = value
	return m
}

// planGrants plans the keys every customer and each trust tier hold: a list
// the document leaves out is emptied.
func (p *catalogPlan) planGrants(params catalogwire.Application, live catalogState) {
	grants := map[string][]string{"": params.DefaultEntitlements.Value}
	maps.Copy(grants, params.TierEntitlements)
	for obj := range live {
		if _, declared := grants[obj.key]; obj.kind == billing.CatalogObjectGrant && !declared {
			grants[obj.key] = nil
		}
	}
	for _, tier := range slices.Sorted(maps.Keys(grants)) {
		keys := append([]string{}, slices.Sorted(slices.Values(grants[tier]))...)
		current := live[grantObject(tier)]
		if current == nil && len(keys) == 0 || current != nil && bytes.Equal(current.fields["entitlements"], catalogJSON(keys)) {
			continue
		}
		if tier == "" {
			p.document.DefaultEntitlements = catalogwire.Value(keys)
			continue
		}
		if p.document.TierEntitlements == nil {
			p.document.TierEntitlements = map[string][]string{}
		}
		p.document.TierEntitlements[tier] = keys
	}
}

func catalogFieldsEqual(st *catalogObjectState, fields map[string]json.RawMessage) bool {
	for name, value := range fields {
		if !bytes.Equal(st.fields[name], value) {
			return false
		}
	}
	return true
}

// priceDeclarationEqual reports a price of ours the declaration already
// describes: the key's current version, with the declared terms.
func priceDeclarationEqual(st *catalogObjectState, price catalogwire.ApplyPrice) bool {
	return bytes.Equal(st.fields["kind"], catalogJSON(price.Kind)) &&
		(price.Kind == catalogwire.PriceMetered || string(st.fields["provider"]) == "null") &&
		(price.ID == "" || price.ID == st.publicID.String()) &&
		catalogFieldsEqual(st, documentPriceFields(price))
}

// providerDeclarationEqual reports a provider price the declaration already
// describes, from the local record alone: no provider is asked.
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
	fields := map[string]json.RawMessage{"archived": catalogJSON(decl.Archived.Value)}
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
// already advance their rows. Product allowances and meter projections are handled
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
