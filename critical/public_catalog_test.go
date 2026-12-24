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
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails"
	openrailshttp "github.com/open-rails/openrails/adapters/http"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/embedded"
	"github.com/open-rails/openrails/internal/catalogrules/syntax"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/destructive"
	catalogmod "github.com/open-rails/openrails/internal/modules/catalog"
	"github.com/open-rails/openrails/internal/stripemock"
)

func publicSale(t *testing.T, a *authorityWorld, key string, amount int64, hours *int) (*billing.Product, *billing.Price) {
	t.Helper()
	product, err := invoke[*billing.Product](t.Context(), a.alphaRemote, "CreateProduct", billing.CreateProductParams{Key: key, DisplayName: "Public contract " + key, Ownership: catalog.OwnershipConsumable, Entitlements: []string{"library:read"}})
	require.NoError(t, err)
	price, err := invoke[*billing.Price](t.Context(), a.alphaRemote, "CreatePrice", billing.CreatePriceParams{ProductID: product.ID, Key: key, Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(amount), AccessDurationHours: hours}})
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
	input := billing.CreateMyCheckoutSessionParams{Lines: []billing.LineParams{{PriceID: price, Quantity: ptr(quantity)}}, ExpectedTotal: ptr(decUSD(total)), Reusable: ptr(true), Payment: &billing.PaymentParams{Token: p.core.NewPaymentMethod(stripemock.Card{Brand: "visa", Last4: "4242"})}}
	status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, input, map[string]string{"Idempotency-Key": key})
	require.Equal(t, http.StatusCreated, status, string(raw))
	invoice := paidCheckoutInvoice(t, a, raw)
	require.Equal(t, billing.CustomerID(uuid.MustParse(a.alice.ID)), invoice.CustomerID)
	require.Equal(t, decUSD(total), invoice.Total)
	require.NotNil(t, invoice.Payment.PaymentID)
	return invoice
}

