package manage

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strconv"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	catalogwire "github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/currency"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

// CatalogDocument is the merchant's live catalog as the document ApplyCatalog
// takes. It includes retained metered schedules, even for ended offers and
// archived products. Without the event store it leaves out metered prices,
// which ApplyCatalog then leaves as they are, and keeps meters and allowances.
// It is written whole, past a submitted document's caps:
// CatalogDocumentRefusal says whether it applies back as one file.
func (s *Service) CatalogDocument(ctx context.Context) (*catalogwire.Application, error) {
	return catalogReadLocked(ctx, s, func(ctx context.Context, scoped *Service) (*catalogwire.Application, error) {
		mid, err := merchant.Require(ctx)
		if err != nil {
			return nil, err
		}
		state, err := scoped.catalogState(ctx, scoped.catalogDatabase().Gen(ctx), mid.UUID())
		if err != nil {
			return nil, err
		}
		units, err := scoped.merchantUnits(ctx)
		if err != nil {
			return nil, err
		}
		return catalogDocument(state, s.rt.EventStore != nil, units)
	})
}

// CatalogDocumentRefusal is why ApplyCatalog would refuse document as one
// file: past a document's caps, or declaring what needs the event store.
func (s *Service) CatalogDocumentRefusal(document catalogwire.Application) error {
	if err := document.Validate(); err != nil {
		return err
	}
	return s.refuseUsageCatalog(document)
}

// catalogDocument is the live state written as a document and decoded as
// one, without a submitted document's caps: its native amounts as major-unit
// decimals at their currency's scale in units.
func catalogDocument(state catalogState, usage bool, units currency.Registry) (*catalogwire.Application, error) {
	type object = map[string]any
	declared := func(kind billing.CatalogObjectKind, st *catalogObjectState) object {
		out := object{}
		for _, field := range catalogFields[kind] {
			if !emptyCatalogValue(st.fields[field]) {
				out[field] = st.fields[field]
			}
		}
		return out
	}
	products, meters, allowances := map[string]object{}, map[string]object{}, map[string]object{}
	retainedParents := map[string]bool{}
	if usage {
		for obj, st := range state {
			if len(st.schedule) > 0 {
				retainedParents[obj.key] = true
			}
		}
	}
	var defaults json.RawMessage
	for obj, st := range state {
		switch {
		case string(st.fields["archived"]) == "true" && !retainedParents[obj.key]:
		case obj.kind == billing.CatalogObjectProduct:
			product := declared(obj.kind, st)
			// tax_code is tracked in catalog state and history, not in the public catalog document shape.
			delete(product, "tax_code")
			if raw, ok := product["credit_grant"].(json.RawMessage); ok {
				var stored models.CreditGrant
				if err := json.Unmarshal(raw, &stored); err != nil {
					return nil, fmt.Errorf("catalog document: product %s: %w", obj.key, err)
				}
				wire, err := stored.Wire(units)
				if err != nil {
					return nil, fmt.Errorf("catalog document: product %s: %w", obj.key, err)
				}
				product["credit_grant"] = wire
			}
			products[obj.key] = product
		case obj.kind == billing.CatalogObjectMeter:
			meters[obj.key] = declared(obj.kind, st)
		case obj.kind == billing.CatalogObjectAllowance:
			allowances[obj.key] = declared(obj.kind, st)
		case obj.kind == billing.CatalogObjectGrant && emptyCatalogValue(st.fields["entitlements"]):
		case obj.kind == billing.CatalogObjectGrant:
			defaults = st.fields["entitlements"]
		}
	}
	for obj, st := range state {
		product := products[obj.key]
		if obj.kind != billing.CatalogObjectPrice || product == nil || string(st.fields["archived"]) == "true" {
			continue
		}
		metered := string(st.fields["kind"]) == `"metered"`
		if metered && !usage {
			continue
		}
		collection, value := "prices", map[string]json.RawMessage(nil)
		var err error
		if metered || string(st.fields["provider"]) == "null" {
			value, err = documentPrice(st, units)
		} else {
			collection = "provider_prices"
			if value, err = documentProviderPrice(st); err == nil && value != nil {
				err = wireProviderAmount(value, units)
			}
		}
		if err != nil {
			return nil, fmt.Errorf("catalog document: price %s of product %s: %w", obj.priceKey, obj.key, err)
		}
		if value == nil {
			continue
		}
		prices, _ := product[collection].(object)
		if prices == nil {
			prices = object{}
			product[collection] = prices
		}
		prices[obj.priceKey] = value
	}
	document := object{"schema_version": catalogwire.ApplicationSchemaVersion}
	if defaults != nil {
		document["default_entitlements"] = defaults
	}
	for name, collection := range map[string]map[string]object{"products": products, "meters": meters, "allowances": allowances} {
		if len(collection) > 0 {
			document[name] = collection
		}
	}
	raw, err := json.Marshal(document)
	if err != nil {
		return nil, err
	}
	var native nativeDocument
	if err := json.Unmarshal(raw, &native); err != nil {
		return nil, fmt.Errorf("catalog document: %w", err)
	}
	return native.application(), nil
}

