package manage

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	catalogwire "github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/catalogrules"
	"github.com/open-rails/openrails/internal/catalogrules/syntax"
	"github.com/open-rails/openrails/internal/currency"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/modules/allowances"
	"github.com/open-rails/openrails/internal/modules/catalog"
	"github.com/open-rails/openrails/internal/shared/apperr"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

// A catalog object is what a document declares and an edit changes: a
// product, one of its price keys (every version, ours or a provider's), a
// meter or an allowance. Each carries a revision; a document applies an object
// whole or fails it.
type catalogObject struct {
	kind     billing.CatalogObjectKind
	key      string // product or meter key; a price's product key
	priceKey string
}

func productObject(key string) catalogObject {
	return catalogObject{kind: billing.CatalogObjectProduct, key: key}
}
func priceObject(product, key string) catalogObject {
	return catalogObject{kind: billing.CatalogObjectPrice, key: product, priceKey: key}
}
func meterObject(key string) catalogObject {
	return catalogObject{kind: billing.CatalogObjectMeter, key: key}
}
func allowanceObject(key string) catalogObject {
	return catalogObject{kind: billing.CatalogObjectAllowance, key: key}
}

// grantObject is the keys catalog_grants give every customer.
func grantObject() catalogObject {
	return catalogObject{kind: billing.CatalogObjectGrant}
}

// ownKey is the object's own key: a price's key, otherwise key.
func (o catalogObject) ownKey() string {
	if o.kind == billing.CatalogObjectPrice {
		return o.priceKey
	}
	return o.key
}

func (o catalogObject) productKey() *string {
	if o.kind != billing.CatalogObjectPrice {
		return nil
	}
	key := o.key
	return &key
}

func (o catalogObject) String() string {
	switch {
	case o.kind == billing.CatalogObjectPrice:
		return fmt.Sprintf("price %s/%s", o.key, o.priceKey)
	case o.kind == billing.CatalogObjectGrant:
		return "default_entitlements"
	}
	return fmt.Sprintf("%s %s", o.kind, o.key)
}

func compareCatalogObjects(a, b catalogObject) int {
	return strings.Compare(string(a.kind)+"\x00"+a.key+"\x00"+a.priceKey, string(b.kind)+"\x00"+b.key+"\x00"+b.priceKey)
}

// catalogFields are each object's owned fields, in the order results list them.
var catalogFields = map[billing.CatalogObjectKind][]string{
	billing.CatalogObjectProduct:   {"display_name", "description", "tier_group", "tier_rank", "archived", "ownership", "tax_code", "shipping_profile", "shipping_spec", "entitlements", "required_entitlements", "credit_grant"},
	billing.CatalogObjectPrice:     {"kind", "currency", "metered", "effective_from", "effective_until", "unit_amount", "access_duration_hours", "billing_interval_hours", "billing_interval_months", "provider_access_default", "customer_amount", "quantity", "archived", "sell_via", "provider"},
	billing.CatalogObjectMeter:     {"event_type", "value_property", "aggregation", "unit", "dimensions"},
	billing.CatalogObjectAllowance: {"meter", "amount", "levels", "usage_period", "overage", "overrun", "max_rollover_amount", "min_rollover_amount", "preserve_overage_at_reset"},
	billing.CatalogObjectGrant:     {"entitlements"},
}

// catalogObjectState is one object as stored: each field as the document
// writes it, and content that changes the object without being a field of
// its own, such as provider links.
type catalogObjectState struct {
	revision  int64
	fields    map[string]json.RawMessage
	hidden    json.RawMessage
	productID uuid.UUID
	priceID   uuid.UUID         // a price key's current version
	publicID  billing.PriceID   // and its public id
	binding   map[string]string // a provider price's binding at its PSP
}

type catalogState map[catalogObject]*catalogObjectState

func catalogJSON(v any) json.RawMessage {
	raw, err := json.Marshal(v)
	if err != nil {
		panic(fmt.Sprintf("catalog value: %v", err))
	}
	return raw
}

// A catalog object's fields hold money as its rows store it, native units of
// its currency: the history records them so. A declaration's major-unit
// decimals convert at its currency's scale in the merchant's registry.

func catalogMoney(v int64) json.RawMessage { return catalogJSON(strconv.FormatInt(v, 10)) }

