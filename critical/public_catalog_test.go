//go:build integration

package critical_test

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/openrails"
	openrailshttp "github.com/open-rails/openrails/adapters/http"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/catalogrev"
	"github.com/open-rails/openrails/internal/catalogrules/syntax"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/destructive"
	"github.com/open-rails/openrails/internal/stripemock"
	"github.com/stretchr/testify/require"
)

func publicSale(t *testing.T, a *authorityWorld, key string, amount int64, hours *int) (*billing.Product, *billing.Price) {
	t.Helper()
	product, err := invoke[*billing.Product](t.Context(), a.alphaRemote, "CreateProduct", billing.CreateProductParams{Key: key, DisplayName: "Public contract " + key, Ownership: catalog.OwnershipConsumable, Entitlements: []string{"library:read"}})
	require.NoError(t, err)
	price, err := invoke[*billing.Price](t.Context(), a.alphaRemote, "CreatePrice", billing.CreatePriceParams{ProductID: product.ID, Key: key, Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: amount, AccessDurationHours: hours}})
	require.NoError(t, err)
	return product, price
}

func readCheckout(t *testing.T, raw []byte) billing.CheckoutSession {
	t.Helper()
	var session billing.CheckoutSession
	require.NoError(t, json.Unmarshal(raw, &session), string(raw))
	require.False(t, session.ID.IsZero(), string(raw))
	return session
}

func paidCheckoutInvoice(t *testing.T, a *authorityWorld, raw []byte) billing.Invoice {
	t.Helper()
	return paidCheckoutInvoiceOf(t, a.alphaRemote, raw)
}

// paidCheckoutInvoiceOf is paidCheckoutInvoice read through client, its
// merchant's.
func paidCheckoutInvoiceOf(t *testing.T, client *openrails.Client, raw []byte) billing.Invoice {
	t.Helper()
	session := readCheckout(t, raw)
	require.Equal(t, billing.CheckoutSessionComplete, session.Status, string(raw))
	require.NotNil(t, session.InvoiceID)
	invoice, err := client.Invoices().Get(t.Context(), *session.InvoiceID)
	require.NoError(t, err)
	require.Equal(t, billing.InvoicePaid, invoice.Status)
	require.Equal(t, &session.ID, invoice.CheckoutSessionID)
	return *invoice
}

func publicPurchase(t *testing.T, a *authorityWorld, p *providerLedger, price billing.PriceID, quantity int, total int64, key string) billing.Invoice {
	t.Helper()
	input := billing.CreateMyCheckoutSessionParams{Lines: []billing.LineParams{{PriceID: price, Quantity: ptr(quantity)}}, ExpectedTotal: ptr(total), Reusable: ptr(true), Payment: &billing.PaymentParams{Token: p.core.NewPaymentMethod(stripemock.Card{Brand: "visa", Last4: "4242"})}}
	status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, input, map[string]string{"Idempotency-Key": key})
	require.Equal(t, http.StatusCreated, status, string(raw))
	invoice := paidCheckoutInvoice(t, a, raw)
	require.Equal(t, billing.CustomerID(uuid.MustParse(a.alice.ID)), invoice.CustomerID)
	require.Equal(t, total, invoice.Total)
	require.NotNil(t, invoice.Payment.PaymentID)
	return invoice
}