// nativeDocument is the catalog's state as a document holds it, its amounts
// bare decimals: decoded without a document's written amounts ("5 USD").
type nativeDocument struct {
	SchemaVersion       int                                   `json:"schema_version"`
	DefaultEntitlements catalogwire.Field[[]string]           `json:"default_entitlements,omitzero"`
	Products            map[string]nativeProduct              `json:"products,omitempty"`
	Meters              map[string]catalogwire.ApplyMeter     `json:"meters,omitempty"`
	Allowances          map[string]catalogwire.ApplyAllowance `json:"allowances,omitempty"`
}

type (
	nativeProductFields catalogwire.ApplyProduct
	nativePrice         struct {
		nativePriceFields
		Schedule []nativeMeteredInterval `json:"schedule,omitempty"`
	}
	nativePriceFields     catalogwire.ApplyPrice
	nativeMeteredInterval catalogwire.MeteredPriceInterval
	nativeProvider        catalogwire.ApplyProviderPrice
)

type nativeProduct struct {
	nativeProductFields
	Prices         map[string]nativePrice    `json:"prices,omitempty"`
	ProviderPrices map[string]nativeProvider `json:"provider_prices,omitempty"`
}

func (d nativeDocument) application() *catalogwire.Application {
	app := &catalogwire.Application{SchemaVersion: d.SchemaVersion, DefaultEntitlements: d.DefaultEntitlements, Meters: d.Meters, Allowances: d.Allowances}
	if len(d.Products) > 0 {
		app.Products = make(map[string]catalogwire.ApplyProduct, len(d.Products))
	}
	for key, p := range d.Products {
		product := catalogwire.ApplyProduct(p.nativeProductFields)
		product.Prices, product.ProviderPrices = nil, nil
		for name, price := range p.Prices {
			if product.Prices == nil {
				product.Prices = map[string]catalogwire.ApplyPrice{}
			}
			decl := catalogwire.ApplyPrice(price.nativePriceFields)
			for _, interval := range price.Schedule {
				decl.Schedule = append(decl.Schedule, catalogwire.MeteredPriceInterval(interval))
			}
			product.Prices[name] = decl
		}
		for name, price := range p.ProviderPrices {
			if product.ProviderPrices == nil {
				product.ProviderPrices = map[string]catalogwire.ApplyProviderPrice{}
			}
			product.ProviderPrices[name] = catalogwire.ApplyProviderPrice(price)
		}
		app.Products[key] = product
	}
	return app
}