// declaredMoney is a declared decimal amount in code as a field holds it.
func declaredMoney(units currency.Registry, code catalogwire.Currency, d catalogwire.Decimal) (json.RawMessage, error) {
	if d == "" {
		d = "0"
	}
	n, err := moneyutil.ParseWire(units, string(code), d)
	if err != nil {
		return nil, err
	}
	return catalogMoney(n), nil
}

// declaredCredit is a declared credit grant as a product's field holds it:
// normalized, in native units.
func declaredCredit(units currency.Registry, spec *catalogwire.CreditGrantSpec) (json.RawMessage, error) {
	normalized, err := normalizeCreditGrant(spec)
	if err != nil || normalized == nil {
		return json.RawMessage("null"), err
	}
	stored, err := models.StoredCreditGrant(units, normalized)
	if err != nil {
		return nil, apperr.Invalidf("%v", err).WithParam("credit_grant")
	}
	return catalogJSON(stored), nil
}

func catalogOptionalHours(v *int32) json.RawMessage {
	if v == nil {
		return json.RawMessage("null")
	}
	return catalogJSON(int(*v))
}

func catalogOptionalText(v *string) json.RawMessage {
	if v == nil || *v == "" {
		return json.RawMessage("null")
	}
	return catalogJSON(*v)
}

func catalogOptionalTime(v *time.Time) json.RawMessage {
	if v == nil {
		return json.RawMessage("null")
	}
	return catalogJSON(v.UTC())
}

func productStateFields(p gen.ListCatalogStateProductsRow, units currency.Registry) (map[string]json.RawMessage, error) {
	entitlements := slices.Sorted(slices.Values(p.Entitlements))
	credit := json.RawMessage("null")
	if len(p.CreditGrant) > 0 && string(p.CreditGrant) != "null" {
		var stored models.CreditGrant
		if err := json.Unmarshal(p.CreditGrant, &stored); err != nil {
			return nil, fmt.Errorf("product %q wallet grant: %w", p.Key, err)
		}
		spec, err := stored.Wire(units)
		if err != nil {
			return nil, fmt.Errorf("product %q wallet grant: %w", p.Key, err)
		}
		if credit, err = declaredCredit(units, spec); err != nil {
			return nil, err
		}
	}
	shipSpec := json.RawMessage("null")
	if len(p.ShippingSpec) > 0 && string(p.ShippingSpec) != "null" {
		var spec catalogwire.ShippingSpec
		if err := json.Unmarshal(p.ShippingSpec, &spec); err != nil {
			return nil, fmt.Errorf("product %q shipping_spec: %w", p.Key, err)
		}
		shipSpec = catalogJSON(spec)
	}
	return map[string]json.RawMessage{
		"display_name":          catalogJSON(p.DisplayName),
		"description":           catalogJSON(p.Description),
		"tier_group":            catalogOptionalText(p.TierGroup),
		"tier_rank":             catalogJSON(int(p.TierRank)),
		"archived":              catalogJSON(p.Archived),
		"ownership":             catalogOptionalText(p.Ownership),
		"tax_code":              catalogOptionalText(p.TaxCode),
		"shipping_profile":      catalogOptionalText(p.ShippingProfile),
		"shipping_spec":         shipSpec,
		"entitlements":          catalogJSON(append([]string{}, entitlements...)),
		"credit_grant":          credit,
		"required_entitlements": catalogJSON(append([]string{}, p.RequiredEntitlements...)),
	}, nil
}

// readCatalogState reads every catalog object of the merchant in the
// transaction that holds its catalog lock.
// catalogState is the merchant's catalog as stored, its allowances' amounts
// written at the merchant's units' scales.
func (s *Service) catalogState(ctx context.Context, q *gen.Queries, merchantID uuid.UUID) (catalogState, error) {
	units, err := s.merchantUnits(ctx)
	if err != nil {
		return nil, err
	}
	return readCatalogState(ctx, q, merchantID, units)
}