func TestPublicCatalog(t *testing.T) {
	t.Run("OR-J05-S18/the-catalog-document-applies-back-unchanged", func(t *testing.T) {
		iw := bootImportWorld(t, "ccbill")
		ctx, api := t.Context(), iw.alphaRemote
		flex := "681cb38f-afb9-4665-931f-2b896072178a"
		document, err := catalog.ParseApplicationYAML([]byte(`schema_version: 1
default_entitlements: [member:basic]
tier_entitlements: {builder: ['member:builder']}
products:
  gold:
    display_name: Gold
    tier_group: plans
    tier_rank: 2
    entitlements: [member:gold]
    prices:
      monthly: {kind: fixed, fixed: {amount: 20 USD, billing_interval: 1 month}}
      weekly: {kind: fixed, fixed: {amount: 6 USD, billing_interval: 7 days, access_duration: 8 days}}
      launch: {kind: fixed, fixed: {amount: 15 USD, billing_interval: 1 month}}
    provider_prices:
      ccbill-monthly: {psp: ccbill, flex_id: "` + flex + `", recurring_billing_option_id: "0000000020", amount: 20 USD, billing_interval: 30 days}
      ccbill-pass: {psp: ccbill, flex_id: "` + flex + `", recurring_billing_option_id: "0000000021", amount: 5 USD, billing_interval: 2 days, one_off: true}
  bronze:
    display_name: Bronze
    tier_group: plans
    tier_rank: 1
    entitlements: [member:bronze]
    prices:
      monthly: {kind: fixed, fixed: {amount: 5 USD, billing_interval: 1 month}}
  pass:
    display_name: Day pass
    entitlements: [pass]
    prices:
      day: {kind: fixed, fixed: {amount: 1.50 USD, access_duration: 1 day}}
`))
		require.NoError(t, err)
		// Unquoted, the YAML parser reads [member:builder] inside {…} as a mapping.
		_, err = catalog.ParseApplicationYAML([]byte("schema_version: 1\ntier_entitlements: {builder: [member:builder]}\n"))
		require.ErrorContains(t, err, `quote "member:builder"`)
		first, err := api.Catalog().Apply(ctx, document)
		require.NoError(t, err)
		require.Empty(t, first.Conflicts)
		require.Empty(t, first.Warnings)

		oldProviderDocument, err := invoke[*catalog.Application](ctx, api, "GetCatalogDocument")
		require.NoError(t, err)

		// Edits after the document: Bronze archived, Gold described, Weekly at a
		// new amount, Launch moved to a second version and archived, the pass
		// archived.
		products, err := invoke[*billing.ListPage[billing.Product]](ctx, api, "ListProducts", billing.ProductListParams{Keys: []string{"gold", "bronze"}})
		require.NoError(t, err)
		ids := map[string]billing.ProductID{}
		for _, p := range products.Items {
			ids[p.Key] = p.ID
		}
		_, err = invoke[*billing.Product](ctx, api, "UpdateProduct", ids["bronze"], billing.UpdateProductParams{Archived: catalog.Value(true)})
		require.NoError(t, err)
		_, err = invoke[*billing.Product](ctx, api, "UpdateProduct", ids["gold"], billing.UpdateProductParams{Description: catalog.Value("The gold plan")})
		require.NoError(t, err)
		_, err = invoke[*billing.Price](ctx, api, "CreatePrice", billing.CreatePriceParams{ProductID: ids["gold"], Key: "weekly", Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: 7_000_000, BillingIntervalHours: ptr(168), AccessDurationHours: ptr(192)}})
		require.NoError(t, err)
		launch, err := invoke[*billing.Price](ctx, api, "CreatePrice", billing.CreatePriceParams{ProductID: ids["gold"], Key: "launch", Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: 12_000_000, BillingIntervalMonths: ptr(1)}})
		require.NoError(t, err)
		_, err = invoke[*billing.Price](ctx, api, "UpdatePrice", launch.ID, billing.UpdatePriceParams{Archived: catalog.Value(true)})
		require.NoError(t, err)
		passes, err := invoke[*billing.ListPage[billing.Price]](ctx, api, "ListPrices", billing.PriceListParams{ProductKey: "gold", Key: "ccbill-pass"})
		require.NoError(t, err)
		require.Len(t, passes.Items, 1)
		_, err = invoke[*billing.Price](ctx, api, "UpdatePrice", passes.Items[0].ID, billing.UpdatePriceParams{Archived: catalog.Value(true)})
		require.NoError(t, err)
		oldProduct := oldProviderDocument.Products["gold"]
		oldPass := oldProduct.ProviderPrices["ccbill-pass"]
		staleProvider := &catalog.Application{SchemaVersion: catalog.ApplicationSchemaVersion,
			Products: map[string]catalog.ApplyProduct{
				"gold": {ProviderPrices: map[string]catalog.ApplyProviderPrice{"ccbill-pass": oldPass}},
			},
		}
		// Canonically equal stale terms are a local no-op, so omitted Archived
		// preserves the new archive state. Different terms need the new revision
		// before even attempting provider preparation.
		noOp, err := api.Catalog().Apply(ctx, staleProvider)
		require.NoError(t, err)
		require.Empty(t, noOp.Conflicts)
		require.Empty(t, noOp.Warnings)
		require.Empty(t, noOp.Changes)
		oldPass.PSP = "missing-psp"
		staleProvider.Products["gold"].ProviderPrices["ccbill-pass"] = oldPass
		rejected, err := api.Catalog().Apply(ctx, staleProvider)
		require.NoError(t, err)
		require.Len(t, rejected.Conflicts, 1)
		require.Empty(t, rejected.Warnings)
		require.Empty(t, rejected.Changes)

		prices := func() map[billing.PriceID]bool {
			t.Helper()
			page, err := invoke[*billing.ListPage[billing.Price]](ctx, api, "ListPrices", billing.PriceListParams{PageRequest: billing.PageRequest{Limit: 100}})
			require.NoError(t, err)
			require.Empty(t, page.Next)
			out := map[billing.PriceID]bool{}
			for _, p := range page.Items {
				out[p.ID] = p.Archived
			}
			return out
		}
		before := prices()

		exported, err := invoke[*catalog.Application](ctx, api, "GetCatalogDocument")
		require.NoError(t, err)
		require.Equal(t, catalog.ApplicationSchemaVersion, exported.SchemaVersion)
		gold := exported.Products["gold"]
		require.Equal(t, catalog.Value("The gold plan"), gold.Description, "an edit is in it")
		require.Equal(t, catalog.Value("plans"), gold.TierGroup)
		require.Equal(t, catalog.Value(2), gold.TierRank)
		require.Equal(t, catalog.Value([]string{"member:gold"}), gold.Entitlements)
		require.False(t, gold.Archived.Set, "a live product leaves archived out")
		require.Equal(t, catalog.Value(true), exported.Products["bronze"].Archived)
		monthly := gold.Prices["monthly"]
		require.Equal(t, catalog.Value(int64(20_000_000)), monthly.UnitAmount)
		require.Equal(t, catalog.Value(catalog.Currency("USD")), monthly.Currency)
		require.Equal(t, catalog.Value(1), monthly.BillingIntervalMonths)
		require.False(t, monthly.AccessDurationHours.Set, "access follows the calendar month")
		weekly := gold.Prices["weekly"]
		require.Empty(t, weekly.ID, "a live key is its live version")
		require.Equal(t, catalog.Value(int64(7_000_000)), weekly.UnitAmount)
		require.Equal(t, catalog.Value(168), weekly.BillingIntervalHours)
		require.Equal(t, catalog.Value(192), weekly.AccessDurationHours)
		archived := gold.Prices["launch"]
		require.Equal(t, string(launch.ID), archived.ID, "an archived key with two versions names its newest")
		require.Equal(t, catalog.Value(true), archived.Archived)
		require.Equal(t, catalog.Value(int64(12_000_000)), archived.UnitAmount)
		require.Equal(t, catalog.ApplyProviderPrice{
			ExpectedRevision: oldProviderDocument.Products["gold"].ProviderPrices["ccbill-monthly"].ExpectedRevision,
			PSP:              "ccbill", FlexID: flex, RecurringBillingOptionID: "0000000020", Currency: "USD", UnitAmount: ptr(int64(20_000_000)), BillingIntervalHours: ptr(720),
		}, gold.ProviderPrices["ccbill-monthly"], "CCBill cannot be asked: its terms are declared")
		pass := gold.ProviderPrices["ccbill-pass"]
		require.True(t, pass.OneOff)
		require.Equal(t, ptr(48), pass.BillingIntervalHours, "a one-off's interval is the access CCBill sells")
		require.Equal(t, catalog.Value(true), pass.Archived)
		day := exported.Products["pass"].Prices["day"]
		require.Equal(t, catalog.Value(24), day.AccessDurationHours)
		require.False(t, day.BillingIntervalHours.Set)
		local, err := invoke[*catalog.Application](ctx, iw.alpha, "GetCatalogDocument")
		require.NoError(t, err)
		require.Equal(t, exported, local, "in process and over HTTP it is one document")

		again, err := api.Catalog().Apply(ctx, exported)
		require.NoError(t, err)
		require.Empty(t, again.Changes, "applying the document changes nothing")
		require.Empty(t, again.Conflicts, "it agrees with every edit")
		require.Empty(t, again.Warnings)
		require.Equal(t, before, prices(), "no price is created, archived or restored")
		after, err := invoke[*catalog.Application](ctx, api, "GetCatalogDocument")
		require.NoError(t, err)
		require.Equal(t, exported, after)
	})

	t.Run("OR-J05-S17/catalog-writes-only-changed-state", func(t *testing.T) {
		a := newAuthorityWorld(t)
		table := func(name string) string { return pgx.Identifier{a.schema, name}.Sanitize() }
		revision := func() int64 {
			var v int64
			require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT catalog_revision FROM "+table("merchants")+" WHERE id=$1", a.alpha.MerchantID().UUID()).Scan(&v))
			return v
		}
		snapshot := func(name string) string {
			var value string
			require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT COALESCE(jsonb_agg(jsonb_build_object('xmin', r.xmin::text, 'row', to_jsonb(r)) ORDER BY to_jsonb(r)::text), '[]')::text FROM "+table(name)+" r").Scan(&value))
			return value
		}
		document, err := catalog.ParseApplicationJSON([]byte(`{"schema_version":1,"products":{"measured":{"display_name":"Measured","description":"Description","entitlements":["cap"],"prices":{"once":{"kind":"fixed","fixed":{"amount":"1 USD"}}}}},"meters":{"events":{"event_type":"events","aggregation":"count"}},"limits":{"cap":{"meter":"events","capacity":"100","unit":"usage_units","reset":{"kind":"lifetime"}}},"default_entitlements":["cap"]}`))
		require.NoError(t, err)
		apply := func() *billing.CatalogApplicationReceipt {
			receipt, err := a.alphaRemote.Catalog().Apply(t.Context(), document)
			require.NoError(t, err)
			return receipt
		}
		first := apply()
		a.clock.Advance(time.Second)
		decl := document.Products["measured"]
		decl.DisplayName = catalog.Value("Changed")
		current, err := invoke[*catalog.Application](t.Context(), a.alphaRemote, "GetCatalogDocument")
		require.NoError(t, err)
		decl.ExpectedRevision = current.Products["measured"].ExpectedRevision
		document.Products["measured"] = decl
		changed := apply()
		require.Equal(t, first.AppliedRevision+1, changed.AppliedRevision)
		require.Len(t, changed.Changes, 1)
		require.Equal(t, []string{"display_name"}, changed.Changes[0].Fields)
		beforeRevision := revision()
		decl.Archived = catalog.Value(false)
		document.Products["measured"] = decl
		equal := apply()
		require.NotEqual(t, changed.ApplicationID, equal.ApplicationID)
		require.Equal(t, beforeRevision, equal.BaseRevision)
		require.Equal(t, equal.BaseRevision, equal.AppliedRevision)
		require.Empty(t, equal.Changes)
		require.Zero(t, equal.ProductsChanged)
		require.Zero(t, equal.PricesChanged)
		require.Equal(t, beforeRevision, revision())

		products, err := invoke[*billing.ListPage[billing.Product]](t.Context(), a.alphaRemote, "ListProducts", billing.ProductListParams{Keys: []string{"measured"}})
		require.NoError(t, err)
		require.Len(t, products.Items, 1)
		product := products.Items[0]
		prices, err := invoke[*billing.ListPage[billing.Price]](t.Context(), a.alphaRemote, "ListPrices", billing.PriceListParams{ProductID: product.ID})
		require.NoError(t, err)
		require.Len(t, prices.Items, 1)
		for _, name := range []string{"products", "prices", "catalog_meters", "catalog_limits", "catalog_grants"} {
			before := snapshot(name)
			switch name {
			case "products":
				got, err := invoke[*billing.Product](t.Context(), a.alphaRemote, "UpdateProduct", product.ID, billing.UpdateProductParams{DisplayName: catalog.Value(product.DisplayName), ExpectedRevision: &product.Revision})
				require.NoError(t, err)
				require.Equal(t, product, *got)
				_, err = invoke[*billing.Product](t.Context(), a.alphaRemote, "UpdateProduct", product.ID, billing.UpdateProductParams{DisplayName: catalog.Value(product.DisplayName), ExpectedRevision: ptr(product.Revision - 1)})
				requireCode(t, err, billing.CodeRevisionMismatch)
			case "prices":
				price := prices.Items[0]
				got, err := invoke[*billing.Price](t.Context(), a.alphaRemote, "UpdatePrice", price.ID, billing.UpdatePriceParams{Archived: catalog.Value(price.Archived), SellVia: catalog.Null[[]catalog.SellVia](), ExpectedRevision: &price.Revision})
				require.NoError(t, err)
				require.Equal(t, price, *got)
			case "catalog_meters":
				_, err := invoke[*billing.Meter](t.Context(), a.alphaRemote, "SetMeter", "events", billing.SetMeterParams{EventType: "events", Aggregation: catalog.AggregationCount})
				require.NoError(t, err)
			case "catalog_limits":
				_, err := invoke[*billing.Limit](t.Context(), a.alphaRemote, "SetLimit", "cap", billing.SetLimitParams{Meter: "events", Capacity: 100, Unit: "usage_units", Reset: catalog.LimitReset{Kind: catalog.ResetLifetime}})
				require.NoError(t, err)
			case "catalog_grants":
				repeat, err := a.alphaRemote.Catalog().Apply(t.Context(), &catalog.Application{SchemaVersion: catalog.ApplicationSchemaVersion, DefaultEntitlements: catalog.Value([]string{"cap"})})
				require.NoError(t, err)
				require.Empty(t, repeat.Changes)
			}
			require.Equal(t, before, snapshot(name), name)
			require.Equal(t, beforeRevision, revision(), name)
		}
		_, err = invoke[*billing.Product](t.Context(), a.alphaRemote, "UpdateProduct", product.ID, billing.UpdateProductParams{DisplayName: catalog.Value("Manual")})
		require.NoError(t, err)
		require.Equal(t, beforeRevision+1, revision())
		beforeRevision = revision()
		_, err = invoke[*billing.Product](t.Context(), a.alphaRemote, "UpdateProduct", product.ID, billing.UpdateProductParams{Entitlements: catalog.Value([]string{"measured:read"})})
		require.NoError(t, err)
		require.Equal(t, beforeRevision+1, revision(), "one field touches entitlement and product rows")
		beforeRevision = revision()
		decl.Description = catalog.Value("Conflicting document")
		document.Products["measured"] = decl
		conflict := apply()
		require.Len(t, conflict.Conflicts, 1)
		require.Equal(t, beforeRevision, conflict.AppliedRevision)
		finding := snapshot("operator_findings")
		again := apply()
		require.Equal(t, conflict.Conflicts, again.Conflicts)
		require.Equal(t, beforeRevision, revision())
		require.NotEqual(t, finding, snapshot("operator_findings"), "unchanged conflicts still refresh the sighting")

		other, err := invoke[*billing.Product](t.Context(), a.betaRemote, "CreateProduct", billing.CreateProductParams{Key: "measured", DisplayName: "Other"})
		require.NoError(t, err)
		var otherRevision int64
		require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT catalog_revision FROM "+table("merchants")+" WHERE id=$1", a.beta.MerchantID().UUID()).Scan(&otherRevision))
		// One transaction's catalog writes, merchants interleaved, through
		// the catalog's revision writer.
		database, err := producerDB(a.pool, a.schema)
		require.NoError(t, err)
		require.NoError(t, database.RunInTx(t.Context(), func(ctx context.Context, tx pgx.Tx) error {
			q := database.NewWithPgxTx(tx).Gen(ctx)
			for _, edit := range []struct {
				merchant uuid.UUID
				id       billing.ProductID
				name     string
			}{{a.alpha.MerchantID().UUID(), product.ID, "First"}, {a.beta.MerchantID().UUID(), other.ID, "Other changed"}, {a.alpha.MerchantID().UUID(), product.ID, "Second"}} {
				if _, err := catalogrev.Write(ctx, q, edit.merchant, func(*gen.Queries) (int64, error) {
					tag, err := tx.Exec(ctx, "UPDATE "+table("products")+" SET display_name=$1 WHERE merchant_id=$2 AND id=$3", edit.name, edit.merchant, edit.id.UUID())
					return tag.RowsAffected(), err
				}); err != nil {
					return err
				}
			}
			return nil
		}))
		require.Equal(t, beforeRevision+1, revision(), "interleaved merchants each advance once")
		var otherAfter int64
		require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT catalog_revision FROM "+table("merchants")+" WHERE id=$1", a.beta.MerchantID().UUID()).Scan(&otherAfter))
		require.Equal(t, otherRevision+1, otherAfter)
	})

	t.Run("OR-J05-S16/quantity-only-price-versions-and-document-apply", func(t *testing.T) {
		a, _ := newPaymentWorld(t)
		product, err := invoke[*billing.Product](t.Context(), a.alphaRemote, "CreateProduct", billing.CreateProductParams{Key: "team", DisplayName: "Team"})
		require.NoError(t, err)
		input := billing.CreatePriceParams{ProductID: product.ID, Key: "seats", Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: 10_000_000, BillingIntervalHours: ptr(720), Quantity: &catalog.Quantity{Min: 1, Max: 10}}}
		status, raw := a.request(t, http.MethodPost, "/v1/catalog/prices", a.alphaKey.Secret, input)
		require.Equal(t, http.StatusCreated, status, string(raw))
		var first billing.Price
		require.NoError(t, json.Unmarshal(raw, &first))
		require.EqualValues(t, 1, first.Version)
		require.False(t, first.Archived)
		require.Equal(t, input.Quantity, first.Quantity)

		input.Quantity = &catalog.Quantity{Min: 1, Max: 50}
		status, raw = a.request(t, http.MethodPost, "/v1/catalog/prices", a.alphaKey.Secret, input)
		require.Equal(t, http.StatusCreated, status, string(raw))
		var second billing.Price
		require.NoError(t, json.Unmarshal(raw, &second))
		require.NotEqual(t, first.ID, second.ID)
		require.EqualValues(t, 2, second.Version)
		require.False(t, second.Archived)
		require.Equal(t, input.Quantity, second.Quantity)
		archived, err := invoke[*billing.Price](t.Context(), a.alphaRemote, "GetPrice", first.ID)
		require.NoError(t, err)
		require.True(t, archived.Archived)
		require.Equal(t, first.Quantity, archived.Quantity)

		// Price versions and an independent product edit can commit in one document.
		document, err := catalog.ParseApplicationJSON([]byte(`{"schema_version":1,"products":{"file-team":{"display_name":"File team","prices":{"seats":{"kind":"fixed","fixed":{"amount":"10.00 USD","billing_interval":"30 days","quantity":{"min":1,"max":10}}}}},"other":{"display_name":"Original name"}}}`))
		require.NoError(t, err)
		receipt, err := a.alphaRemote.Catalog().Apply(t.Context(), document)
		require.NoError(t, err)
		require.Empty(t, receipt.Conflicts)
		require.Empty(t, receipt.Warnings)
		prices, err := invoke[*billing.ListPage[billing.Price]](t.Context(), a.alphaRemote, "ListPrices", billing.PriceListParams{ProductKey: "file-team", Key: "seats"})
		require.NoError(t, err)
		require.Len(t, prices.Items, 1)
		original := prices.Items[0]
		require.EqualValues(t, 1, original.Version)
		require.Equal(t, &catalog.Quantity{Min: 1, Max: 10}, original.Quantity)
		document, err = invoke[*catalog.Application](t.Context(), a.alphaRemote, "GetCatalogDocument")
		require.NoError(t, err)
		team := document.Products["file-team"]
		seats := team.Prices["seats"]
		seats.Quantity = catalog.Value(catalog.Quantity{Min: 1, Max: 50})
		team.Prices["seats"] = seats
		document.Products["file-team"] = team
		other := document.Products["other"]
		other.DisplayName = catalog.Value("Renamed product")
		document.Products["other"] = other
		receipt, err = a.alphaRemote.Catalog().Apply(t.Context(), document)
		require.NoError(t, err)
		require.Empty(t, receipt.Conflicts)
		require.Empty(t, receipt.Warnings)
		require.Equal(t, 1, receipt.PricesChanged)
		require.Equal(t, 1, receipt.ProductsChanged)
		prices, err = invoke[*billing.ListPage[billing.Price]](t.Context(), a.alphaRemote, "ListPrices", billing.PriceListParams{ProductKey: "file-team", Key: "seats", Archived: ptr(false)})
		require.NoError(t, err)
		require.Len(t, prices.Items, 1)
		current := prices.Items[0]
		require.NotEqual(t, original.ID, current.ID)
		require.EqualValues(t, 2, current.Version)
		require.Equal(t, &catalog.Quantity{Min: 1, Max: 50}, current.Quantity)
		archived, err = invoke[*billing.Price](t.Context(), a.alphaRemote, "GetPrice", original.ID)
		require.NoError(t, err)
		require.True(t, archived.Archived)
		require.Equal(t, original.Quantity, archived.Quantity)
		products, err := invoke[*billing.ListPage[billing.Product]](t.Context(), a.alphaRemote, "ListProducts", billing.ProductListParams{Keys: []string{"other"}})
		require.NoError(t, err)
		require.Len(t, products.Items, 1)
		require.Equal(t, "Renamed product", products.Items[0].DisplayName)
		require.ElementsMatch(t, []billing.CatalogChange{
			{Object: billing.CatalogObjectPrice, Key: "seats", ProductKey: ptr("file-team"), Fields: []string{"quantity"}, Revision: current.Revision},
			{Object: billing.CatalogObjectProduct, Key: "other", Fields: []string{"display_name"}, Revision: products.Items[0].Revision},
		}, receipt.Changes)
	})
	t.Run("OR-J05-S15/product-creates-retry-by-content-including-concurrently", func(t *testing.T) {
		a := newAuthorityWorld(t)
		const path = "/v1/catalog/products"
		input := billing.CreateProductParams{Key: "retry-prod", DisplayName: "Retry"}
		status, raw := a.request(t, http.MethodPost, path, a.alphaKey.Secret, input)
		require.Equal(t, http.StatusCreated, status, string(raw))
		var first billing.Product
		require.NoError(t, json.Unmarshal(raw, &first))
		require.False(t, first.ID.IsZero())
		for _, headers := range []map[string]string{nil, {"Idempotency-Key": "product-retry"}, {"Idempotency-Key": "product-retry"}} {
			status, raw = a.request(t, http.MethodPost, path, a.alphaKey.Secret, input, headers)
			require.Equal(t, http.StatusCreated, status, string(raw))
			var replay billing.Product
			require.NoError(t, json.Unmarshal(raw, &replay))
			require.Equal(t, first, replay)
		}
		input.DisplayName = "Different"
		status, raw = a.request(t, http.MethodPost, path, a.alphaKey.Secret, input)
		require.Equal(t, http.StatusConflict, status, string(raw))
		require.Contains(t, string(raw), `"code":"resource_conflict"`)

		// Match the stored create definition after trimming, sorting, currency
		// normalization, credit expiry defaults and the empty tier group's NULL.
		full := billing.CreateProductParams{
			Key: " retry-full ", DisplayName: " Retry full ", Description: " Description ",
			Entitlements: []string{"z:read", "a:read"}, RequiredEntitlements: []string{"z:owned", "a:owned"},
			CreditGrant: &catalog.CreditGrantSpec{Currency: "usd", Amount: ptr(int64(1_000_000))},
			TierGroup:   ptr(""), TierRank: 2, Ownership: catalog.OwnershipConsumable, Archived: true,
		}
		status, raw = a.request(t, http.MethodPost, path, a.alphaKey.Secret, full)
		require.Equal(t, http.StatusCreated, status, string(raw))
		var stored billing.Product
		require.NoError(t, json.Unmarshal(raw, &stored))
		full.Key, full.DisplayName, full.Description = "retry-full", "Retry full", "Description"
		full.Entitlements, full.RequiredEntitlements = []string{"a:read", "z:read"}, []string{"a:owned", "z:owned"}
		full.CreditGrant = &catalog.CreditGrantSpec{Currency: "USD", Amount: ptr(int64(1_000_000)), ExpiresAfterDays: ptr(365)}
		full.TierGroup = nil
		status, raw = a.request(t, http.MethodPost, path, a.alphaKey.Secret, full)
		require.Equal(t, http.StatusCreated, status, string(raw))
		var normalized billing.Product
		require.NoError(t, json.Unmarshal(raw, &normalized))
		require.Equal(t, stored, normalized)
		for _, change := range []func(*billing.CreateProductParams){
			func(p *billing.CreateProductParams) { p.DisplayName = "Different" },
			func(p *billing.CreateProductParams) { p.Description = "Different" },
			func(p *billing.CreateProductParams) { p.Entitlements = []string{"other:read"} },
			func(p *billing.CreateProductParams) { p.RequiredEntitlements = []string{"other:owned"} },
			func(p *billing.CreateProductParams) { p.CreditGrant = nil },
			func(p *billing.CreateProductParams) { p.TierGroup = ptr("other") },
			func(p *billing.CreateProductParams) { p.TierRank++ },
			func(p *billing.CreateProductParams) { p.Ownership = catalog.OwnershipUnique },
			func(p *billing.CreateProductParams) { p.Archived = false },
		} {
			conflict := full
			change(&conflict)
			status, raw = a.request(t, http.MethodPost, path, a.alphaKey.Secret, conflict)
			require.Equal(t, http.StatusConflict, status, string(raw))
			require.Contains(t, string(raw), `"code":"resource_conflict"`)
		}

		input = billing.CreateProductParams{Key: "retry-concurrent", DisplayName: "Concurrent retry"}
		type result struct {
			status int
			raw    []byte
			err    error
		}
		start := make(chan struct{})
		results := make(chan result, 2)
		for range 2 {
			go func() {
				<-start
				s, b, err := a.do(t.Context(), http.MethodPost, path, a.alphaKey.Secret, input)
				results <- result{s, b, err}
			}()
		}
		close(start)
		observed := []result{<-results, <-results}
		var concurrent [2]billing.Product
		for i, r := range observed {
			require.NoError(t, r.err)
			require.Equal(t, http.StatusCreated, r.status, string(r.raw))
			require.NoError(t, json.Unmarshal(r.raw, &concurrent[i]))
			require.False(t, concurrent[i].ID.IsZero())
		}
		require.Equal(t, concurrent[0], concurrent[1])
	})
	t.Run("OR-J05-S14/meter-edits-preserve-document-keys-and-aggregations", func(t *testing.T) {
		a := newAuthorityWorld(t, func(w *world) {
			// The meter edits are many: the merchant's hourly quota is its daily one.
			w.limits = func(l *destructive.Limits) { l.Merchant.Hour = l.Merchant.Day }
		})
		document, err := catalog.ParseApplicationJSON([]byte(`{"schema_version":1,"meters":{"Mixed Case":{"event_type":"x","aggregation":"count"},"maximum":{"event_type":"x","value_property":"units","aggregation":"max"}}}`))
		require.NoError(t, err)
		receipt, err := a.alphaRemote.Catalog().Apply(t.Context(), document)
		require.NoError(t, err)
		require.Len(t, receipt.Changes, 2)
		require.Empty(t, receipt.Conflicts)

		path := "/v1/catalog/meters/" + url.PathEscape("Mixed Case")
		status, raw := a.request(t, http.MethodGet, path, a.alphaKey.Secret, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		var meter billing.Meter
		require.NoError(t, json.Unmarshal(raw, &meter))
		require.Equal(t, "Mixed Case", meter.Key)
		require.True(t, meter.BillingSupported)
		originalRevision := meter.Revision
		params := billing.SetMeterParams{EventType: "edited", Aggregation: catalog.AggregationCount, ExpectedRevision: &originalRevision}
		status, raw = a.request(t, http.MethodPut, path, a.alphaKey.Secret, params)
		require.Equal(t, http.StatusOK, status, string(raw))
		require.NoError(t, json.Unmarshal(raw, &meter))
		require.Equal(t, "Mixed Case", meter.Key)
		require.Equal(t, "edited", meter.EventType)
		require.Greater(t, meter.Revision, originalRevision)
		read, err := invoke[*billing.Meter](t.Context(), a.alphaRemote, "GetMeter", "Mixed Case")
		require.NoError(t, err)
		require.Equal(t, meter, *read)
		_, err = invoke[*billing.Meter](t.Context(), a.alphaRemote, "GetMeter", "mixed-case")
		require.ErrorIs(t, err, billing.ErrNotFound, "editing must not create a normalized alias")

		// Metered prices version independently of the exact meter key.
		product, err := invoke[*billing.Product](t.Context(), a.alphaRemote, "CreateProduct", billing.CreateProductParams{Key: "metered", DisplayName: "Metered"})
		require.NoError(t, err)
		price := billing.CreatePriceParams{ProductID: product.ID, Key: "requests", Kind: catalog.PriceMetered, Currency: "USD",
			Metered: &catalog.MeteredPrice{Meter: "Mixed Case", MeteredTerms: catalog.MeteredTerms{
				Pricing: catalog.RatePrice{Model: catalog.ModelPerUnit, PerUnit: &catalog.PerUnitPrice{UnitAmount: 1, DivideBy: 1}},
			}},
		}
		first, err := invoke[*billing.Price](t.Context(), a.alphaRemote, "CreatePrice", price)
		require.NoError(t, err)
		created, err := invoke[*billing.Meter](t.Context(), a.alphaRemote, "GetMeter", "Mixed Case")
		require.NoError(t, err)
		require.Equal(t, first.ID, *created.PriceID)
		price.Metered.Pricing.PerUnit.UnitAmount = 2
		second, err := invoke[*billing.Price](t.Context(), a.alphaRemote, "CreatePrice", price)
		require.NoError(t, err)
		require.NotEqual(t, first.ID, second.ID)
		old, err := invoke[*billing.Price](t.Context(), a.alphaRemote, "GetPrice", first.ID)
		require.NoError(t, err)
		require.True(t, old.Archived)
		require.EqualValues(t, 1, old.Metered.Pricing.PerUnit.UnitAmount)
		declared, err := catalog.ParseApplicationJSON([]byte(`
			{"schema_version":1,"meters":{"Mixed Case":{"event_type":"edited","aggregation":"count"}},
			 "products":{"metered":{"prices":{"requests":{"kind":"metered","currency":"USD","metered":{"meter":"Mixed Case",
				 "pricing":{"model":"per_unit","per_unit":{"unit_amount":"3","divide_by":1}}}}}}}}
		`))
		require.NoError(t, err)
		productDeclaration := declared.Products["metered"]
		priceDeclaration := productDeclaration.Prices["requests"]
		priceDeclaration.ExpectedRevision = &second.Revision
		productDeclaration.Prices["requests"] = priceDeclaration
		declared.Products["metered"] = productDeclaration
		updated, err := a.alphaRemote.Catalog().Apply(t.Context(), declared)
		require.NoError(t, err)
		require.Empty(t, updated.Conflicts)
		require.NoError(t, err)
		read, err = invoke[*billing.Meter](t.Context(), a.alphaRemote, "GetMeter", "Mixed Case")
		require.NoError(t, err)
		require.Equal(t, created.CreatedAt, read.CreatedAt)
		require.Equal(t, created.Revision, read.Revision)
		currentPrice, err := invoke[*billing.Price](t.Context(), a.alphaRemote, "GetPrice", *read.PriceID)
		require.NoError(t, err)
		require.EqualValues(t, 3, currentPrice.Metered.Pricing.PerUnit.UnitAmount)
		_, err = invoke[*billing.Price](t.Context(), a.alphaRemote, "UpdatePrice", currentPrice.ID, billing.UpdatePriceParams{Archived: catalog.Value(true)})
		require.NoError(t, err)
		read, err = invoke[*billing.Meter](t.Context(), a.alphaRemote, "GetMeter", "Mixed Case")
		require.NoError(t, err)
		require.Nil(t, read.PriceID)

		references, err := catalog.ParseApplicationJSON([]byte(`{
			"schema_version":1,
			"meters":{"jobs":{"event_type":"jobs","aggregation":"count"},"Jobs":{"event_type":"Jobs","aggregation":"count"}},
			"limits":{
				"mixed":{"meter":"Mixed Case","capacity":"100","unit":"usage_units","reset":{"kind":"lifetime"}},
				"jobs":{"meter":"Jobs","capacity":"100","unit":"usage_units","reset":{"kind":"lifetime"}}
			},
			"products":{"document-metered":{"display_name":"Document metered","entitlements":["jobs","mixed"],"prices":{"checkout":{"kind":"fixed","currency":"USD","fixed":{"unit_amount":"1000000"}},"requests":{"kind":"metered","currency":"USD","metered":{"meter":"Mixed Case","pricing":{"model":"per_unit","per_unit":{"unit_amount":"1","divide_by":1}}}}}}}
		}`))
		require.NoError(t, err)
		receipt, err = a.alphaRemote.Catalog().Apply(t.Context(), references)
		require.NoError(t, err)
		require.Empty(t, receipt.Conflicts)
		for key, meterKey := range map[string]string{"mixed": "Mixed Case", "jobs": "Jobs"} {
			limit, err := invoke[*billing.Limit](t.Context(), a.alphaRemote, "GetLimit", key)
			require.NoError(t, err)
			require.Equal(t, meterKey, limit.Meter)
		}
		read, err = invoke[*billing.Meter](t.Context(), a.alphaRemote, "GetMeter", "Mixed Case")
		require.NoError(t, err)
		require.NotNil(t, read.PriceID)
		products, err := invoke[*billing.ListPage[billing.Product]](t.Context(), a.alphaRemote, "ListProducts", billing.ProductListParams{Keys: []string{"document-metered"}})
		require.NoError(t, err)
		require.Len(t, products.Items, 1)
		meteredPrice, err := invoke[*billing.Price](t.Context(), a.alphaRemote, "GetPrice", *read.PriceID)
		require.NoError(t, err)
		require.Equal(t, products.Items[0].ID, meteredPrice.ProductID)
		require.Len(t, products.Items[0].Prices, 2, "a product exposes both variants through one Price catalog")
		buyable := billing.BuyerPrices(products.Items[0].Prices)
		require.Len(t, buyable, 1)
		require.Equal(t, catalog.PriceFixed, buyable[0].Kind)
		_, err = a.alphaRemote.Invoices().Create(t.Context(), "metered-is-not-a-checkout-price", billing.CreateInvoiceParams{
			CustomerID: billing.CustomerID(uuid.MustParse(a.alice.ID)), Lines: []billing.LineParams{{PriceID: meteredPrice.ID}},
		})
		require.Error(t, err)
		duplicate := price
		duplicate.Key = "another-active-price"
		_, err = invoke[*billing.Price](t.Context(), a.alphaRemote, "CreatePrice", duplicate)
		require.ErrorIs(t, err, billing.ErrConflict, "there is one active price per meter")
		equal, err := a.alphaRemote.Catalog().Apply(t.Context(), references)
		require.NoError(t, err)
		require.Empty(t, equal.Changes, "an unchanged document changes nothing")
		require.Empty(t, equal.Conflicts)

		for _, key := range []string{"jobs", "Jobs"} {
			read, err := invoke[*billing.Meter](t.Context(), a.alphaRemote, "GetMeter", key)
			require.NoError(t, err)
			require.Equal(t, key, read.Key)
		}

		// Archive the price so only the limit prevents the aggregation change.
		_, err = invoke[*billing.Price](t.Context(), a.alphaRemote, "UpdatePrice", meteredPrice.ID, billing.UpdatePriceParams{Archived: catalog.Value(true)})
		require.NoError(t, err)
		read, err = invoke[*billing.Meter](t.Context(), a.alphaRemote, "GetMeter", "Mixed Case")
		require.NoError(t, err)
		require.Nil(t, read.PriceID)
		before := *read
		status, raw = a.request(t, http.MethodPut, path, a.alphaKey.Secret, billing.SetMeterParams{EventType: "refused", ValueProperty: "units", Aggregation: catalog.AggregationMax})
		require.Equal(t, http.StatusConflict, status, string(raw))
		require.Contains(t, string(raw), `"code":"meter_in_use"`)
		read, err = invoke[*billing.Meter](t.Context(), a.alphaRemote, "GetMeter", "Mixed Case")
		require.NoError(t, err)
		require.Equal(t, before, *read)

		changed, err := catalog.ParseApplicationJSON([]byte(`{"schema_version":1,"meters":{"Mixed Case":{"value_property":"units","aggregation":"max"}}}`))
		require.NoError(t, err)
		meterChange := changed.Meters["Mixed Case"]
		meterChange.ExpectedRevision = &before.Revision
		changed.Meters["Mixed Case"] = meterChange
		_, err = a.alphaRemote.Catalog().Apply(t.Context(), changed)
		failure := requireCode(t, err, billing.CodeMeterInUse)
		require.Equal(t, http.StatusConflict, failure.Status)
		read, err = invoke[*billing.Meter](t.Context(), a.alphaRemote, "GetMeter", "Mixed Case")
		require.NoError(t, err)
		require.Equal(t, before, *read)

		for _, key := range []string{strings.Repeat("m", 300), strings.Repeat("é", 128), " padded "} {
			_, err := catalog.ParseApplicationJSON([]byte(fmt.Sprintf(`{"schema_version":1,"meters":{%q:{"event_type":"x","aggregation":"count"}}}`, key)))
			require.Error(t, err)
			for _, method := range []string{http.MethodGet, http.MethodPut} {
				status, raw := a.request(t, method, "/v1/catalog/meters/"+url.PathEscape(key), a.alphaKey.Secret, billing.SetMeterParams{EventType: "x", Aggregation: catalog.AggregationCount})
				require.Equal(t, http.StatusBadRequest, status, string(raw))
				var failure struct {
					Error billing.ErrorDetails `json:"error"`
				}
				require.NoError(t, json.Unmarshal(raw, &failure))
				require.Equal(t, billing.CodeInvalidParam, failure.Error.Code)
				require.Equal(t, ptr("key"), failure.Error.Param)
			}
		}
		read, err = invoke[*billing.Meter](t.Context(), a.alphaRemote, "SetMeter", "has space", billing.SetMeterParams{EventType: "x", Aggregation: catalog.AggregationCount})
		require.NoError(t, err)
		require.Equal(t, "has space", read.Key)
		read, err = invoke[*billing.Meter](t.Context(), a.alphaRemote, "SetMeter", "has space", billing.SetMeterParams{EventType: "x", ValueProperty: "units", Aggregation: catalog.AggregationMax})
		require.NoError(t, err)
		require.Equal(t, catalog.AggregationMax, read.Aggregation)
		require.False(t, read.BillingSupported)

		read, err = invoke[*billing.Meter](t.Context(), a.alphaRemote, "GetMeter", "maximum")
		require.NoError(t, err)
		require.False(t, read.BillingSupported)
		read, err = invoke[*billing.Meter](t.Context(), a.alphaRemote, "SetMeter", "maximum", billing.SetMeterParams{EventType: "edited", ValueProperty: "units", Aggregation: catalog.AggregationMax})
		require.NoError(t, err)
		require.Equal(t, catalog.AggregationMax, read.Aggregation)
		require.False(t, read.BillingSupported)
		read, err = invoke[*billing.Meter](t.Context(), a.alphaRemote, "GetMeter", "maximum")
		require.NoError(t, err)
		require.Equal(t, "edited", read.EventType)
		require.False(t, read.BillingSupported)
		meters, err := invoke[*billing.ListPage[billing.Meter]](t.Context(), a.alphaRemote, "ListMeters", billing.PageRequest{})
		require.NoError(t, err)
		require.Len(t, meters.Items, 5, "invalid keys and aliases must leave no extra meters")
	})
	t.Run("OR-J05-S01/exact-price-quantity-and-provider-settlement", func(t *testing.T) {
		a, provider := newPaymentWorld(t)
		product, price := publicSale(t, a, "exact-usd", 9_990_000, nil)
		read, err := invoke[*billing.Price](t.Context(), a.alphaRemote, "GetPrice", price.ID)
		require.NoError(t, err)
		require.Equal(t, product.ID, read.ProductID)
		require.EqualValues(t, 9_990_000, read.UnitAmount)
		require.Equal(t, catalog.Currency("USD"), read.Currency)
		preview, err := invoke[*billing.Preview](t.Context(), a.alphaRemote, "PreviewInvoice", billing.PreviewParams{CustomerID: billing.CustomerID(uuid.MustParse(a.alice.ID)), Lines: []billing.LineParams{{PriceID: price.ID, Quantity: ptr(3)}}})
		require.NoError(t, err)
		require.EqualValues(t, 29_970_000, preview.Total)
		require.Len(t, preview.Lines, 1)
		require.Nil(t, preview.Lines[0].Refusal)
		require.EqualValues(t, 29_970_000, preview.Lines[0].Amount)
		invoice := publicPurchase(t, a, provider, price.ID, 3, 29_970_000, "exact-three")
		require.Equal(t, price.ID, *invoice.Lines[0].PriceID)
		effects := provider.effects(t)
		require.Len(t, effects, 1)
		require.Equal(t, "usd", effects[0].Currency)
		require.EqualValues(t, 2997, effects[0].Amount, "USD native units are micros; the external charge settles exact cents")
	})
	t.Run("OR-J05-S02/invalid-money-quantity-and-trial-cannot-create-a-price", func(t *testing.T) {
		t.Run("public-value-boundaries", func(t *testing.T) {
			for _, sample := range []struct {
				input    string
				units    int64
				currency string
			}{{"9.99 USD", 9_990_000, "USD"}, {"0.000001 USD", 1, "USD"}, {"9223372036854.775807 USD", math.MaxInt64, "USD"}, {"0.000000001 SOL", 1, "SOL"}} {
				doc, err := catalog.ParseApplicationJSON([]byte(fmt.Sprintf(`{"schema_version":1,"products":{"exact":{"display_name":"Exact","prices":{"exact":{"kind":"fixed","fixed":{"amount":%q}}}}}}`, sample.input)))
				require.NoError(t, err)
				price := doc.Products["exact"].Prices["exact"]
				require.Equal(t, sample.units, price.UnitAmount.Value)
				require.Equal(t, catalog.Currency(sample.currency), price.Currency.Value)
			}
			for _, sample := range []struct {
				input string
				hours int
			}{{"1 hour", 1}, {"30 days", 720}, {"2 weeks", 336}, {"2562047 hours", 2562047}} {
				hours, err := syntax.ParseDurationHours(sample.input)
				require.NoError(t, err)
				require.Equal(t, sample.hours, hours)
			}
			for _, invalid := range []string{"0 hours", "-1 day", "1.5 days", "1 month", "2562048 hours", "9223372036854775807 weeks"} {
				_, err := syntax.ParseDurationHours(invalid)
				require.Error(t, err, invalid)
			}
			id, err := billing.NewPriceID("media/a:b", "monthly plus", 7)
			require.NoError(t, err)
			require.Equal(t, "media%2Fa%3Ab:monthly%20plus:v7", id.String())
			parsed, err := billing.ParsePriceID("media%2Fa%3Ab:monthly%20plus:v7")
			require.NoError(t, err)
			require.Equal(t, id, parsed)
			for _, invalid := range []string{"media%2fa%3Ab:monthly%20plus:v7", "media/a:monthly:v1", "media:monthly:v0", "media:monthly:v01", "media:monthly:v9223372036854775808", "media%00:monthly:v1"} {
				_, err := billing.ParsePriceID(invalid)
				require.Error(t, err, invalid)
			}
			_, err = billing.ParseProductID("pay_00000000-0000-4000-8000-000000000001")
			require.Error(t, err, "resource kind cannot be exchanged through its wire ID")
			_, err = billing.ParseMerchantID("")
			require.Error(t, err, "a merchant identity is required")
			for _, sample := range []struct {
				wire   string
				amount int64
			}{{"9007199254740993", 9_007_199_254_740_993}, {"9223372036854775807", math.MaxInt64}, {"-9223372036854775808", math.MinInt64}} {
				var payment billing.Payment
				require.NoError(t, json.Unmarshal([]byte(`{"amount":"`+sample.wire+`","currency":"USD"}`), &payment))
				require.Equal(t, sample.amount, payment.Amount)
				raw, err := json.Marshal(payment)
				require.NoError(t, err)
				var encoded map[string]json.RawMessage
				require.NoError(t, json.Unmarshal(raw, &encoded))
				require.Equal(t, `"`+sample.wire+`"`, string(encoded["amount"]))
			}
			for _, invalid := range []string{`{"amount":"9223372036854775808"}`, `{"amount":"-9223372036854775809"}`, `{"amount":9.99}`, `{"amount":"1e6"}`} {
				var payment billing.Payment
				require.Error(t, json.Unmarshal([]byte(invalid), &payment), invalid)
			}
		})
		for _, amount := range []string{"9.9900001 USD", "9223372036854.775808 USD", "9.99 UNKNOWN", "-1 USD"} {
			t.Run(amount, func(t *testing.T) {
				_, err := catalog.ParseApplicationJSON([]byte(fmt.Sprintf(`{"schema_version":1,"products":{"bad":{"display_name":"Bad","prices":{"bad":{"kind":"fixed","fixed":{"amount":%q}}}}}}`, amount)))
				require.Error(t, err, "a public catalog document must refuse rounding, overflow, unknown currencies and negative prices")
			})
		}
		a, provider := newPaymentWorld(t)
		product, price := publicSale(t, a, "input-boundaries", 9_990_000, nil)
		for _, invalid := range []billing.CreatePriceParams{
			{ProductID: product.ID, Key: "wrong-currency", Currency: "UNKNOWN", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: 1}},
			{ProductID: product.ID, Key: "negative", Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: -1}},
			{ProductID: product.ID, Key: "unsupported-trial", Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: 1_000_000, TrialUnitAmount: ptr(int64(0)), TrialDurationHours: ptr(24)}},
		} {
			_, err := invoke[*billing.Price](t.Context(), a.alphaRemote, "CreatePrice", invalid)
			require.ErrorIs(t, err, billing.ErrInvalid)
		}
		for _, quantity := range []int{-1, 0} {
			_, err := a.alphaRemote.Invoices().Create(t.Context(), fmt.Sprint("invalid-quantity-", quantity), billing.CreateInvoiceParams{CustomerID: billing.CustomerID(uuid.MustParse(a.alice.ID)), Lines: []billing.LineParams{{PriceID: price.ID, Quantity: ptr(quantity)}}})
			require.Error(t, err)
		}
		prices, err := invoke[*billing.ListPage[billing.Price]](t.Context(), a.alphaRemote, "ListPrices", billing.PriceListParams{ProductID: product.ID})
		require.NoError(t, err)
		require.Len(t, prices.Items, 1)
		require.Equal(t, price.ID, prices.Items[0].ID)
		invoices, err := invoke[*billing.ListPage[billing.Invoice]](t.Context(), a.alphaRemote, "ListInvoices", billing.InvoiceListParams{CustomerID: billing.CustomerID(uuid.MustParse(a.alice.ID))})
		require.NoError(t, err)
		require.Empty(t, invoices.Items)
		require.Empty(t, provider.effects(t))
	})
	t.Run("OR-J05-S03/documents-keep-newer-revisions-and-apply-unrelated-changes", func(t *testing.T) {
		a, _ := newPaymentWorld(t)
		ctx := t.Context()
		document, err := catalog.ParseApplicationJSON([]byte(`{
			"schema_version": 1,
			"products": {"declared": {"display_name": "Original", "entitlements": ["cap"], "prices": {"standard": {"kind":"fixed","fixed":{"amount":"9.99 USD"}}}}, "peer": {"display_name": "Peer"}},
			"meters": {"calls": {"aggregation":"count","event_type":"calls"}},
			"limits": {"cap": {"meter":"calls","capacity":"100","unit":"usage_units","reset":{"kind":"lifetime"}}}
		}`))
		require.NoError(t, err)
		first, err := a.alphaRemote.Catalog().Apply(ctx, document)
		require.NoError(t, err)
		require.Len(t, first.Changes, 5)

		newer, err := invoke[*catalog.Application](ctx, a.alphaRemote, "GetCatalogDocument")
		require.NoError(t, err)
		stale, err := invoke[*catalog.Application](ctx, a.alphaRemote, "GetCatalogDocument")
		require.NoError(t, err)
		require.Equal(t, newer, stale)
		require.Equal(t, first.AppliedRevision, *stale.ExpectedCatalogRevision)
		replace := func(app *catalog.Application, title, event string, amount int64, window int) {
			t.Helper()
			product := app.Products["declared"]
			product.DisplayName = catalog.Value(title)
			price := product.Prices["standard"]
			price.UnitAmount = catalog.Value(amount)
			product.Prices["standard"] = price
			app.Products["declared"] = product
			meter := app.Meters["calls"]
			meter.EventType = catalog.Value(event)
			app.Meters["calls"] = meter
			limit := app.Limits["cap"]
			limit.Reset = catalog.Value(catalog.LimitReset{Kind: catalog.ResetFixed, WindowSeconds: window, Anchor: catalog.AnchorFirstUse})
			app.Limits["cap"] = limit
		}
		replace(newer, "Current", "current-calls", 11_000_000, 86400)
		latest, err := a.alphaRemote.Catalog().Apply(ctx, newer)
		require.NoError(t, err)
		require.Empty(t, latest.Conflicts)
		require.Len(t, latest.Changes, 4)
		live, err := invoke[*catalog.Application](ctx, a.alphaRemote, "GetCatalogDocument")
		require.NoError(t, err)
		price, err := invoke[*billing.ListPage[billing.Price]](ctx, a.alphaRemote, "ListPrices", billing.PriceListParams{ProductKey: "declared", Key: "standard", Archived: ptr(false)})
		require.NoError(t, err)
		require.Len(t, price.Items, 1)
		require.Equal(t, price.Items[0].Revision, *live.Products["declared"].Prices["standard"].ExpectedRevision)

		replace(stale, "Stale", "old-calls", 17_000_000, 1800)
		stale.Products["unrelated"] = catalog.ApplyProduct{DisplayName: catalog.Value("Unrelated")}
		peer := stale.Products["peer"]
		peer.DisplayName = catalog.Value("Also applied")
		stale.Products["peer"] = peer
		conflict, err := a.alphaRemote.Catalog().Apply(ctx, stale)
		require.NoError(t, err)
		require.Len(t, conflict.Conflicts, 4)
		require.Equal(t, 2, conflict.ProductsChanged)
		for _, rejected := range conflict.Conflicts {
			require.NotNil(t, rejected.ExpectedRevision)
			require.NotNil(t, rejected.CurrentRevision)
			require.Greater(t, *rejected.CurrentRevision, *rejected.ExpectedRevision)
		}
		kept, err := invoke[*catalog.Application](ctx, a.alphaRemote, "GetCatalogDocument")
		require.NoError(t, err)
		require.Equal(t, live.Products["declared"], kept.Products["declared"])
		require.Equal(t, live.Meters, kept.Meters)
		require.Equal(t, live.Limits, kept.Limits)

		exactRetry, err := a.alphaRemote.Catalog().Apply(ctx, stale)
		require.NoError(t, err)
		require.Equal(t, conflict.Conflicts, exactRetry.Conflicts)
		require.Empty(t, exactRetry.Changes)
		require.Equal(t, conflict.AppliedRevision, exactRetry.AppliedRevision)

		// An old revision also becomes harmless once the live values agree.
		alreadyDone := stale.Products["declared"]
		alreadyDone.DisplayName = live.Products["declared"].DisplayName
		stale.Products["declared"] = alreadyDone
		partialRetry, err := a.alphaRemote.Catalog().Apply(ctx, stale)
		require.NoError(t, err)
		require.Empty(t, partialRetry.Changes)
		require.Len(t, partialRetry.Conflicts, 3)
		require.Equal(t, partialRetry.BaseRevision, partialRetry.AppliedRevision)

		// The first document again reconciles with today's catalog: each object
		// it names has moved on, so each is a conflict and nothing changes.
		again, err := a.alphaRemote.Catalog().Apply(ctx, document)
		require.NoError(t, err)
		require.Equal(t, first.ApplicationID, again.ApplicationID)
		require.Empty(t, again.Changes)
		require.Len(t, again.Conflicts, 5)
		require.Equal(t, again.BaseRevision, again.AppliedRevision)

		// Clients can address a price key without editing its product. If the
		// product disappeared, the stale price still leaves its peers eligible.
		missing := &catalog.Application{SchemaVersion: catalog.ApplicationSchemaVersion, Products: map[string]catalog.ApplyProduct{
			"retired-product": {Prices: map[string]catalog.ApplyPrice{
				"retired-price": {Kind: catalog.PriceFixed, ExpectedRevision: &price.Items[0].Revision, Archived: catalog.Value(true)},
			}},
			"peer-of-missing": {DisplayName: catalog.Value("Still created")},
		}}
		absent, err := a.alphaRemote.Catalog().Apply(ctx, missing)
		require.NoError(t, err)
		require.Len(t, absent.Conflicts, 1)
		require.Equal(t, billing.CatalogObjectPrice, absent.Conflicts[0].Object)
		require.Nil(t, absent.Conflicts[0].CurrentRevision)
		require.Equal(t, 1, absent.ProductsChanged)
	})
	t.Run("OR-J05-S04/archive-keeps-purchased-access-and-money-history", func(t *testing.T) {
		a, p := newPaymentWorld(t)
		product, price := publicSale(t, a, "archive", 9_990_000, nil)
		invoice := publicPurchase(t, a, p, price.ID, 1, 9_990_000, "before-archive")
		archived, err := invoke[*billing.Product](t.Context(), a.alphaRemote, "UpdateProduct", product.ID, billing.UpdateProductParams{Archived: catalog.Value(true)})
		require.NoError(t, err)
		require.True(t, archived.Archived)
		kept, err := a.alphaRemote.Invoices().Get(t.Context(), invoice.ID)
		require.NoError(t, err)
		require.Equal(t, billing.InvoicePaid, kept.Status)
		require.EqualValues(t, 9_990_000, kept.Total)
		require.Equal(t, product.ID, *kept.Lines[0].ProductID)
		payment, err := a.alphaRemote.Payments().Get(t.Context(), *invoice.Payment.PaymentID)
		require.NoError(t, err)
		require.EqualValues(t, 9_990_000, payment.Amount)
		access, err := a.alphaRemote.Access().Check(t.Context(), billing.CheckEntitlementsParams{CustomerID: invoice.CustomerID, Entitlements: []string{"library:read"}})
		require.NoError(t, err)
		require.True(t, access.Entitlements["library:read"])
		_, err = a.alphaRemote.Invoices().Create(t.Context(), "after-archive", billing.CreateInvoiceParams{CustomerID: invoice.CustomerID, Lines: []billing.LineParams{{PriceID: price.ID}}})
		require.Error(t, err)
		require.Len(t, p.effects(t), 1)
	})
	t.Run("OR-J05-S05/accepted-invoice-terms-survive-price-and-PSP-edits", func(t *testing.T) {
		a, p := newPaymentWorld(t)
		product, price := publicSale(t, a, "immutable", 9_990_000, ptr(24))
		invoice, err := a.alphaRemote.Invoices().Create(t.Context(), "accepted-terms", billing.CreateInvoiceParams{CustomerID: billing.CustomerID(uuid.MustParse(a.alice.ID)), Lines: []billing.LineParams{{PriceID: price.ID, Quantity: ptr(3)}}})
		require.NoError(t, err)
		next, err := invoke[*billing.Price](t.Context(), a.alphaRemote, "CreatePrice", billing.CreatePriceParams{ProductID: product.ID, Key: price.Key, Currency: "USD", ExpectedRevision: &price.Revision, Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: 14_990_000, AccessDurationHours: ptr(48)}})
		require.NoError(t, err)
		require.NotEqual(t, price.ID, next.ID)
		psps, err := invoke[*billing.ListPage[billing.PSP]](t.Context(), a.alphaRemote, "ListPSPs", billing.PSPListParams{})
		require.NoError(t, err)
		require.Len(t, psps.Items, 1)
		// This host owns a declared-file profile. PSP mutation through the
		// merchant API requires Vault; the supported edit here is a real
		// restart with the revised declaration, preserving the same database.
		cfg := a.cfg
		cfg.Merchants = slices.Clone(a.cfg.Merchants)
		declaration := cfgMerchant(cfg, "alpha")
		declaration.PSPs = billing.PSPs{"stripe": openrails.StripePSP{AccountID: "acct_e2e", Environment: billing.EnvironmentTest, SecretKey: "sk_test_critical", WebhookSigningSecret: "whsec_critical_fixture", PublishableKey: "pk_test_rotated"}.PSPConfig()}
		setCfgMerchant(&cfg, "alpha", declaration)
		a.server.Close()
		require.NoError(t, a.engine.Close(t.Context()))
		reopened, err := openrails.New(t.Context(), cfg, a.deps)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, reopened.Close(context.Background())) })
		mux := http.NewServeMux()
		require.NoError(t, openrailshttp.Mount(mux, reopened, openrails.Routes{Auth: a.auth.Authenticator(), RouteGroups: openrails.RouteGroups{Admin: true, Catalog: true, MerchantConfig: true, Programmatic: true}}))
		a.server = httptest.NewServer(mux)
		t.Cleanup(a.server.Close)
		a.alphaRemote = a.remote(t, a.alpha.MerchantID(), a.alphaKey.Secret)
		updatedPSP, err := invoke[*billing.PSP](t.Context(), a.alphaRemote, "GetPSP", psps.Items[0].ID)
		require.NoError(t, err)
		require.Equal(t, "pk_test_rotated", updatedPSP.PublishableKey)
		kept, err := a.alphaRemote.Invoices().Get(t.Context(), invoice.ID)
		require.NoError(t, err)
		require.EqualValues(t, 29_970_000, kept.Total)
		require.Equal(t, price.ID, *kept.Lines[0].PriceID)
		require.EqualValues(t, 9_990_000, kept.Lines[0].UnitAmount)
		require.Equal(t, 24, *kept.Lines[0].AccessDurationHours)
		status, raw := a.request(t, "POST", "/v1/me/invoices/"+invoice.ID.String()+"/pay", a.aliceToken, billing.PayParams{ExpectedTotal: 29_970_000, Payment: billing.PaymentParams{Token: p.core.NewPaymentMethod(stripemock.Card{Brand: "visa", Last4: "4242"})}}, map[string]string{"Idempotency-Key": "immutable-invoice-pay"})
		require.Equal(t, http.StatusOK, status, string(raw))
		var paid billing.Invoice
		require.NoError(t, json.Unmarshal(raw, &paid))
		require.Equal(t, invoice.ID, paid.ID)
		require.Equal(t, billing.InvoicePaid, paid.Status)
		require.EqualValues(t, 29_970_000, paid.Total)
		effects := p.effects(t)
		require.Len(t, effects, 1)
		require.EqualValues(t, 2997, effects[0].Amount)
	})
	t.Run("OR-J05-S13/a-provider-refusal-leaves-existing-and-omitted-prices-alone", func(t *testing.T) {
		a, _ := newPaymentWorld(t)
		document, err := catalog.ParseApplicationJSON([]byte(`{"schema_version":1,"products":{"pro":{"display_name":"Pro","prices":{"monthly":{"kind":"fixed","fixed":{"amount":"10.00 USD","billing_interval":"30 days"}},"omitted":{"kind":"fixed","fixed":{"amount":"2.00 USD"}}}}}}`))
		require.NoError(t, err)
		first, err := a.alphaRemote.Catalog().Apply(t.Context(), document)
		require.NoError(t, err)
		require.Empty(t, first.Warnings)
		prices, err := invoke[*billing.ListPage[billing.Price]](t.Context(), a.alphaRemote, "ListPrices", billing.PriceListParams{ProductKey: "pro", Key: "monthly"})
		require.NoError(t, err)
		require.Len(t, prices.Items, 1)
		price := prices.Items[0]
		require.EqualValues(t, 1, price.Version)
		require.False(t, price.Archived)
		omitted, err := invoke[*billing.ListPage[billing.Price]](t.Context(), a.alphaRemote, "ListPrices", billing.PriceListParams{ProductKey: "pro", Key: "omitted"})
		require.NoError(t, err)
		require.Len(t, omitted.Items, 1)
		refused, err := catalog.ParseApplicationJSON([]byte(`{"schema_version":1,"products":{"pro":{"prices":{"monthly":{"kind":"fixed","fixed":{"sell_via":["solana"]}}}}}}`))
		require.NoError(t, err)
		decl := refused.Products["pro"]
		priceDecl := decl.Prices["monthly"]
		priceDecl.ExpectedRevision = &price.Revision
		decl.Prices["monthly"] = priceDecl
		refused.Products["pro"] = decl
		receipt, err := a.alphaRemote.Catalog().Apply(t.Context(), refused)
		require.NoError(t, err)
		require.Empty(t, receipt.Changes)
		require.Empty(t, receipt.Conflicts)
		require.Len(t, receipt.Warnings, 1)
		require.True(t, receipt.Warnings[0].Refused)
		require.Equal(t, "pro", receipt.Warnings[0].ProductKey)
		require.Equal(t, "monthly", receipt.Warnings[0].Key)
		require.Contains(t, receipt.Warnings[0].Message, "Solana")
		kept, err := invoke[*billing.Price](t.Context(), a.alphaRemote, "GetPrice", price.ID)
		require.NoError(t, err)
		require.Equal(t, price, *kept)
		other, err := invoke[*billing.Price](t.Context(), a.alphaRemote, "GetPrice", omitted.Items[0].ID)
		require.NoError(t, err)
		require.Equal(t, omitted.Items[0], *other)
	})

	t.Run("OR-J05-S22/a-reapplied-document-reconciles-with-the-catalog", func(t *testing.T) {
		a := newAuthorityWorld(t)
		ctx := t.Context()
		document, err := catalog.ParseApplicationYAML([]byte(`schema_version: 1
products:
  starter:
    display_name: Starter
    entitlements: [starter]
    prices:
      once: {kind: fixed, fixed: {amount: 5 USD}}
  extra:
    display_name: Extra
`))
		require.NoError(t, err)
		first, err := a.alphaRemote.Catalog().Apply(ctx, document)
		require.NoError(t, err)
		require.Len(t, first.Changes, 3)

		// Unchanged, the catalog takes nothing from the document again.
		again, err := a.alphaRemote.Catalog().Apply(ctx, document)
		require.NoError(t, err)
		require.Equal(t, first.ApplicationID, again.ApplicationID, "one document, one id")
		require.Equal(t, first.AppliedRevision, again.BaseRevision)
		require.Equal(t, again.BaseRevision, again.AppliedRevision)
		require.Empty(t, again.Changes)
		require.Empty(t, again.Conflicts)
		require.Zero(t, again.ProductsChanged)
		require.Zero(t, again.PricesChanged)

		// The console deletes one of its products: applying the same file
		// again creates it, under its key's id, and the receipt says so.
		starter := collect(t, a.alphaRemote.Catalog().ListProducts(ctx, billing.ProductListParams{Keys: []string{"starter"}}))
		require.Len(t, starter, 1)
		deleted := starter[0]
		require.NoError(t, invokeErr(ctx, a.alphaRemote, "DeleteProduct", deleted.ID, billing.DeleteProductParams{ExpectedRevision: &deleted.Revision}))
		_, err = invoke[*billing.Product](ctx, a.alphaRemote, "GetProduct", deleted.ID)
		require.ErrorIs(t, err, billing.ErrNotFound)
		restored, err := a.alphaRemote.Catalog().Apply(ctx, document)
		require.NoError(t, err)
		require.Empty(t, restored.Conflicts)
		require.Greater(t, restored.AppliedRevision, restored.BaseRevision)
		changed := make([]string, len(restored.Changes))
		for i, c := range restored.Changes {
			changed[i] = string(c.Object) + " " + c.Key
		}
		require.ElementsMatch(t, []string{"product starter", "price once"}, changed)
		require.Equal(t, 1, restored.ProductsChanged)
		require.Equal(t, 1, restored.PricesChanged)
		back, err := invoke[*billing.Product](ctx, a.alphaRemote, "GetProduct", deleted.ID)
		require.NoError(t, err)
		require.Equal(t, "Starter", back.DisplayName)
		require.Equal(t, []string{"starter"}, back.Entitlements)
		require.False(t, back.Archived)
		require.Greater(t, back.Revision, deleted.Revision)
		require.Len(t, back.Prices, 1)
		require.EqualValues(t, 5_000_000, back.Prices[0].UnitAmount)
		require.False(t, back.Prices[0].Archived)
	})

	t.Run("OR-J05-S23/a-retried-http-apply-answers-its-first-receipt", func(t *testing.T) {
		a := newAuthorityWorld(t)
		ctx := t.Context()
		document, err := catalog.ParseApplicationJSON([]byte(`{"schema_version":1,"products":{"keyed":{"display_name":"Keyed","prices":{"once":{"kind":"fixed","fixed":{"amount":"2 USD"}}}}}}`))
		require.NoError(t, err)
		key := map[string]string{"Idempotency-Key": "catalog-" + uuid.NewString()}
		status, raw := a.request(t, http.MethodPost, "/v1/catalog/apply", a.alphaKey.Secret, document, key)
		require.Equal(t, http.StatusOK, status, string(raw))
		var first billing.CatalogApplicationReceipt
		require.NoError(t, json.Unmarshal(raw, &first))
		require.Len(t, first.Changes, 2)

		// The console deletes the product. A retry under the key answers the
		// first receipt and applies nothing: the product stays deleted.
		products := collect(t, a.alphaRemote.Catalog().ListProducts(ctx, billing.ProductListParams{Keys: []string{"keyed"}}))
		require.Len(t, products, 1)
		keyed := products[0].ID
		require.NoError(t, invokeErr(ctx, a.alphaRemote, "DeleteProduct", keyed, billing.DeleteProductParams{}))
		recorded := historyOf(t, a.alphaRemote, billing.LogListParams{})
		status, retried := a.request(t, http.MethodPost, "/v1/catalog/apply", a.alphaKey.Secret, document, key)
		require.Equal(t, http.StatusOK, status, string(retried))
		require.JSONEq(t, string(raw), string(retried))
		_, err = invoke[*billing.Product](ctx, a.alphaRemote, "GetProduct", keyed)
		require.ErrorIs(t, err, billing.ErrNotFound)
		require.Len(t, historyOf(t, a.alphaRemote, billing.LogListParams{}), len(recorded), "the retry records nothing")

		// The key names that document only.
		other := *document
		other.Products = map[string]catalog.ApplyProduct{"other": {DisplayName: catalog.Value("Other")}}
		status, raw = a.request(t, http.MethodPost, "/v1/catalog/apply", a.alphaKey.Secret, &other, key)
		require.Equal(t, http.StatusUnprocessableEntity, status, string(raw))
		require.Contains(t, string(raw), `"code":"idempotency_key_reused"`)

		// Without a key the document applies again: the product is back.
		status, raw = a.request(t, http.MethodPost, "/v1/catalog/apply", a.alphaKey.Secret, document)
		require.Equal(t, http.StatusOK, status, string(raw))
		var reapplied billing.CatalogApplicationReceipt
		require.NoError(t, json.Unmarshal(raw, &reapplied))
		require.Len(t, reapplied.Changes, 2)
		_, err = invoke[*billing.Product](ctx, a.alphaRemote, "GetProduct", keyed)
		require.NoError(t, err)
	})
}