func TestPublicCatalog(t *testing.T) {
	t.Run("OR-J05-S18/the-catalog-document-applies-back-unchanged", func(t *testing.T) {
		iw := bootImportWorld(t, "ccbill")
		catalogFromFile(t, iw.world)
		ctx, api := t.Context(), iw.alphaRemote
		flex := "681cb38f-afb9-4665-931f-2b896072178a"
		document, err := catalog.ParseApplicationYAML([]byte(`schema_version: 1
default_entitlements: [member:basic]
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
		_, err = catalog.ParseApplicationYAML([]byte("schema_version: 1\nproducts: {p: {display_name: P, entitlements: [member:builder]}}\n"))
		require.ErrorContains(t, err, `quote "member:builder"`)
		first, err := api.Catalog().Apply(ctx, document)
		require.NoError(t, err)
		require.Empty(t, first.Failed)
		require.Empty(t, first.Warnings)

		// The dashboard takes the catalog over and edits it: Bronze archived,
		// Gold described, Weekly at a new amount, Launch moved to a second
		// version and archived.
		catalogFromDashboard(t, iw.world)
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
		_, err = invoke[*billing.Price](ctx, api, "CreatePrice", billing.CreatePriceParams{ProductID: ids["gold"], Key: "weekly", Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(7_000_000), BillingIntervalHours: ptr(168), AccessDurationHours: ptr(192)}})
		require.NoError(t, err)
		launch, err := invoke[*billing.Price](ctx, api, "CreatePrice", billing.CreatePriceParams{ProductID: ids["gold"], Key: "launch", Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(12_000_000), BillingIntervalMonths: ptr(1)}})
		require.NoError(t, err)
		_, err = invoke[*billing.Price](ctx, api, "UpdatePrice", launch.ID, billing.UpdatePriceParams{Archived: catalog.Value(true)})
		require.NoError(t, err)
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
		require.NotContains(t, exported.Products, "bronze", "an archived product is no part of a file")
		monthly := gold.Prices["monthly"]
		require.Equal(t, catalog.Value(decUSD(20_000_000)), monthly.UnitAmount)
		require.Equal(t, catalog.Value(catalog.Currency("USD")), monthly.Currency)
		require.Equal(t, catalog.Value(1), monthly.BillingIntervalMonths)
		require.False(t, monthly.AccessDurationHours.Set, "access follows the calendar month")
		weekly := gold.Prices["weekly"]
		require.Empty(t, weekly.ID, "a live key is its live version")
		require.Equal(t, catalog.Value(decUSD(7_000_000)), weekly.UnitAmount)
		require.Equal(t, catalog.Value(168), weekly.BillingIntervalHours)
		require.Equal(t, catalog.Value(192), weekly.AccessDurationHours)
		require.NotContains(t, gold.Prices, "launch", "nor is an archived price key")
		require.Equal(t, catalog.ApplyProviderPrice{
			PSP: "ccbill", FlexID: flex, RecurringBillingOptionID: "0000000020", Currency: "USD", UnitAmount: ptr(decUSD(20_000_000)), BillingIntervalHours: ptr(720),
		}, gold.ProviderPrices["ccbill-monthly"], "CCBill cannot be asked: its terms are declared")
		pass := gold.ProviderPrices["ccbill-pass"]
		require.True(t, pass.OneOff)
		require.Equal(t, ptr(48), pass.BillingIntervalHours, "a one-off's interval is the access CCBill sells")
		day := exported.Products["pass"].Prices["day"]
		require.Equal(t, catalog.Value(24), day.AccessDurationHours)
		require.False(t, day.BillingIntervalHours.Set)
		local, err := invoke[*catalog.Application](ctx, iw.alpha, "GetCatalogDocument")
		require.NoError(t, err)
		require.Equal(t, exported, local, "in process and over HTTP it is one document") //openrails:testequal the catalog document decodes every bound in UTC

		// Back to a file: the dashboard's catalog, as a document, is that file;
		// applying it changes nothing.
		catalogFromFile(t, iw.world)
		again, err := api.Catalog().Apply(ctx, exported)
		require.NoError(t, err)
		require.Empty(t, again.Changes, "applying the document changes nothing")
		require.Empty(t, again.Failed)
		require.Empty(t, again.Warnings)
		require.Equal(t, before, prices(), "no price is created, archived or restored")
		after, err := invoke[*catalog.Application](ctx, api, "GetCatalogDocument")
		require.NoError(t, err)
		require.Equal(t, exported, after) //openrails:testequal the catalog document decodes every bound in UTC
	})

	t.Run("OR-J05-S17/catalog-writes-only-changed-state", func(t *testing.T) {
		a := newAuthorityWorld(t)
		catalogFromFile(t, a.world)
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
		document, err := catalog.ParseApplicationJSON([]byte(`{"schema_version":1,"products":{"measured":{"display_name":"Measured","description":"Description","entitlements":["measured"],"prices":{"once":{"kind":"fixed","fixed":{"amount":"1 USD"}}}}},"meters":{"events":{"event_type":"events","aggregation":"count"}},"allowances":{"cap":{"meter":"events","amount":"100"}},"default_entitlements":["free"]}`))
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

		// Equal edits from the dashboard write nothing either.
		catalogFromDashboard(t, a.world)
		products, err := invoke[*billing.ListPage[billing.Product]](t.Context(), a.alphaRemote, "ListProducts", billing.ProductListParams{Keys: []string{"measured"}})
		require.NoError(t, err)
		require.Len(t, products.Items, 1)
		product := products.Items[0]
		prices, err := invoke[*billing.ListPage[billing.Price]](t.Context(), a.alphaRemote, "ListPrices", billing.PriceListParams{ProductID: product.ID})
		require.NoError(t, err)
		require.Len(t, prices.Items, 1)
		for _, name := range []string{"products", "prices", "catalog_meters", "catalog_allowances", "catalog_grants"} {
			before := snapshot(name)
			switch name {
			case "products":
				got, err := invoke[*billing.Product](t.Context(), a.alphaRemote, "UpdateProduct", product.ID, billing.UpdateProductParams{DisplayName: catalog.Value(product.DisplayName), ExpectedRevision: &product.Revision})
				require.NoError(t, err)
				same(t, product, *got)
				_, err = invoke[*billing.Product](t.Context(), a.alphaRemote, "UpdateProduct", product.ID, billing.UpdateProductParams{DisplayName: catalog.Value(product.DisplayName), ExpectedRevision: ptr(product.Revision - 1)})
				requireCode(t, err, billing.CodeRevisionMismatch)
			case "prices":
				price := prices.Items[0]
				got, err := invoke[*billing.Price](t.Context(), a.alphaRemote, "UpdatePrice", price.ID, billing.UpdatePriceParams{Archived: catalog.Value(price.Archived), SellVia: catalog.Null[[]catalog.SellVia](), ExpectedRevision: &price.Revision})
				require.NoError(t, err)
				same(t, price, *got)
			case "catalog_meters":
				_, err := invoke[*billing.Meter](t.Context(), a.alphaRemote, "SetMeter", "events", billing.SetMeterParams{EventType: "events", Aggregation: catalog.AggregationCount})
				require.NoError(t, err)
			case "catalog_allowances":
				_, err := invoke[*billing.Allowance](t.Context(), a.alphaRemote, "SetAllowance", "cap", billing.SetAllowanceParams{Meter: "events", Amount: "100"})
				require.NoError(t, err)
			case "catalog_grants":
				repeat, err := declare(t, a.alphaRemote, &catalog.Application{SchemaVersion: catalog.ApplicationSchemaVersion, DefaultEntitlements: catalog.Value([]string{"free"})})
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
				if _, err := catalogmod.Write(ctx, q, edit.merchant, func(*gen.Queries) (int64, error) {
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
		input := billing.CreatePriceParams{ProductID: product.ID, Key: "seats", Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(10_000_000), BillingIntervalHours: ptr(720), Quantity: &catalog.Quantity{Min: 1, Max: 10}}}
		status, raw := a.request(t, http.MethodPost, "/v1/prices", a.alphaKey.Secret, input)
		require.Equal(t, http.StatusCreated, status, string(raw))
		var first billing.Price
		require.NoError(t, json.Unmarshal(raw, &first))
		require.EqualValues(t, 1, first.Version)
		require.False(t, first.Archived)
		require.Equal(t, input.Quantity, first.Quantity)

		input.Quantity = &catalog.Quantity{Min: 1, Max: 50}
		status, raw = a.request(t, http.MethodPost, "/v1/prices", a.alphaKey.Secret, input)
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
		catalogFromFile(t, a.world)
		document, err := catalog.ParseApplicationJSON([]byte(`{"schema_version":1,"products":{"file-team":{"display_name":"File team","prices":{"seats":{"kind":"fixed","fixed":{"amount":"10.00 USD","billing_interval":"30 days","quantity":{"min":1,"max":10}}}}},"other":{"display_name":"Original name"}}}`))
		require.NoError(t, err)
		receipt, err := a.alphaRemote.Catalog().Apply(t.Context(), document)
		require.NoError(t, err)
		require.Empty(t, receipt.Failed)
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
		require.Empty(t, receipt.Failed)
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
		const path = "/v1/products"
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
			same(t, first, replay)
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
			CreditGrant: &catalog.CreditGrantSpec{Currency: "credits", Amount: ptr(decCredits(1_000_000))},
			TierGroup:   ptr(""), TierRank: 2, Ownership: catalog.OwnershipConsumable, Archived: true,
		}
		status, raw = a.request(t, http.MethodPost, path, a.alphaKey.Secret, full)
		require.Equal(t, http.StatusCreated, status, string(raw))
		var stored billing.Product
		require.NoError(t, json.Unmarshal(raw, &stored))
		full.Key, full.DisplayName, full.Description = "retry-full", "Retry full", "Description"
		full.Entitlements, full.RequiredEntitlements = []string{"a:read", "z:read"}, []string{"a:owned", "z:owned"}
		full.CreditGrant = &catalog.CreditGrantSpec{Currency: walletUnit, Amount: ptr(decCredits(1_000_000)), ExpiresAfterDays: ptr(365)}
		full.TierGroup = nil
		status, raw = a.request(t, http.MethodPost, path, a.alphaKey.Secret, full)
		require.Equal(t, http.StatusCreated, status, string(raw))
		var normalized billing.Product
		require.NoError(t, json.Unmarshal(raw, &normalized))
		same(t, stored, normalized)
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
		same(t, concurrent[0], concurrent[1])
	})
	t.Run("OR-J05-S14/meter-edits-preserve-document-keys-and-aggregations", func(t *testing.T) {
		a := newAuthorityWorld(t, func(w *world) {
			// The meter edits are many: the merchant's hourly quota is its daily one.
			w.limits = func(l *destructive.Limits) { l.Merchant.Hour = l.Merchant.Day }
		})
		document, err := catalog.ParseApplicationJSON([]byte(`{"schema_version":1,"meters":{"Mixed Case":{"event_type":"x","aggregation":"count"},"maximum":{"event_type":"x","value_property":"units","aggregation":"max"}}}`))
		require.NoError(t, err)
		receipt, err := declare(t, a.alphaRemote, document)
		require.NoError(t, err)
		require.Len(t, receipt.Changes, 2)
		require.Empty(t, receipt.Failed)

		path := "/v1/meters/" + url.PathEscape("Mixed Case")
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
		same(t, meter, *read)
		_, err = invoke[*billing.Meter](t.Context(), a.alphaRemote, "GetMeter", "mixed-case")
		require.ErrorIs(t, err, billing.ErrNotFound, "editing must not create a normalized alias")

		// Metered prices version independently of the exact meter key.
		product, err := invoke[*billing.Product](t.Context(), a.alphaRemote, "CreateProduct", billing.CreateProductParams{Key: "metered", DisplayName: "Metered"})
		require.NoError(t, err)
		price := billing.CreatePriceParams{ProductID: product.ID, Key: "requests", Kind: catalog.PriceMetered, Currency: "USD",
			Metered: &catalog.MeteredPrice{Meter: "Mixed Case", MeteredTerms: catalog.MeteredTerms{
				Pricing: catalog.RatePrice{Model: catalog.ModelPerUnit, PerUnit: &catalog.PerUnitPrice{UnitAmount: decUSD(1), DivideBy: 1}},
			}},
		}
		first, err := invoke[*billing.Price](t.Context(), a.alphaRemote, "CreatePrice", price)
		require.NoError(t, err)
		created, err := invoke[*billing.Meter](t.Context(), a.alphaRemote, "GetMeter", "Mixed Case")
		require.NoError(t, err)
		require.Equal(t, first.ID, *created.PriceID)
		price.Metered.Pricing.PerUnit.UnitAmount = decUSD(2)
		price.EffectiveFrom = ptr(a.clock.Now().UTC().Truncate(time.Microsecond))
		_, err = invoke[*billing.Price](t.Context(), a.alphaRemote, "CreatePrice", price)
		require.ErrorContains(t, err, "metered price history is protected", "an explicit immediate cutover would change protected coverage")
		cut := a.clock.Now().Add(time.Hour).UTC().Truncate(time.Microsecond)
		price.EffectiveFrom = &cut
		second, err := invoke[*billing.Price](t.Context(), a.alphaRemote, "CreatePrice", price)
		require.NoError(t, err)
		require.NotEqual(t, first.ID, second.ID)
		old, err := invoke[*billing.Price](t.Context(), a.alphaRemote, "GetPrice", first.ID)
		require.NoError(t, err)
		require.False(t, old.Archived)
		sameInstant(t, cut, *old.EffectiveUntil)
		require.Equal(t, decUSD(1), old.Metered.Pricing.PerUnit.UnitAmount)
		declared, err := invoke[*catalog.Application](t.Context(), a.alphaRemote, "GetCatalogDocument")
		require.NoError(t, err)
		version := declared.Products["metered"].Prices["requests"]
		version.Schedule[1].Metered.Pricing.PerUnit.UnitAmount = decUSD(3)
		updated, err := declare(t, a.alphaRemote, declared)
		require.NoError(t, err)
		require.Empty(t, updated.Failed)
		read, err = invoke[*billing.Meter](t.Context(), a.alphaRemote, "GetMeter", "Mixed Case")
		require.NoError(t, err)
		sameInstant(t, created.CreatedAt, read.CreatedAt)
		require.Equal(t, created.Revision, read.Revision)
		scheduled := collect(t, a.alphaRemote.Catalog().ListPrices(t.Context(), billing.PriceListParams{ProductID: product.ID, Key: "requests", EffectiveAt: &cut, Archived: ptr(false)}))
		require.Len(t, scheduled, 1)
		require.Equal(t, decUSD(3), scheduled[0].Metered.Pricing.PerUnit.UnitAmount)
		_, err = invoke[*billing.Price](t.Context(), a.alphaRemote, "UpdatePrice", scheduled[0].ID, billing.UpdatePriceParams{Archived: catalog.Value(true)})
		require.NoError(t, err)
		read, err = invoke[*billing.Meter](t.Context(), a.alphaRemote, "GetMeter", "Mixed Case")
		require.NoError(t, err)
		require.Equal(t, first.ID, *read.PriceID, "withdrawal preserves current coverage during clock skew")
		references, err := catalog.ParseApplicationJSON([]byte(`{
			"schema_version":1,
			"meters":{"jobs":{"event_type":"jobs","aggregation":"count"},"Jobs":{"event_type":"Jobs","aggregation":"count"}},
			"allowances":{
				"mixed":{"meter":"Mixed Case","amount":"100"},
				"jobs":{"meter":"Jobs","amount":"100"}
			},
			"products":{"document-metered":{"display_name":"Document metered","entitlements":["document-metered"],"prices":{"checkout":{"kind":"fixed","currency":"USD","fixed":{"amount":"1 USD"}},"requests":{"kind":"metered","currency":"USD","metered":{"meter":"Jobs","pricing":{"model":"per_unit","per_unit":{"unit_amount":"0.000001 USD","divide_by":1}}}}}}}
		}`))
		require.NoError(t, err)
		receipt, err = declare(t, a.alphaRemote, references)
		require.NoError(t, err)
		require.Empty(t, receipt.Failed)
		for key, meterKey := range map[string]string{"mixed": "Mixed Case", "jobs": "Jobs"} {
			limit, err := invoke[*billing.Allowance](t.Context(), a.alphaRemote, "GetAllowance", key)
			require.NoError(t, err)
			require.Equal(t, ptr(meterKey), limit.Meter)
		}
		read, err = invoke[*billing.Meter](t.Context(), a.alphaRemote, "GetMeter", "Jobs")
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
		_, err = a.alphaRemote.Invoices().Create(t.Context(), billing.CreateInvoiceParams{
			CustomerID: billing.CustomerID(uuid.MustParse(a.alice.ID)), Lines: []billing.LineParams{{PriceID: meteredPrice.ID}},
		}, openrails.WithIdempotencyKey("metered-is-not-a-checkout-price"))
		require.Error(t, err)
		duplicate := price
		duplicate.Key = "another-active-price"
		duplicate.Metered = meteredPrice.Metered
		_, err = invoke[*billing.Price](t.Context(), a.alphaRemote, "CreatePrice", duplicate)
		requireCode(t, err, billing.CodeMeteredPriceOverlap) // a second product outside a tier group pricing the meter
		equal, err := declare(t, a.alphaRemote, references)
		require.NoError(t, err)
		require.Empty(t, equal.Changes, "an unchanged document changes nothing")
		require.Empty(t, equal.Failed)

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
		require.Equal(t, first.ID, *read.PriceID)
		before := *read
		status, raw = a.request(t, http.MethodPut, path, a.alphaKey.Secret, billing.SetMeterParams{EventType: "refused", ValueProperty: "units", Aggregation: catalog.AggregationMax})
		require.Equal(t, http.StatusConflict, status, string(raw))
		require.Contains(t, string(raw), `"code":"meter_in_use"`)
		read, err = invoke[*billing.Meter](t.Context(), a.alphaRemote, "GetMeter", "Mixed Case")
		require.NoError(t, err)
		same(t, before, *read)

		// A document changing it fails the meter alone.
		changed, err := catalog.ParseApplicationJSON([]byte(`{"schema_version":1,"meters":{"Mixed Case":{"event_type":"edited","value_property":"units","aggregation":"max"}}}`))
		require.NoError(t, err)
		refused, err := declare(t, a.alphaRemote, changed)
		requireCode(t, err, billing.CodeCatalogApplyFailed)
		require.Len(t, refused.Failed, 1)
		require.Equal(t, billing.CatalogObjectMeter, refused.Failed[0].Object)
		require.Equal(t, "Mixed Case", refused.Failed[0].Key)
		read, err = invoke[*billing.Meter](t.Context(), a.alphaRemote, "GetMeter", "Mixed Case")
		require.NoError(t, err)
		same(t, before, *read)

		for _, key := range []string{strings.Repeat("m", 300), strings.Repeat("é", 128), " padded "} {
			_, err := catalog.ParseApplicationJSON([]byte(fmt.Sprintf(`{"schema_version":1,"meters":{%q:{"event_type":"x","aggregation":"count"}}}`, key)))
			require.Error(t, err)
			for _, method := range []string{http.MethodGet, http.MethodPut} {
				status, raw := a.request(t, method, "/v1/meters/"+url.PathEscape(key), a.alphaKey.Secret, billing.SetMeterParams{EventType: "x", Aggregation: catalog.AggregationCount})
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
		product, price := publicSale(t, a, "exact-usd", amount("9.99 USD"), nil)
		read, err := invoke[*billing.Price](t.Context(), a.alphaRemote, "GetPrice", price.ID)
		require.NoError(t, err)
		require.Equal(t, product.ID, read.ProductID)
		require.Equal(t, decUSD(9_990_000), read.UnitAmount)
		require.Equal(t, catalog.Currency("USD"), read.Currency)
		preview, err := invoke[*billing.Preview](t.Context(), a.alphaRemote, "PreviewInvoice", billing.PreviewParams{CustomerID: billing.CustomerID(uuid.MustParse(a.alice.ID)), Lines: []billing.LineParams{{PriceID: price.ID, Quantity: ptr(3)}}})
		require.NoError(t, err)
		require.Equal(t, decUSD(29_970_000), preview.Total)
		require.Len(t, preview.Lines, 1)
		require.Nil(t, preview.Lines[0].Refusal)
		require.Equal(t, decUSD(29_970_000), preview.Lines[0].Amount)
		invoice := publicPurchase(t, a, provider, price.ID, 3, 29_970_000, "exact-three")
		require.Equal(t, price.ID, *invoice.Lines[0].PriceID)
		effects := provider.effects(t)
		require.Len(t, effects, 1)
		require.Equal(t, "usd", effects[0].Currency)
		require.EqualValues(t, 2997, effects[0].Amount, "USD native units are micros; the external charge settles exact cents")
	})
	t.Run("OR-J05-S02/invalid-money-and-quantity-cannot-create-a-price", func(t *testing.T) {
		t.Run("public-value-boundaries", func(t *testing.T) {
			for _, sample := range []struct {
				input    string
				units    int64
				currency string
			}{{"9.99 USD", 9_990_000, "USD"}, {"0.000001 USD", 1, "USD"}, {"9223372036854.775807 USD", math.MaxInt64, "USD"}, {"0.000000001 SOL", 1, "SOL"}} {
				doc, err := catalog.ParseApplicationJSON([]byte(fmt.Sprintf(`{"schema_version":1,"products":{"exact":{"display_name":"Exact","prices":{"exact":{"kind":"fixed","fixed":{"amount":%q}}}}}}`, sample.input)))
				require.NoError(t, err)
				price := doc.Products["exact"].Prices["exact"]
				require.Equal(t, decIn(sample.units, catalog.Currency(sample.currency)), price.UnitAmount.Value)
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
			}{{"9007199254.740993", 9_007_199_254_740_993}, {"9223372036854.775807", math.MaxInt64}, {"-9223372036854.775808", math.MinInt64}} {
				var payment billing.Payment
				require.NoError(t, json.Unmarshal([]byte(`{"amount":"`+sample.wire+`","currency":"USD"}`), &payment))
				require.Equal(t, catalog.Decimal(sample.wire), payment.Amount)
				require.Equal(t, sample.amount, parseUSD(t, payment.Amount))
				raw, err := json.Marshal(payment)
				require.NoError(t, err)
				var encoded map[string]json.RawMessage
				require.NoError(t, json.Unmarshal(raw, &encoded))
				require.Equal(t, `"`+sample.wire+`"`, string(encoded["amount"]))
			}
			var numeric billing.Payment
			require.Error(t, json.Unmarshal([]byte(`{"amount":9.99}`), &numeric))
			for _, invalid := range []catalog.Decimal{"9223372036854.775808", "-9223372036854.775809", "9.9900001", "1e6"} {
				_, err := invalid.ParseInt64(6)
				require.Error(t, err, invalid)
			}
		})
		// XYZ is three letters outside the registry: never a merchant's unit,
		// which a document names and its apply checks against the declared.
		for _, amount := range []string{"9.9900001 USD", "9223372036854.775808 USD", "9.99 XYZ", "-1 USD"} {
			t.Run(amount, func(t *testing.T) {
				_, err := catalog.ParseApplicationJSON([]byte(fmt.Sprintf(`{"schema_version":1,"products":{"bad":{"display_name":"Bad","prices":{"bad":{"kind":"fixed","fixed":{"amount":%q}}}}}}`, amount)))
				require.Error(t, err, "a public catalog document must refuse rounding, overflow, unknown currencies and negative prices")
			})
		}
		a, provider := newPaymentWorld(t)
		product, price := publicSale(t, a, "input-boundaries", amount("9.99 USD"), nil)
		for _, invalid := range []billing.CreatePriceParams{
			{ProductID: product.ID, Key: "wrong-currency", Currency: "UNKNOWN", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: "1"}},
			{ProductID: product.ID, Key: "negative", Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: "-1"}},
		} {
			_, err := invoke[*billing.Price](t.Context(), a.alphaRemote, "CreatePrice", invalid)
			require.ErrorIs(t, err, billing.ErrInvalid)
		}
		for _, quantity := range []int{-1, 0} {
			_, err := a.alphaRemote.Invoices().Create(t.Context(), billing.CreateInvoiceParams{CustomerID: billing.CustomerID(uuid.MustParse(a.alice.ID)), Lines: []billing.LineParams{{PriceID: price.ID, Quantity: ptr(quantity)}}}, openrails.WithIdempotencyKey(fmt.Sprint("invalid-quantity-", quantity)))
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
	t.Run("OR-J05-S03/the-last-document-applied-is-the-catalog", func(t *testing.T) {
		a, _ := newPaymentWorld(t)
		catalogFromFile(t, a.world)
		ctx := t.Context()
		document, err := catalog.ParseApplicationJSON([]byte(`{
			"schema_version": 1,
			"products": {"declared": {"display_name": "Original", "entitlements": ["declared"], "prices": {"standard": {"kind":"fixed","fixed":{"amount":"9.99 USD"}}}}, "peer": {"display_name": "Peer"}},
			"meters": {"calls": {"aggregation":"count","event_type":"calls"}},
			"allowances": {"cap": {"meter":"calls","amount":"100"}}
		}`))
		require.NoError(t, err)
		first, err := a.alphaRemote.Catalog().Apply(ctx, document)
		require.NoError(t, err)
		require.Len(t, first.Changes, 5)

		older, err := invoke[*catalog.Application](ctx, a.alphaRemote, "GetCatalogDocument")
		require.NoError(t, err)
		newer, err := invoke[*catalog.Application](ctx, a.alphaRemote, "GetCatalogDocument")
		require.NoError(t, err)
		replace := func(app *catalog.Application, title, event string, amount int64, window string) {
			t.Helper()
			product := app.Products["declared"]
			product.DisplayName = catalog.Value(title)
			price := product.Prices["standard"]
			price.UnitAmount = catalog.Value(decUSD(amount))
			product.Prices["standard"] = price
			app.Products["declared"] = product
			meter := app.Meters["calls"]
			meter.EventType = catalog.Value(event)
			app.Meters["calls"] = meter
			limit := app.Allowances["cap"]
			limit.UsagePeriod = catalog.Value(catalog.UsagePeriod{Interval: window})
			app.Allowances["cap"] = limit
		}
		replace(newer, "Current", "current-calls", 11_000_000, "1 day")
		latest, err := a.alphaRemote.Catalog().Apply(ctx, newer)
		require.NoError(t, err)
		require.Len(t, latest.Changes, 4)

		// A document written before it, applied after it, is the catalog:
		// nothing keeps the newer values, and what it adds applies.
		replace(older, "Older", "old-calls", 17_000_000, "30 minutes")
		older.Products["unrelated"] = catalog.ApplyProduct{DisplayName: catalog.Value("Unrelated")}
		last, err := a.alphaRemote.Catalog().Apply(ctx, older)
		require.NoError(t, err)
		require.Empty(t, last.Failed)
		require.Len(t, last.Changes, 5)
		live, err := invoke[*catalog.Application](ctx, a.alphaRemote, "GetCatalogDocument")
		require.NoError(t, err)
		require.Equal(t, "Older", live.Products["declared"].DisplayName.Value)
		require.Equal(t, decUSD(17_000_000), live.Products["declared"].Prices["standard"].UnitAmount.Value)
		require.Equal(t, "old-calls", live.Meters["calls"].EventType.Value)
		require.Equal(t, "30 minutes", live.Allowances["cap"].UsagePeriod.Value.Interval)

		// The first document again: the catalog is it, the product it never
		// declared archived.
		again, err := a.alphaRemote.Catalog().Apply(ctx, document)
		require.NoError(t, err)
		require.Equal(t, first.ApplicationID, again.ApplicationID)
		require.Len(t, again.Changes, 5)
		require.True(t, productByKey(t, a.alphaRemote, "unrelated").Archived)
		require.Equal(t, "Original", productByKey(t, a.alphaRemote, "declared").DisplayName)
	})
	t.Run("OR-J05-S04/archive-keeps-purchased-access-and-money-history", func(t *testing.T) {
		a, p := newPaymentWorld(t)
		product, price := publicSale(t, a, "archive", amount("9.99 USD"), nil)
		invoice := publicPurchase(t, a, p, price.ID, 1, 9_990_000, "before-archive")
		archived, err := invoke[*billing.Product](t.Context(), a.alphaRemote, "UpdateProduct", product.ID, billing.UpdateProductParams{Archived: catalog.Value(true)})
		require.NoError(t, err)
		require.True(t, archived.Archived)
		kept, err := a.alphaRemote.Invoices().Get(t.Context(), invoice.ID)
		require.NoError(t, err)
		require.Equal(t, billing.InvoicePaid, kept.Status)
		require.Equal(t, decUSD(9_990_000), kept.Total)
		require.Equal(t, product.ID, *kept.Lines[0].ProductID)
		payment, err := a.alphaRemote.Payments().Get(t.Context(), *invoice.Payment.PaymentID)
		require.NoError(t, err)
		require.Equal(t, decUSD(9_990_000), payment.Amount)
		access, err := a.alphaRemote.Entitlements().Check(t.Context(), billing.CheckEntitlementsParams{CustomerID: invoice.CustomerID, Entitlements: []string{"library:read"}})
		require.NoError(t, err)
		require.True(t, access.Entitlements["library:read"])
		_, err = a.alphaRemote.Invoices().Create(t.Context(), billing.CreateInvoiceParams{CustomerID: invoice.CustomerID, Lines: []billing.LineParams{{PriceID: price.ID}}}, openrails.WithIdempotencyKey("after-archive"))
		require.Error(t, err)
		require.Len(t, p.effects(t), 1)
	})
	t.Run("OR-J05-S05/accepted-invoice-terms-survive-price-and-PSP-edits", func(t *testing.T) {
		a, p := newPaymentWorld(t)
		product, price := publicSale(t, a, "immutable", amount("9.99 USD"), ptr(24))
		invoice, err := a.alphaRemote.Invoices().Create(t.Context(), billing.CreateInvoiceParams{CustomerID: billing.CustomerID(uuid.MustParse(a.alice.ID)), Lines: []billing.LineParams{{PriceID: price.ID, Quantity: ptr(3)}}}, openrails.WithIdempotencyKey("accepted-terms"))
		require.NoError(t, err)
		next, err := invoke[*billing.Price](t.Context(), a.alphaRemote, "CreatePrice", billing.CreatePriceParams{ProductID: product.ID, Key: price.Key, Currency: "USD", ExpectedRevision: &price.Revision, Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(14_990_000), AccessDurationHours: ptr(48)}})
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
		declaration.PSPs = billing.PSPs{"stripe": billing.StripePSP{AccountID: "acct_e2e", Environment: billing.EnvironmentTest, SecretKey: "sk_test_critical", WebhookSigningSecret: "whsec_critical_fixture", PublishableKey: "pk_test_rotated"}.PSPConfig()}
		setCfgMerchant(&cfg, "alpha", declaration)
		a.server.Close()
		require.NoError(t, a.engine.Close(t.Context()))
		reopened, err := embedded.New(t.Context(), cfg, a.deps)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, reopened.Close(context.Background())) })
		mux := http.NewServeMux()
		require.NoError(t, openrailshttp.Mount(mux, reopened, embedded.Routes{Auth: a.auth.Authenticator(), RouteGroups: embedded.RouteGroups{Admin: true, Catalog: true, MerchantConfig: true, Programmatic: true}}))
		a.server = httptest.NewServer(mux)
		t.Cleanup(a.server.Close)
		a.alphaRemote = a.remote(t, a.alpha.MerchantID(), a.alphaKey.Secret)
		updatedPSP, err := invoke[*billing.PSP](t.Context(), a.alphaRemote, "GetPSP", psps.Items[0].ID)
		require.NoError(t, err)
		require.Equal(t, "pk_test_rotated", updatedPSP.PublishableKey)
		kept, err := a.alphaRemote.Invoices().Get(t.Context(), invoice.ID)
		require.NoError(t, err)
		require.Equal(t, decUSD(29_970_000), kept.Total)
		require.Equal(t, price.ID, *kept.Lines[0].PriceID)
		require.Equal(t, decUSD(9_990_000), kept.Lines[0].UnitAmount)
		require.Equal(t, 24, *kept.Lines[0].AccessDurationHours)
		status, raw := a.request(t, "POST", "/v1/me/invoices/"+invoice.ID.String()+"/pay", a.aliceToken, billing.PayParams{ExpectedTotal: decUSD(29_970_000), Payment: billing.PaymentParams{Token: p.core.NewPaymentMethod(stripemock.Card{Brand: "visa", Last4: "4242"})}}, map[string]string{"Idempotency-Key": "immutable-invoice-pay"})
		require.Equal(t, http.StatusOK, status, string(raw))
		var paid billing.Invoice
		require.NoError(t, json.Unmarshal(raw, &paid))
		require.Equal(t, invoice.ID, paid.ID)
		require.Equal(t, billing.InvoicePaid, paid.Status)
		require.Equal(t, decUSD(29_970_000), paid.Total)
		effects := p.effects(t)
		require.Len(t, effects, 1)
		require.EqualValues(t, 2997, effects[0].Amount)
	})
	t.Run("OR-J05-S13/a-price-no-method-can-sell-fails-and-keeps-its-terms", func(t *testing.T) {
		a, _ := newPaymentWorld(t)
		catalogFromFile(t, a.world)
		document, err := catalog.ParseApplicationJSON([]byte(`{"schema_version":1,"products":{"pro":{"display_name":"Pro","prices":{"monthly":{"kind":"fixed","fixed":{"amount":"10.00 USD","billing_interval":"30 days"}},"other":{"kind":"fixed","fixed":{"amount":"2.00 USD"}}}}}}`))
		require.NoError(t, err)
		first, err := a.alphaRemote.Catalog().Apply(t.Context(), document)
		require.NoError(t, err)
		require.Empty(t, first.Warnings)
		require.Empty(t, first.Failed)
		price := priceByKey(t, a.alphaRemote, "pro", "monthly")
		require.EqualValues(t, 1, price.Version)
		require.False(t, price.Archived)
		other := priceByKey(t, a.alphaRemote, "pro", "other")

		// Monthly may sell only on Solana, which the merchant has not.
		refused, err := catalog.ParseApplicationJSON([]byte(`{"schema_version":1,"products":{"pro":{"display_name":"Pro","prices":{"monthly":{"kind":"fixed","fixed":{"amount":"10.00 USD","billing_interval":"30 days","sell_via":["solana"]}},"other":{"kind":"fixed","fixed":{"amount":"2.00 USD"}}}}}}`))
		require.NoError(t, err)
		receipt, err := a.alphaRemote.Catalog().Apply(t.Context(), refused)
		requireCode(t, err, billing.CodeCatalogApplyFailed)
		require.Empty(t, receipt.Changes)
		require.Len(t, receipt.Failed, 1)
		require.Equal(t, "pro", *receipt.Failed[0].ProductKey)
		require.Equal(t, "monthly", receipt.Failed[0].Key)
		require.Contains(t, receipt.Failed[0].Message, "Solana")
		kept, err := invoke[*billing.Price](t.Context(), a.alphaRemote, "GetPrice", price.ID)
		require.NoError(t, err)
		same(t, price, *kept)
		untouched, err := invoke[*billing.Price](t.Context(), a.alphaRemote, "GetPrice", other.ID)
		require.NoError(t, err)
		same(t, other, *untouched)
	})

	t.Run("OR-J05-S22/a-reapplied-document-reconciles-with-the-catalog", func(t *testing.T) {
		a := newAuthorityWorld(t)
		catalogFromFile(t, a.world)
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
		require.Empty(t, again.Failed)
		require.Zero(t, again.ProductsChanged)
		require.Zero(t, again.PricesChanged)

		// The dashboard, while it has the catalog, deletes one of its
		// products: back on the file, applying it again creates it, under its
		// key's id, and the receipt says so.
		catalogFromDashboard(t, a.world)
		starter := collect(t, a.alphaRemote.Catalog().ListProducts(ctx, billing.ProductListParams{Keys: []string{"starter"}}))
		require.Len(t, starter, 1)
		deleted := starter[0]
		require.NoError(t, invokeErr(ctx, a.alphaRemote, "DeleteProduct", deleted.ID, billing.DeleteProductParams{ExpectedRevision: &deleted.Revision}))
		_, err = invoke[*billing.Product](ctx, a.alphaRemote, "GetProduct", deleted.ID)
		require.ErrorIs(t, err, billing.ErrNotFound)
		catalogFromFile(t, a.world)
		restored, err := a.alphaRemote.Catalog().Apply(ctx, document)
		require.NoError(t, err)
		require.Empty(t, restored.Failed)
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
		require.Equal(t, decUSD(5_000_000), back.Prices[0].UnitAmount)
		require.False(t, back.Prices[0].Archived)
	})

	t.Run("OR-J05-S23/a-retried-http-apply-answers-its-first-receipt", func(t *testing.T) {
		a := newAuthorityWorld(t)
		catalogFromFile(t, a.world)
		ctx := t.Context()
		document, err := catalog.ParseApplicationJSON([]byte(`{"schema_version":1,"products":{"keyed":{"display_name":"Keyed","prices":{"once":{"kind":"fixed","fixed":{"amount":"2 USD"}}}}}}`))
		require.NoError(t, err)
		key := map[string]string{"Idempotency-Key": "catalog-" + uuid.NewString()}
		status, raw := a.request(t, http.MethodPost, "/v1/catalog/apply", a.alphaKey.Secret, document, key)
		require.Equal(t, http.StatusOK, status, string(raw))
		var first billing.CatalogApplicationReceipt
		require.NoError(t, json.Unmarshal(raw, &first))
		require.Len(t, first.Changes, 2)

		// The dashboard, while it has the catalog, deletes the product. A
		// retry under the key answers the first receipt and applies nothing:
		// the product stays deleted.
		catalogFromDashboard(t, a.world)
		products := collect(t, a.alphaRemote.Catalog().ListProducts(ctx, billing.ProductListParams{Keys: []string{"keyed"}}))
		require.Len(t, products, 1)
		keyed := products[0].ID
		require.NoError(t, invokeErr(ctx, a.alphaRemote, "DeleteProduct", keyed, billing.DeleteProductParams{}))
		catalogFromFile(t, a.world)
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

	t.Run("OR-J05-S52/the-keyed-receipt-commits-with-the-catalog", func(t *testing.T) {
		a := newAuthorityWorld(t)
		catalogFromFile(t, a.world)
		ctx := t.Context()
		schema := pgx.Identifier{a.schema}.Sanitize()
		expireLease := "UPDATE " + schema + ".idempotency_keys SET lease_expires_at = now() WHERE operation = 'catalog_documents.apply' AND idempotency_key = $1 AND status = 'processing'"
		key := "catalog-commit"
		headers := map[string]string{"Idempotency-Key": key}
		document, err := catalog.ParseApplicationJSON([]byte(`{"schema_version":1,"products":{"keyed":{"display_name":"Keyed"}}}`))
		require.NoError(t, err)

		// Disconnect a separate receipt write, and force a disconnect on a second key.
		_, err = a.pool.Exec(ctx, fmt.Sprintf(`
			CREATE FUNCTION %[1]s.mark_catalog_transaction() RETURNS trigger LANGUAGE plpgsql AS $$
			BEGIN
				PERFORM set_config('test.catalog_written', 'yes', true);
				RETURN NEW;
			END;
			$$;
			CREATE TRIGGER mark_catalog_transaction AFTER UPDATE OF catalog_revision ON %[1]s.merchants
				FOR EACH ROW EXECUTE FUNCTION %[1]s.mark_catalog_transaction();
			CREATE FUNCTION %[1]s.interrupt_separate_completion() RETURNS trigger LANGUAGE plpgsql AS $$
			BEGIN
				IF NEW.idempotency_key = 'catalog-before-commit'
					OR current_setting('test.catalog_written', true) IS DISTINCT FROM 'yes' THEN
					PERFORM pg_terminate_backend(pg_backend_pid());
				END IF;
				RETURN NEW;
			END;
			$$;
			CREATE TRIGGER interrupt_separate_completion BEFORE UPDATE ON %[1]s.idempotency_keys
				FOR EACH ROW WHEN (NEW.operation = 'catalog_documents.apply' AND NEW.status = 'succeeded')
				EXECUTE FUNCTION %[1]s.interrupt_separate_completion();
		`, schema))
		require.NoError(t, err)

		_, lost := a.request(t, http.MethodPost, "/v1/catalog/apply", a.alphaKey.Secret, document, headers)
		products := collect(t, a.alphaRemote.Catalog().ListProducts(ctx, billing.ProductListParams{Keys: []string{"keyed"}}))
		require.Len(t, products, 1, "the catalog committed before the response was lost")
		_, err = a.pool.Exec(ctx, "ALTER TABLE "+schema+".idempotency_keys DISABLE TRIGGER interrupt_separate_completion")
		require.NoError(t, err)
		_, err = a.pool.Exec(ctx, expireLease, key)
		require.NoError(t, err)

		status, raw := a.request(t, http.MethodPost, "/v1/catalog/apply", a.alphaKey.Secret, document, headers)
		require.Equal(t, http.StatusOK, status, string(raw))
		var replay billing.CatalogApplicationReceipt
		require.NoError(t, json.Unmarshal(raw, &replay))
		require.Len(t, replay.Changes, 1)
		require.Greater(t, replay.AppliedRevision, replay.BaseRevision)
		require.JSONEq(t, string(lost), string(raw))

		_, err = a.pool.Exec(ctx, "ALTER TABLE "+schema+".idempotency_keys ENABLE TRIGGER interrupt_separate_completion")
		require.NoError(t, err)
		headers["Idempotency-Key"] = "catalog-before-commit"
		product := document.Products["keyed"]
		product.DisplayName = catalog.Value("Updated")
		document.Products["keyed"] = product
		status, raw = a.request(t, http.MethodPost, "/v1/catalog/apply", a.alphaKey.Secret, document, headers)
		require.Equal(t, http.StatusInternalServerError, status, string(raw))
		products = collect(t, a.alphaRemote.Catalog().ListProducts(ctx, billing.ProductListParams{Keys: []string{"keyed"}}))
		require.Len(t, products, 1)
		require.Equal(t, "Keyed", products[0].DisplayName)

		_, err = a.pool.Exec(ctx, "DROP TRIGGER interrupt_separate_completion ON "+schema+".idempotency_keys")
		require.NoError(t, err)
		_, err = a.pool.Exec(ctx, expireLease, headers["Idempotency-Key"])
		require.NoError(t, err)
		status, raw = a.request(t, http.MethodPost, "/v1/catalog/apply", a.alphaKey.Secret, document, headers)
		require.Equal(t, http.StatusOK, status, string(raw))
		var retried billing.CatalogApplicationReceipt
		require.NoError(t, json.Unmarshal(raw, &retried))
		require.Len(t, retried.Changes, 1)
		require.Equal(t, replay.AppliedRevision, retried.BaseRevision)
		require.Greater(t, retried.AppliedRevision, retried.BaseRevision)
	})
}