func readCatalogState(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, units currency.Registry) (catalogState, error) {
	state := catalogState{}
	meters, err := readCatalogMeters(ctx, q, merchantID)
	if err != nil {
		return nil, err
	}
	products, err := q.ListCatalogStateProducts(ctx, merchantID)
	if err != nil {
		return nil, err
	}
	productKeys := make(map[uuid.UUID]string, len(products))
	for _, p := range products {
		productKeys[p.ID] = p.Key
		fields, err := productStateFields(p, units)
		if err != nil {
			return nil, err
		}
		state[productObject(p.Key)] = &catalogObjectState{revision: p.Revision, productID: p.ID, fields: fields}
	}
	prices, err := q.ListCatalogStatePrices(ctx, merchantID)
	if err != nil {
		return nil, err
	}
	for _, p := range prices {
		obj := priceObject(productKeys[p.ProductID], p.Key)
		// Rows come oldest version first: the key's current version is its
		// newest live one, or else its newest archived one.
		if prior := state[obj]; prior != nil && string(prior.fields["archived"]) == "false" && p.Archived {
			continue
		}
		if p.Kind == string(catalogwire.PriceMetered) {
			price := models.MeteredPrice{Meter: models.DerefStr(p.MeterKey)}
			if err := json.Unmarshal(p.MeteredTerms, &price.MeteredTerms); err != nil {
				return nil, fmt.Errorf("price %q metered terms: %w", p.Key, err)
			}
			state[obj] = &catalogObjectState{revision: p.KeyRevision, productID: p.ProductID, priceID: p.ID, publicID: billing.PriceID(p.PublicID),
				fields: map[string]json.RawMessage{
					"kind":            catalogJSON(p.Kind),
					"currency":        catalogJSON(models.DerefStr(p.Currency)),
					"archived":        catalogJSON(p.Archived),
					"metered":         catalogJSON(price),
					"effective_from":  catalogOptionalTime(p.EffectiveFrom),
					"effective_until": catalogOptionalTime(p.EffectiveUntil),
				}}
			continue
		}
		customer := json.RawMessage("null")
		if len(p.CustomerAmount) > 0 && string(p.CustomerAmount) != "null" {
			var amount models.CustomerAmount
			if err := json.Unmarshal(p.CustomerAmount, &amount); err != nil {
				return nil, fmt.Errorf("price %q customer amount: %w", p.Key, err)
			}
			customer = catalogJSON(amount)
		}
		quantity := json.RawMessage("null")
		if len(p.Quantity) > 0 && string(p.Quantity) != "null" {
			var q catalogwire.Quantity
			if err := json.Unmarshal(p.Quantity, &q); err != nil {
				return nil, fmt.Errorf("price %q quantity: %w", p.Key, err)
			}
			quantity = catalogJSON(q)
		}
		var links map[string]map[string]string
		if err := json.Unmarshal(p.PspLinks, &links); err != nil {
			return nil, fmt.Errorf("price %q links: %w", p.Key, err)
		}
		provider, plans := json.RawMessage("null"), map[string]map[string]string{}
		if p.ProviderOwned && len(links) == 0 && len(p.ProviderSnapshot) > 0 {
			var prior map[string]string
			if err := json.Unmarshal(p.ProviderSnapshot, &prior); err != nil {
				return nil, err
			}
			links = map[string]map[string]string{prior["psp_key"]: prior}
		}
		var binding map[string]string
		for key, link := range links {
			if p.ProviderOwned {
				provider, binding = catalogJSON(providerFieldValue(key, link)), link
			} else {
				plans[key] = link
			}
		}
		sellVia := json.RawMessage("null")
		if p.SellVia != nil {
			sellVia = catalogJSON(p.SellVia)
		}
		state[obj] = &catalogObjectState{revision: p.KeyRevision, productID: p.ProductID, priceID: p.ID, publicID: billing.PriceID(p.PublicID), binding: binding, hidden: catalogJSON(plans), fields: map[string]json.RawMessage{
			"kind":                    catalogJSON(p.Kind),
			"currency":                catalogJSON(models.DerefStr(p.Currency)),
			"unit_amount":             catalogMoney(models.DerefInt64(p.Amount)),
			"access_duration_hours":   catalogOptionalHours(p.AccessDurationHours),
			"billing_interval_hours":  catalogOptionalHours(p.BillingIntervalHours),
			"billing_interval_months": catalogOptionalHours(p.BillingIntervalMonths), "provider_access_default": catalogJSON(p.ProviderAccessDefault),
			"customer_amount": customer,
			"quantity":        quantity,
			"archived":        catalogJSON(p.Archived),
			"sell_via":        sellVia,
			"provider":        provider,
		}}
	}
	revisions, err := q.ListCatalogMeterRevisions(ctx, merchantID)
	if err != nil {
		return nil, err
	}
	meterRevisions := make(map[string]gen.ListCatalogMeterRevisionsRow, len(revisions))
	for _, r := range revisions {
		meterRevisions[r.Key] = r
	}
	for _, m := range meters {
		record := meterRevisions[m.Key]
		state[meterObject(m.Key)] = &catalogObjectState{revision: record.Revision, fields: catalogMeterValues(m)}
	}
	definitions, err := allowances.Definitions(ctx, q, merchantID)
	if err != nil {
		return nil, err
	}
	for _, d := range definitions {
		state[allowanceObject(d.Key)] = &catalogObjectState{revision: d.Revision, fields: catalogAllowanceValues(d, units)}
	}
	grants, err := q.ListCatalogGrants(ctx, merchantID)
	if err != nil {
		return nil, err
	}
	for _, g := range grants {
		state[grantObject()] = &catalogObjectState{revision: g.Revision, fields: map[string]json.RawMessage{
			"entitlements": catalogJSON(append([]string{}, slices.Sorted(slices.Values(g.Entitlements))...)),
		}}
	}
	return state, nil
}

