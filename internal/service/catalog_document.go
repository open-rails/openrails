package service

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strconv"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	catalogwire "github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/merchant"
)

// CatalogDocument is the merchant's live catalog as the document ApplyCatalog
// takes, written from the state an application compares against, so applying
// it changes nothing: a file. Archived products and price keys are left out,
// as a file leaves them out, and so is a field at its default. A price key is
// its current version. Without the event store, metered prices, which it
// could not apply, are left out. It holds any number of objects: the caps
// bound a document submitted, not the catalog written.
func (s *Service) CatalogDocument(ctx context.Context) (*catalogwire.Application, error) {
	return catalogReadLocked(ctx, s, func(ctx context.Context, scoped *Service) (*catalogwire.Application, error) {
		mid, err := merchant.Require(ctx)
		if err != nil {
			return nil, err
		}
		state, err := readCatalogState(ctx, scoped.catalogDatabase().Gen(ctx), mid.UUID())
		if err != nil {
			return nil, err
		}
		document, err := catalogDocument(state, s.rt.EventStore != nil)
		if err != nil {
			return nil, err
		}
		_, err = scoped.documentUnits(ctx, document, false)
		return document, err
	})
}

// catalogDocument is the live state written as a document and decoded as
// one, without a submitted document's caps.
func catalogDocument(state catalogState, usage bool) (*catalogwire.Application, error) {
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
	products, meters, limits := map[string]object{}, map[string]object{}, map[string]object{}
	tiers := object{}
	var defaults json.RawMessage
	for obj, st := range state {
		switch {
		case string(st.fields["archived"]) == "true":
		case obj.kind == billing.CatalogObjectProduct:
			products[obj.key] = declared(obj.kind, st)
		case obj.kind == billing.CatalogObjectMeter:
			meters[obj.key] = declared(obj.kind, st)
		case obj.kind == billing.CatalogObjectLimit:
			limits[obj.key] = declared(obj.kind, st)
		case obj.kind == billing.CatalogObjectGrant && emptyCatalogValue(st.fields["entitlements"]):
		case obj.kind == billing.CatalogObjectGrant && obj.key == "":
			defaults = st.fields["entitlements"]
		case obj.kind == billing.CatalogObjectGrant:
			tiers[obj.key] = st.fields["entitlements"]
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
		if metered || string(st.fields["provider"]) == "null" {
			value = documentPrice(st)
		} else {
			var err error
			collection = "provider_prices"
			if value, err = documentProviderPrice(st); err != nil {
				return nil, fmt.Errorf("catalog document: provider price %s of product %s: %w", obj.priceKey, obj.key, err)
			}
			if value == nil {
				continue
			}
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
	if len(tiers) > 0 {
		document["tier_entitlements"] = tiers
	}
	for name, collection := range map[string]map[string]object{"products": products, "meters": meters, "limits": limits} {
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

// nativeDocument is the catalog's state as a document holds it, in native
// units: decoded without a document's written amounts.
type nativeDocument struct {
	SchemaVersion       int                               `json:"schema_version"`
	DefaultEntitlements catalogwire.Field[[]string]       `json:"default_entitlements,omitzero"`
	TierEntitlements    map[string][]string               `json:"tier_entitlements,omitempty"`
	Products            map[string]nativeProduct          `json:"products,omitempty"`
	Meters              map[string]catalogwire.ApplyMeter `json:"meters,omitempty"`
	Limits              map[string]nativeLimit            `json:"limits,omitempty"`
}

type (
	nativeProductFields catalogwire.ApplyProduct
	nativePrice         catalogwire.ApplyPrice
	nativeProvider      catalogwire.ApplyProviderPrice
	nativeLimit         catalogwire.ApplyLimit
)

type nativeProduct struct {
	nativeProductFields
	Prices         map[string]nativePrice    `json:"prices,omitempty"`
	ProviderPrices map[string]nativeProvider `json:"provider_prices,omitempty"`
}

func (d nativeDocument) application() *catalogwire.Application {
	app := &catalogwire.Application{SchemaVersion: d.SchemaVersion, DefaultEntitlements: d.DefaultEntitlements, TierEntitlements: d.TierEntitlements, Meters: d.Meters}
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
			product.Prices[name] = catalogwire.ApplyPrice(price)
		}
		for name, price := range p.ProviderPrices {
			if product.ProviderPrices == nil {
				product.ProviderPrices = map[string]catalogwire.ApplyProviderPrice{}
			}
			product.ProviderPrices[name] = catalogwire.ApplyProviderPrice(price)
		}
		app.Products[key] = product
	}
	if len(d.Limits) > 0 {
		app.Limits = make(map[string]catalogwire.ApplyLimit, len(d.Limits))
	}
	for key, l := range d.Limits {
		app.Limits[key] = catalogwire.ApplyLimit(l)
	}
	return app
}

// documentPrice is a live price of ours as a document declares it: its
// terms. Access that follows its hourly billing interval is left to follow
// it.
func documentPrice(st *catalogObjectState) map[string]json.RawMessage {
	f := st.fields
	out := map[string]json.RawMessage{"kind": f["kind"]}
	if string(f["currency"]) != `""` {
		out["currency"] = f["currency"]
	}
	if string(f["kind"]) == `"metered"` {
		out["metered"] = f["metered"]
	} else {
		fixed := map[string]json.RawMessage{"unit_amount": f["unit_amount"]}
		for _, field := range []string{"billing_interval_hours", "billing_interval_months", "customer_amount", "quantity", "sell_via"} {
			if !emptyCatalogValue(f[field]) {
				fixed[field] = f[field]
			}
		}
		if access := f["access_duration_hours"]; string(access) != "null" && !bytes.Equal(access, f["billing_interval_hours"]) {
			fixed["access_duration_hours"] = access
		}
		out["fixed"] = catalogJSON(fixed)
	}
	return out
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