// documentPrice is a live price of ours as a document declares it: its
// terms. Access that follows its hourly billing interval is left to follow
// it.
func documentPrice(st *catalogObjectState, units currency.Registry) (map[string]json.RawMessage, error) {
	f := st.fields
	out := map[string]json.RawMessage{"kind": f["kind"]}
	if len(st.schedule) > 0 {
		schedule := make([]nativeMeteredInterval, 0, len(st.schedule))
		for _, w := range st.schedule {
			wire, err := w.Metered.Wire(units, w.Currency)
			if err != nil {
				return nil, err
			}
			entry := catalogwire.MeteredPriceInterval{EffectiveFrom: intervalBound(w.From), EffectiveUntil: intervalBound(w.Until), Metered: wire}
			if w.Currency != "" {
				entry.Currency = catalogwire.Value(w.Currency)
			}
			schedule = append(schedule, nativeMeteredInterval(entry))
		}
		return map[string]json.RawMessage{"kind": f["kind"], "schedule": catalogJSON(schedule)}, nil
	}
	var code catalogwire.Currency
	if err := json.Unmarshal(f["currency"], &code); err != nil {
		return nil, err
	}
	if code != "" {
		out["currency"] = f["currency"]
	}
	unitAmount, err := wireFieldAmount(f["unit_amount"], code, units)
	if err != nil {
		return nil, err
	}
	fixed := map[string]json.RawMessage{"unit_amount": unitAmount}
	for _, field := range []string{"billing_interval_hours", "billing_interval_months", "customer_amount", "quantity", "sell_via"} {
		if !emptyCatalogValue(f[field]) {
			fixed[field] = f[field]
		}
	}
	if raw := fixed["customer_amount"]; raw != nil {
		var stored models.CustomerAmount
		if err := json.Unmarshal(raw, &stored); err != nil {
			return nil, err
		}
		wire, err := stored.Wire(units, code)
		if err != nil {
			return nil, err
		}
		fixed["customer_amount"] = catalogJSON(wire)
	}
	if access := f["access_duration_hours"]; string(access) != "null" && !bytes.Equal(access, f["billing_interval_hours"]) {
		fixed["access_duration_hours"] = access
	}
	out["fixed"] = catalogJSON(fixed)
	return out, nil
}

// wireFieldAmount is a field's native amount as the document's decimal.
func wireFieldAmount(raw json.RawMessage, code catalogwire.Currency, units currency.Registry) (json.RawMessage, error) {
	var text string
	if err := json.Unmarshal(raw, &text); err != nil {
		return nil, err
	}
	native, err := strconv.ParseInt(text, 10, 64)
	if err != nil {
		return nil, err
	}
	d, err := moneyutil.FormatWire(units, native, string(code))
	if err != nil {
		return nil, err
	}
	return catalogJSON(d), nil
}

// wireProviderAmount writes a provider price's declared amount, when it has
// one, as the document's decimal.
func wireProviderAmount(value map[string]json.RawMessage, units currency.Registry) error {
	raw, ok := value["unit_amount"]
	if !ok {
		return nil
	}
	var code catalogwire.Currency
	if err := json.Unmarshal(value["currency"], &code); err != nil {
		return err
	}
	d, err := wireFieldAmount(raw, code, units)
	value["unit_amount"] = d
	return err
}

// documentProviderPrice is a live provider price as a document declares it:
// its PSP and the provider's identifiers, the terms CCBill cannot be asked
// for, and its access when declared. It is nil for a price whose PSP only an
// id names (a superseded one), which no declaration can.
func documentProviderPrice(st *catalogObjectState) (map[string]json.RawMessage, error) {
	f := st.fields
	var provider map[string]string
	if err := json.Unmarshal(f["provider"], &provider); err != nil {
		return nil, err
	}
	if _, err := uuid.Parse(provider["psp"]); err == nil {
		return nil, nil
	}
	out := map[string]json.RawMessage{}
	for key, value := range provider {
		out[key] = catalogJSON(value)
	}
	oneOff := string(f["billing_interval_hours"]) == "null" && string(f["billing_interval_months"]) == "null"
	if oneOff {
		out["one_off"] = catalogJSON(true)
	}
	if string(f["provider_access_default"]) != "true" {
		out["access_duration_hours"] = f["access_duration_hours"]
	}
	switch models.Rail(st.binding[models.RailKeyRail]) {
	case models.RailCCBill:
		interval := f["billing_interval_hours"]
		if oneOff {
			hours, err := strconv.Atoi(st.binding[models.RailKeyProviderBillingInterval])
			if err != nil {
				return nil, fmt.Errorf("its CCBill billing interval is not recorded")
			}
			interval = catalogJSON(hours)
		}
		out["currency"], out["unit_amount"], out["billing_interval_hours"] = f["currency"], f["unit_amount"], interval
	case models.RailNMI:
		if string(f["currency"]) != `"USD"` {
			out["currency"] = f["currency"]
		}
	}
	return out, nil
}