// catalogAllowanceValues are an allowance's fields as the document writes
// them: amounts in major units at the scale of their currency (units: the
// merchant's own), a rollover amount of 0 left out.
func catalogAllowanceValues(d allowances.Definition, units currency.Registry) map[string]json.RawMessage {
	w := allowanceView(d, units)
	optional := func(a catalogwire.AllowanceAmount, v int64) json.RawMessage {
		if v == 0 {
			return json.RawMessage("null")
		}
		return catalogJSON(a)
	}
	return map[string]json.RawMessage{
		"meter": catalogJSON(d.Meter), "amount": catalogJSON(w.Amount), "levels": catalogJSON(w.Levels), "usage_period": catalogJSON(w.UsagePeriod),
		"overage": catalogJSON(string(d.Overage)), "overrun": catalogJSON(string(d.Overrun)),
		"max_rollover_amount": optional(w.MaxRolloverAmount, d.MaxRolloverAmount), "min_rollover_amount": optional(w.MinRolloverAmount, d.MinRolloverAmount),
		"preserve_overage_at_reset": catalogJSON(d.PreserveOverageAtReset),
	}
}

func catalogMeterValues(m catalogrules.Meter) map[string]json.RawMessage {
	dimensions := json.RawMessage("null")
	if len(m.Dimensions) > 0 {
		dimensions = catalogJSON(m.Dimensions)
	}
	return map[string]json.RawMessage{
		"event_type":     catalogJSON(m.EventType),
		"value_property": catalogJSON(m.ValueProperty),
		"aggregation":    catalogJSON(string(m.Aggregation)),
		"unit":           catalogJSON(m.Unit),
		"dimensions":     dimensions,
	}
}

// documentProductFields are a product declaration's fields, whole: an
// omitted one at its default, valued as the live state holds them.
func documentProductFields(key string, d catalogwire.ApplyProduct, units currency.Registry) (map[string]json.RawMessage, error) {
	entitlements, err := syntax.NormalizeEntitlements(d.Entitlements.Value)
	if err != nil {
		return nil, apperr.Invalidf("product %q: %v", key, err)
	}
	entitlements = append([]string{}, entitlements...)
	slices.Sort(entitlements)
	required, err := syntax.NormalizeRequiredEntitlements(d.RequiredEntitlements.Value)
	if err != nil {
		return nil, apperr.Invalidf("product %q: %v", key, err)
	}
	credit := json.RawMessage("null")
	if d.CreditGrant.Set && !d.CreditGrant.Null {
		if credit, err = declaredCredit(units, &d.CreditGrant.Value); err != nil {
			return nil, err
		}
	}
	ownership := string(d.Ownership.Value)
	var shipProfile *string
	if d.ShippingProfile.Set && !d.ShippingProfile.Null {
		v := strings.TrimSpace(d.ShippingProfile.Value)
		shipProfile = &v
	}
	return map[string]json.RawMessage{
		"display_name":          catalogJSON(d.DisplayName.Value),
		"description":           catalogJSON(d.Description.Value),
		"tier_group":            catalogOptionalText(&d.TierGroup.Value),
		"tier_rank":             catalogJSON(d.TierRank.Value),
		"archived":              catalogJSON(d.Archived.Value),
		"ownership":             catalogOptionalText(&ownership),
		"shipping_profile":      catalogOptionalText(shipProfile),
		"shipping_spec":         optionalField(d.ShippingSpec),
		"entitlements":          catalogJSON(entitlements),
		"required_entitlements": catalogJSON(append([]string{}, required...)),
		"credit_grant":          credit,
	}, nil
}

