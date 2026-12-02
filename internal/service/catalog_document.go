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

// CatalogDocument is the merchant's catalog as the document ApplyCatalog
// takes, written from the state an application compares against, so applying
// it changes nothing. A field at its empty value is left out, as a document
// that never named it. A price key is its current version; an archived key
// with earlier versions names that version by id. Without the event store,
// metered prices, which it could not apply, are left out.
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
		revision, err := scoped.catalogDatabase().Gen(ctx).GetCatalogRevision(ctx, mid.UUID())
		if err != nil {
			return nil, err
		}
		return catalogDocument(state, revision, s.rt.EventStore != nil)
	})
}

// catalogDocument parses the state written as a document, so the answer is
// one ApplyCatalog accepts.
func catalogDocument(state catalogState, revision int64, usage bool) (*catalogwire.Application, error) {
	type object = map[string]any
	declared := func(kind billing.CatalogObjectKind, st *catalogObjectState) object {
		out := object{"expected_revision": st.revision}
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
		if obj.kind != billing.CatalogObjectPrice || product == nil {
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
		value["expected_revision"] = catalogJSON(st.revision)
		prices[obj.priceKey] = value
	}
	document := object{"schema_version": catalogwire.ApplicationSchemaVersion, "expected_catalog_revision": revision}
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
	app, err := catalogwire.ParseApplicationJSON(raw)
	if err != nil {
		return nil, fmt.Errorf("catalog document: %w", err)
	}
	return app, nil
}

// documentPrice is a price of ours as a document declares it: its terms, and
// archived when it is. Access that follows its hourly billing interval is
// left to follow it.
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
		for _, field := range []string{"billing_interval_hours", "billing_interval_months", "trial_unit_amount", "trial_duration_hours", "customer_amount", "quantity", "sell_via"} {
			if !emptyCatalogValue(f[field]) {
				fixed[field] = f[field]
			}
		}
		if access := f["access_duration_hours"]; string(access) != "null" && !bytes.Equal(access, f["billing_interval_hours"]) {
			fixed["access_duration_hours"] = access
		}
		out["fixed"] = catalogJSON(fixed)
	}
	if string(f["archived"]) == "true" {
		out["archived"] = f["archived"]
		if st.versions > 1 {
			out["id"] = catalogJSON(st.publicID)
		}
	}
	return out
}

// documentProviderPrice is a provider price as a document declares it: its
// PSP and the provider's identifiers, the terms CCBill cannot be asked for,
// its access when declared, and archived when it is. It is nil for a price
// whose PSP only an id names (a superseded one), which no declaration can.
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
		if string(f["trial_unit_amount"]) != "null" {
			out["trial_unit_amount"], out["trial_duration_hours"] = f["trial_unit_amount"], f["trial_duration_hours"]
		}
	case models.RailNMI:
		if string(f["currency"]) != `"USD"` {
			out["currency"] = f["currency"]
		}
	}
	if string(f["archived"]) == "true" {
		out["archived"] = f["archived"]
	}
	return out, nil
}