// optionalField is a field's value as stored: null when omitted or null.
func optionalField[T any](f catalogwire.Field[T]) json.RawMessage {
	if !f.Set || f.Null {
		return json.RawMessage("null")
	}
	return catalogJSON(f.Value)
}

// documentPriceFields are a price declaration's fields, whole, as the live
// state holds them: access an hourly recurring price does not declare
// follows its billing interval.
func documentPriceFields(d catalogwire.ApplyPrice, units currency.Registry) (map[string]json.RawMessage, error) {
	code := catalogwire.Currency(moneyutil.NormalizeCurrency(string(d.Currency.Value)))
	currency := catalogJSON(code)
	if d.Kind == catalogwire.PriceMetered || d.ApplyFixedPrice == nil {
		metered, err := models.StoredMetered(units, code, d.Metered)
		if err != nil {
			return nil, apperr.Invalidf("metered price: %v", err)
		}
		return map[string]json.RawMessage{"kind": catalogJSON(d.Kind), "currency": currency, "archived": catalogJSON(d.Archived.Value), "metered": catalogJSON(metered)}, nil
	}
	access := optionalField(d.AccessDurationHours)
	if string(access) == "null" && d.BillingIntervalHours.Set && !d.BillingIntervalHours.Null {
		access = catalogJSON(d.BillingIntervalHours.Value)
	}
	unitAmount, err := declaredMoney(units, code, d.UnitAmount.Value)
	if err != nil {
		return nil, apperr.Invalidf("unit_amount: %v", err).WithParam("unit_amount")
	}
	customer := json.RawMessage("null")
	if d.CustomerAmount.Set && !d.CustomerAmount.Null {
		stored, err := models.StoredCustomerAmount(units, code, &d.CustomerAmount.Value)
		if err != nil {
			return nil, apperr.Invalidf("%v", err).WithParam("customer_amount")
		}
		customer = catalogJSON(stored)
	}
	return map[string]json.RawMessage{
		"kind":                    catalogJSON(d.Kind),
		"currency":                currency,
		"unit_amount":             unitAmount,
		"access_duration_hours":   access,
		"billing_interval_hours":  optionalField(d.BillingIntervalHours),
		"billing_interval_months": optionalField(d.BillingIntervalMonths),
		"customer_amount":         customer,
		"quantity":                optionalField(d.Quantity),
		"archived":                catalogJSON(d.Archived.Value),
		"sell_via":                optionalField(d.SellVia),
	}, nil
}

// documentProviderPriceFields are a provider price declaration's fields: its
// provider object and the terms read for it.
func documentProviderPriceFields(d catalogwire.ApplyProviderPrice, prepared *providerPrice) map[string]json.RawMessage {
	values := map[string]json.RawMessage{"archived": catalogJSON(d.Archived.Value)}
	if prepared != nil {
		req := prepared.request
		maps.Copy(values, map[string]json.RawMessage{
			"provider":                catalogJSON(providerFieldValue(d.PSP, prepared.link)),
			"currency":                catalogJSON(req.Currency),
			"unit_amount":             catalogMoney(prepared.terms.unitAmount),
			"access_duration_hours":   catalogJSON(req.AccessDurationHours),
			"billing_interval_hours":  catalogJSON(req.BillingIntervalHours),
			"billing_interval_months": catalogJSON(prepared.months),
			"provider_access_default": catalogJSON(prepared.accessDefault),
		})
	}
	return values
}

// providerFieldValue is a provider price's provider field: its PSP and the
// provider's identifiers.
func providerFieldValue(psp string, link map[string]string) map[string]string {
	out := providerRefs(link)
	out["psp"] = psp
	return out
}

// documentMeterFields are a meter declaration's fields, whole, normalized as
// the apply stores them.
func documentMeterFields(key string, d catalogwire.ApplyMeter) map[string]json.RawMessage {
	spec := catalogrules.Meter{Key: key, EventType: d.EventType.Value, ValueProperty: d.ValueProperty.Value, Aggregation: d.Aggregation.Value, Unit: d.Unit.Value, Dimensions: d.Dimensions.Value}
	_ = catalogrules.ValidateMeter("meter", &spec)
	return catalogMeterValues(spec)
}

// documentAllowanceFields are an allowance declaration's fields, whole, with the
// defaults the apply gives them.
func documentAllowanceFields(key string, d catalogwire.ApplyAllowance, units currency.Registry) (map[string]json.RawMessage, error) {
	def, err := declaredAllowance(key, d, units)
	if err != nil {
		return nil, err
	}
	return catalogAllowanceValues(def, units), nil
}

// emptyCatalogValue is a field at its default: a document leaves it out.
func emptyCatalogValue(raw json.RawMessage) bool {
	switch string(raw) {
	case "null", `""`, "[]", "{}", "false", "0":
		return true
	}
	return false
}

// changedFields are the fields of an object that differ between two states;
// for a new object, those it holds a value for.
func changedFields(kind billing.CatalogObjectKind, before, after *catalogObjectState) []string {
	var out []string
	for _, field := range catalogFields[kind] {
		switch {
		case after == nil:
		case before == nil:
			if !emptyCatalogValue(after.fields[field]) {
				out = append(out, field)
			}
		case !bytes.Equal(before.fields[field], after.fields[field]):
			out = append(out, field)
		}
	}
	return out
}

// catalogDiff is what one catalog write changed: per object, its changed
// fields. Changes to provider bindings can have no changed public field.
type catalogDiff struct {
	changed map[catalogObject][]string
	gone    []catalogObject
}

func diffCatalogState(before, after catalogState) catalogDiff {
	d := catalogDiff{changed: map[catalogObject][]string{}}
	for obj, a := range after {
		b := before[obj]
		fields := changedFields(obj.kind, b, a)
		if len(fields) > 0 || b == nil || b.revision != a.revision || !bytes.Equal(b.hidden, a.hidden) {
			d.changed[obj] = fields
		}
	}
	for obj := range before {
		if after[obj] == nil {
			d.gone = append(d.gone, obj)
		}
	}
	slices.SortFunc(d.gone, compareCatalogObjects)
	return d
}

// stepUnmovedRevisions advances each changed object whose own row did not
// already, and returns the revision of each changed object.
func stepUnmovedRevisions(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, before, after catalogState, d catalogDiff) (map[catalogObject]int64, error) {
	out := make(map[catalogObject]int64, len(d.changed))
	var products []uuid.UUID
	var meters []string
	for _, obj := range slices.SortedFunc(maps.Keys(d.changed), compareCatalogObjects) {
		a, b := after[obj], before[obj]
		out[obj] = a.revision
		if b == nil || a.revision != b.revision {
			continue
		}
		switch obj.kind {
		case billing.CatalogObjectProduct:
			products = append(products, a.productID)
		case billing.CatalogObjectMeter:
			meters = append(meters, obj.key)
		default:
			continue
		}
		out[obj] = a.revision + 1
	}
	if len(products) > 0 {
		if _, err := catalog.Write(ctx, q, merchantID, func(q *gen.Queries) (int64, error) {
			return q.StepProductRevisions(ctx, gen.StepProductRevisionsParams{MerchantID: merchantID, ProductIds: products})
		}); err != nil {
			return nil, err
		}
	}
	if len(meters) > 0 {
		if _, err := catalog.Write(ctx, q, merchantID, func(q *gen.Queries) (int64, error) {
			return q.StepMeterRevisions(ctx, gen.StepMeterRevisionsParams{MerchantID: merchantID, Keys: meters})
		}); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// errRevisionMismatch refuses an edit whose object moved past the revision
// it expected; the caller reloads and retries.
func errRevisionMismatch(obj string, expected, current int64) error {
	e := apperr.New(409, billing.CodeRevisionMismatch, fmt.Sprintf("%s is at revision %d, not %d: it changed since it was read", obj, current, expected))
	return e.WithMetadata(map[string]any{"revision": current})
}

// checkRevision refuses an edit sent with a revision the object is no longer
// at. A missing object is at revision 0.
func checkRevision(obj string, expected *int64, current int64) error {
	if expected == nil || *expected == current {
		return nil
	}
	return errRevisionMismatch(obj, *expected, current)
}

// expectCatalogRevision checks an edit's expected revision against the
// object as the mutation found it.
func (s *Service) expectCatalogRevision(obj catalogObject, expected *int64) error {
	if expected == nil {
		return nil
	}
	var current int64
	if state := s.catalog.before[obj]; state != nil {
		current = state.revision
	}
	return checkRevision(obj.String(), expected, current)
}
