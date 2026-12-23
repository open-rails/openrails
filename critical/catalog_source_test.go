//go:build integration

package critical_test

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/billing/ops"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/hosttools"
	"github.com/open-rails/openrails/internal/merchantbootstrap"
	"github.com/open-rails/openrails/internal/stripemock"
	"github.com/stretchr/testify/require"
)

// catalogFrom switches the merchant's catalog source as its operator does.
func catalogFrom(t *testing.T, host *openrails.Client, source billing.CatalogSource) {
	t.Helper()
	controls, err := host.Merchant().UpdateControls(t.Context(), ops.UpdateMerchantControlsParams{CatalogSource: catalog.Value(source), Reason: "critical: the catalog comes from the " + string(source)})
	require.NoError(t, err)
	require.Equal(t, source, controls.CatalogSource)
}

// writtenUSD writes USD micros as a document does: "0.000001 USD".
func writtenUSD(micros string) string {
	n, err := strconv.ParseInt(micros, 10, 64)
	if err != nil {
		panic(err)
	}
	return catalog.Amount{Value: n, Currency: "USD"}.String()
}

func catalogFile(t *testing.T, yaml string) *catalog.Application {
	t.Helper()
	document, err := catalog.ParseApplicationYAML([]byte(yaml))
	require.NoError(t, err)
	return document
}

// changed names each object a receipt changed: "product gold", "price
// monthly of gold".
func changed(receipt *billing.CatalogApplicationReceipt) []string {
	out := []string{}
	for _, c := range receipt.Changes {
		name := string(c.Object) + " " + c.Key
		if c.ProductKey != nil {
			name += " of " + *c.ProductKey
		}
		out = append(out, name)
	}
	return out
}

func failed(receipt *billing.CatalogApplicationReceipt) []string {
	out := []string{}
	for _, f := range receipt.Failed {
		name := string(f.Object) + " " + f.Key
		if f.ProductKey != nil {
			name += " of " + *f.ProductKey
		}
		out = append(out, name)
	}
	return out
}

func productByKey(t *testing.T, c *openrails.Client, key string) billing.Product {
	t.Helper()
	products := collect(t, c.Catalog().ListProducts(t.Context(), billing.ProductListParams{Keys: []string{key}}))
	require.Len(t, products, 1, "product %s", key)
	return products[0]
}

func priceByKey(t *testing.T, c *openrails.Client, product, key string) billing.Price {
	t.Helper()
	prices := collect(t, c.Catalog().ListPrices(t.Context(), billing.PriceListParams{ProductKey: product, Key: key}))
	require.NotEmpty(t, prices, "price %s of %s", key, product)
	for _, p := range prices {
		if !p.Archived {
			return p
		}
	}
	return prices[0]
}

const goldAndSilver = `schema_version: 1
default_entitlements: [reader]
meters:
  calls: {event_type: call, aggregation: count}
products:
  gold:
    display_name: Gold
    entitlements: [member:gold]
    prices:
      monthly: {kind: fixed, fixed: {amount: 20 USD, billing_interval: 1 month}}
      yearly: {kind: fixed, fixed: {amount: 200 USD, billing_interval: 12 months}}
  silver:
    display_name: Silver
    entitlements: [member:silver]
    prices:
      monthly: {kind: fixed, fixed: {amount: 10 USD, billing_interval: 1 month}}
`

func TestCatalogSource(t *testing.T) {
	t.Run("OR-J05-S44/a-readded-ccbill-offer-restores-its-existing-price", func(t *testing.T) {
		w := bootImportWorld(t, "ccbill")
		catalogFromFile(t, w.world)
		ctx, api := t.Context(), w.alphaRemote
		const product = `schema_version: 1
products:
  membership:
    display_name: Membership
`
		document := catalogFile(t, product+`    provider_prices:
      ccbill-monthly: {psp: ccbill, flex_id: "681cb38f-afb9-4665-931f-2b896072178a", recurring_billing_option_id: "0000000020", amount: 20 USD, billing_interval: 30 days}
`)
		_, err := api.Catalog().Apply(ctx, document)
		require.NoError(t, err)
		original := priceByKey(t, api, "membership", "ccbill-monthly")
		require.False(t, original.Archived)
		_, err = api.Catalog().Apply(ctx, catalogFile(t, product))
		require.NoError(t, err)
		require.True(t, priceByKey(t, api, "membership", "ccbill-monthly").Archived)

		receipt, err := api.Catalog().Apply(ctx, document)
		require.NoError(t, err)
		require.Equal(t, []string{"price ccbill-monthly of membership"}, changed(receipt))
		require.Equal(t, []string{"archived"}, receipt.Changes[0].Fields)
		restored := priceByKey(t, api, "membership", "ccbill-monthly")
		require.Equal(t, original.ID, restored.ID)
		require.False(t, restored.Archived)
		exported, err := invoke[*catalog.Application](ctx, api, "GetCatalogDocument")
		require.NoError(t, err)
		require.Contains(t, exported.Products["membership"].ProviderPrices, "ccbill-monthly")
	})

	t.Run("OR-J05-S45/shipping-settings-round-trip-and-a-shipping-edit-is-logged", func(t *testing.T) {
		a := newAuthorityWorld(t)
		ctx, api := t.Context(), a.alphaRemote
		catalogFrom(t, a.alpha, billing.CatalogSourceFile)
		const source = `schema_version: 1
products:
  book:
    display_name: Book
    shipping_profile: books
    shipping_spec: {weight_grams: 450, requires_signature: true}
    prices:
      copy: {kind: fixed, fixed: {amount: 25 USD}}
`
		_, err := api.Catalog().Apply(ctx, catalogFile(t, source))
		require.NoError(t, err)
		book := productByKey(t, api, "book")
		require.Equal(t, ptr("books"), book.ShippingProfile)
		require.Equal(t, &catalog.ShippingSpec{WeightGrams: ptr(450), RequiresSignature: true}, book.ShippingSpec)
		exported, err := invoke[*catalog.Application](ctx, api, "GetCatalogDocument")
		require.NoError(t, err)
		require.Equal(t, catalog.Value("books"), exported.Products["book"].ShippingProfile)
		require.Equal(t, catalog.Value(*book.ShippingSpec), exported.Products["book"].ShippingSpec)
		unchanged, err := api.Catalog().Apply(ctx, exported)
		require.NoError(t, err)
		require.Empty(t, unchanged.Changes)
		require.Equal(t, book.Revision, productByKey(t, api, "book").Revision)

		a.clock.Advance(time.Hour)
		edited, err := api.Catalog().Apply(ctx, catalogFile(t, strings.Replace(source, "weight_grams: 450", "weight_grams: 500", 1)))
		require.NoError(t, err)
		require.Equal(t, []string{"product book"}, changed(edited))
		require.Equal(t, []string{"shipping_spec"}, edited.Changes[0].Fields)
		require.Greater(t, edited.AppliedRevision, unchanged.AppliedRevision)
		require.Equal(t, ptr(500), productByKey(t, api, "book").ShippingSpec.WeightGrams)
		history := objectHistory(t, api, billing.LogObjectProduct, book.Key)
		require.Len(t, history, 2)
		require.Contains(t, changeOf(t, history[0]).Fields, "shipping_spec")

		// Dashboard PATCH changing only shipping_profile, only shipping_spec, only tax_code,
		// and a metered price's effective_until must all admit and log cleanly with ExpectedRevision.
		catalogFrom(t, a.alpha, billing.CatalogSourceDashboard)
		book = productByKey(t, api, "book")
		editedProfile, err := invoke[*billing.Product](ctx, api, "UpdateProduct", book.ID, billing.UpdateProductParams{
			ShippingProfile:  catalog.Value("express"),
			ExpectedRevision: &book.Revision,
		})
		require.NoError(t, err)
		require.Equal(t, ptr("express"), editedProfile.ShippingProfile)
		require.Greater(t, editedProfile.Revision, book.Revision)

		editedSpec, err := invoke[*billing.Product](ctx, api, "UpdateProduct", book.ID, billing.UpdateProductParams{
			ShippingSpec:     catalog.Value(catalog.ShippingSpec{WeightGrams: ptr(650), RequiresSignature: false}),
			ExpectedRevision: &editedProfile.Revision,
		})
		require.NoError(t, err)
		require.Equal(t, ptr(650), editedSpec.ShippingSpec.WeightGrams)

		editedTax, err := invoke[*billing.Product](ctx, api, "UpdateProduct", book.ID, billing.UpdateProductParams{
			TaxCode:          catalog.Value("physical_books"),
			ExpectedRevision: &editedSpec.Revision,
		})
		require.NoError(t, err)
		require.Equal(t, ptr("physical_books"), editedTax.TaxCode)
		require.Greater(t, editedTax.Revision, editedSpec.Revision)
		taxHistory := objectHistory(t, api, billing.LogObjectProduct, book.Key)
		require.Contains(t, changeOf(t, taxHistory[0]).Fields, "tax_code")

		clearedTax, err := invoke[*billing.Product](ctx, api, "UpdateProduct", book.ID, billing.UpdateProductParams{
			TaxCode:          catalog.Null[string](),
			ExpectedRevision: &editedTax.Revision,
		})
		require.NoError(t, err)
		require.Nil(t, clearedTax.TaxCode)

		_, err = invoke[*billing.Meter](ctx, api, "SetMeter", "pages", billing.SetMeterParams{
			EventType:   "page_print",
			Aggregation: catalog.AggregationCount,
		})
		require.NoError(t, err)
		from := a.clock.Now().UTC().Add(time.Hour).Truncate(time.Second)
		meteredPrice, err := invoke[*billing.Price](ctx, api, "CreatePrice", billing.CreatePriceParams{
			ProductID:     book.ID,
			Key:           "print_usage",
			Kind:          catalog.PriceMetered,
			Currency:      "USD",
			EffectiveFrom: &from,
			Metered: &catalog.MeteredPrice{
				Meter: "pages",
				MeteredTerms: catalog.MeteredTerms{
					Pricing: catalog.RatePrice{
						Model:   catalog.ModelPerUnit,
						PerUnit: &catalog.PerUnitPrice{UnitAmount: "0.05"},
					},
				},
			},
		})
		require.NoError(t, err)
		until := from.Add(24 * time.Hour)
		bounded, err := invoke[*billing.Price](ctx, api, "UpdatePrice", meteredPrice.ID, billing.UpdatePriceParams{
			EffectiveUntil:   catalog.Value(until),
			ExpectedRevision: &meteredPrice.Revision,
		})
		require.NoError(t, err)
		require.NotNil(t, bounded.EffectiveUntil)
		sameInstant(t, until, *bounded.EffectiveUntil)
		unbounded, err := invoke[*billing.Price](ctx, api, "UpdatePrice", meteredPrice.ID, billing.UpdatePriceParams{
			EffectiveUntil:   catalog.Null[time.Time](),
			ExpectedRevision: &bounded.Revision,
		})
		require.NoError(t, err)
		require.Nil(t, unbounded.EffectiveUntil)
	})

	t.Run("OR-J05-S46/a-recurring-price-can-only-return-to-a-unique-product", func(t *testing.T) {
		a := newAuthorityWorld(t)
		ctx, api := t.Context(), a.alphaRemote
		product, err := invoke[*billing.Product](ctx, api, "CreateProduct", billing.CreateProductParams{Key: "access", DisplayName: "Access", Ownership: catalog.OwnershipUnique})
		require.NoError(t, err)
		params := billing.CreatePriceParams{ProductID: product.ID, Key: "monthly", Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(10_000_000), BillingIntervalMonths: ptr(1)}}
		price, err := invoke[*billing.Price](ctx, api, "CreatePrice", params)
		require.NoError(t, err)
		archived, err := invoke[*billing.Price](ctx, api, "UpdatePrice", price.ID, billing.UpdatePriceParams{Archived: catalog.Value(true), ExpectedRevision: &price.Revision})
		require.NoError(t, err)
		product = ptr(productByKey(t, api, "access"))
		consumable, err := invoke[*billing.Product](ctx, api, "UpdateProduct", product.ID, billing.UpdateProductParams{Ownership: catalog.Value(catalog.OwnershipConsumable), ExpectedRevision: &product.Revision})
		require.NoError(t, err)
		restore := billing.UpdatePriceParams{Archived: catalog.Value(false), ExpectedRevision: &archived.Revision}
		_, err = invoke[*billing.Price](ctx, api, "UpdatePrice", price.ID, restore)
		requireCode(t, err, billing.CodeInvalidParam)
		_, err = invoke[*billing.Price](ctx, api, "CreatePrice", params)
		requireCode(t, err, billing.CodeInvalidParam)
		require.True(t, priceByKey(t, api, "access", "monthly").Archived)

		_, err = invoke[*billing.Product](ctx, api, "UpdateProduct", product.ID, billing.UpdateProductParams{Ownership: catalog.Value(catalog.OwnershipUnique), ExpectedRevision: &consumable.Revision})
		require.NoError(t, err)
		restored, err := invoke[*billing.Price](ctx, api, "UpdatePrice", price.ID, restore)
		require.NoError(t, err)
		require.Equal(t, price.ID, restored.ID)
		require.False(t, restored.Archived)

		// Delete the unreferenced product and its unbound recurring price, recreate
		// the key with consumable ownership, and verify POSTing the same recurring
		// terms refuses revival and leaves the price tombstone intact.
		product = ptr(productByKey(t, api, "access"))
		require.NoError(t, invokeErr(ctx, api, "DeleteProduct", product.ID, billing.DeleteProductParams{ExpectedRevision: &product.Revision}))
		recreated, err := invoke[*billing.Product](ctx, api, "CreateProduct", billing.CreateProductParams{Key: "access", DisplayName: "Access", Ownership: catalog.OwnershipConsumable})
		require.NoError(t, err)
		require.Equal(t, product.ID, recreated.ID)
		_, err = invoke[*billing.Price](ctx, api, "CreatePrice", params)
		requireCode(t, err, billing.CodeInvalidParam)
		require.Empty(t, collect(t, api.Catalog().ListPrices(ctx, billing.PriceListParams{ProductKey: "access", Key: "monthly"})))

		table := pgx.Identifier{a.schema, "prices"}.Sanitize()
		var archivedRow bool
		var deletedAt *time.Time
		require.NoError(t, a.pool.QueryRow(ctx,
			"SELECT archived, deleted_at FROM "+table+" WHERE merchant_id = $1 AND product_id = $2 AND key = 'monthly'",
			a.alpha.MerchantID().UUID(), recreated.ID.UUID(),
		).Scan(&archivedRow, &deletedAt))
		require.True(t, archivedRow)
		require.NotNil(t, deletedAt, "refused revival must leave tombstone deleted_at intact")

		_, err = invoke[*billing.Product](ctx, api, "UpdateProduct", recreated.ID, billing.UpdateProductParams{Ownership: catalog.Value(catalog.OwnershipUnique), ExpectedRevision: &recreated.Revision})
		require.NoError(t, err)
		revived, err := invoke[*billing.Price](ctx, api, "CreatePrice", params)
		require.NoError(t, err)
		require.Equal(t, price.ID, revived.ID)
		require.False(t, revived.Archived)
	})

	t.Run("OR-J05-S24/a-reapplied-file-changes-nothing", func(t *testing.T) {
		a := newAuthorityWorld(t)
		ctx := t.Context()
		catalogFrom(t, a.alpha, billing.CatalogSourceFile)
		document := catalogFile(t, goldAndSilver)
		first, err := a.alphaRemote.Catalog().Apply(ctx, document)
		require.NoError(t, err)
		require.Empty(t, first.Failed)
		require.ElementsMatch(t, []string{"grant ", "meter calls", "product gold", "product silver", "price monthly of gold", "price yearly of gold", "price monthly of silver"}, changed(first))
		products := collect(t, a.alphaRemote.Catalog().ListProducts(ctx, billing.ProductListParams{}))
		prices := collect(t, a.alphaRemote.Catalog().ListPrices(ctx, billing.PriceListParams{}))
		recorded := historyOf(t, a.alphaRemote, billing.LogListParams{})

		// Later, the same file again: the catalog already is the file.
		a.clock.Advance(time.Hour)
		again, err := a.alphaRemote.Catalog().Apply(ctx, document)
		require.NoError(t, err)
		require.Equal(t, first.ApplicationID, again.ApplicationID, "one document, one id")
		require.Empty(t, again.Changes)
		require.Empty(t, again.Failed)
		require.Zero(t, again.ProductsChanged)
		require.Zero(t, again.PricesChanged)
		require.Equal(t, first.AppliedRevision, again.BaseRevision)
		require.Equal(t, again.BaseRevision, again.AppliedRevision)
		same(t, products, collect(t, a.alphaRemote.Catalog().ListProducts(ctx, billing.ProductListParams{})))
		same(t, prices, collect(t, a.alphaRemote.Catalog().ListPrices(ctx, billing.PriceListParams{})))
		require.Len(t, historyOf(t, a.alphaRemote, billing.LogListParams{}), len(recorded), "a no-op apply records nothing")

		// Over HTTP too: 200 and nothing changed.
		status, raw := a.request(t, http.MethodPost, "/v1/catalog/apply", a.alphaKey.Secret, document)
		require.Equal(t, http.StatusOK, status, string(raw))
		var receipt billing.CatalogApplicationReceipt
		require.NoError(t, json.Unmarshal(raw, &receipt))
		require.Empty(t, receipt.Changes)
	})

	t.Run("OR-J05-S25/an-object-the-file-drops-is-archived", func(t *testing.T) {
		a := newAuthorityWorld(t)
		ctx := t.Context()
		catalogFrom(t, a.alpha, billing.CatalogSourceFile)
		_, err := a.alphaRemote.Catalog().Apply(ctx, catalogFile(t, goldAndSilver))
		require.NoError(t, err)

		// The file drops Silver and Gold's yearly price, and sets Gold's
		// description: each declared object is the file's, whole.
		dropped, err := a.alphaRemote.Catalog().Apply(ctx, catalogFile(t, `schema_version: 1
default_entitlements: [reader]
meters:
  calls: {event_type: call, aggregation: count}
products:
  gold:
    display_name: Gold
    description: The gold plan
    entitlements: [member:gold]
    prices:
      monthly: {kind: fixed, fixed: {amount: 20 USD, billing_interval: 1 month}}
`))
		require.NoError(t, err)
		require.ElementsMatch(t, []string{"product gold", "product silver", "price yearly of gold"}, changed(dropped))
		for _, c := range dropped.Changes {
			if c.Object == billing.CatalogObjectProduct && c.Key == "silver" || c.Key == "yearly" {
				require.Equal(t, []string{"archived"}, c.Fields, "%s %s", c.Object, c.Key)
			}
		}
		silver := productByKey(t, a.alphaRemote, "silver")
		require.True(t, silver.Archived, "archived, never deleted")
		require.Equal(t, "Silver", silver.DisplayName)
		require.True(t, priceByKey(t, a.alphaRemote, "gold", "yearly").Archived)
		gold := productByKey(t, a.alphaRemote, "gold")
		require.False(t, gold.Archived)
		require.Equal(t, "The gold plan", gold.Description)
		require.False(t, priceByKey(t, a.alphaRemote, "gold", "monthly").Archived)

		// Declared again, they are back on sale.
		back, err := a.alphaRemote.Catalog().Apply(ctx, catalogFile(t, goldAndSilver))
		require.NoError(t, err)
		require.ElementsMatch(t, []string{"product gold", "product silver", "price yearly of gold"}, changed(back))
		require.False(t, productByKey(t, a.alphaRemote, "silver").Archived)
		require.False(t, priceByKey(t, a.alphaRemote, "gold", "yearly").Archived)
		require.Empty(t, productByKey(t, a.alphaRemote, "gold").Description, "an omitted field is its default")
	})

	t.Run("OR-J05-S26/an-object-that-fails-errors-the-apply-and-the-rest-apply", func(t *testing.T) {
		a := newAuthorityWorld(t)
		ctx := t.Context()
		catalogFrom(t, a.alpha, billing.CatalogSourceFile)
		// Plus's recurring price would grant member alongside Basic's outside
		// a tier group; coins names a PSP the merchant does not declare.
		document := catalogFile(t, `schema_version: 1
products:
  basic:
    display_name: Basic
    entitlements: [member]
    prices:
      monthly: {kind: fixed, fixed: {amount: 5 USD, billing_interval: 1 month}}
  plus:
    display_name: Plus
    entitlements: [member]
    prices:
      monthly: {kind: fixed, fixed: {amount: 8 USD, billing_interval: 1 month}}
  coins:
    display_name: Coins
    provider_prices:
      legacy: {psp: nowhere, price_id: price_legacy}
`)
		receipt, err := a.alphaRemote.Catalog().Apply(ctx, document)
		failure := requireCode(t, err, billing.CodeCatalogApplyFailed)
		require.Equal(t, http.StatusUnprocessableEntity, failure.Status)
		require.NotNil(t, receipt, "the receipt comes with the error")
		same(t, receipt, failure.CatalogReceipt)
		require.ElementsMatch(t, []string{"price monthly of plus", "price legacy of coins"}, failed(receipt))
		for _, f := range receipt.Failed {
			require.NotEmpty(t, f.Message)
		}
		require.ElementsMatch(t, []string{"product basic", "price monthly of basic", "product plus", "product coins"}, changed(receipt))
		require.False(t, priceByKey(t, a.alphaRemote, "basic", "monthly").Archived)
		require.Empty(t, collect(t, a.alphaRemote.Catalog().ListPrices(ctx, billing.PriceListParams{ProductKey: "plus"})))
		require.Empty(t, collect(t, a.alphaRemote.Catalog().ListPrices(ctx, billing.PriceListParams{ProductKey: "coins"})))

		// Over HTTP: a 422 whose error carries the receipt. What applied stays
		// applied; what failed fails again.
		status, raw := a.request(t, http.MethodPost, "/v1/catalog/apply", a.alphaKey.Secret, document)
		require.Equal(t, http.StatusUnprocessableEntity, status, string(raw))
		var envelope struct{ Error billing.ErrorDetails }
		require.NoError(t, json.Unmarshal(raw, &envelope))
		require.Equal(t, billing.CodeCatalogApplyFailed, envelope.Error.Code)
		require.NotNil(t, envelope.Error.CatalogReceipt, string(raw))
		require.Empty(t, envelope.Error.CatalogReceipt.Changes)
		require.ElementsMatch(t, []string{"price monthly of plus", "price legacy of coins"}, failed(envelope.Error.CatalogReceipt))

		// Fixed, the file applies whole.
		fixed, err := a.alphaRemote.Catalog().Apply(ctx, catalogFile(t, `schema_version: 1
products:
  basic:
    display_name: Basic
    entitlements: [member]
    tier_group: plans
    tier_rank: 1
    prices:
      monthly: {kind: fixed, fixed: {amount: 5 USD, billing_interval: 1 month}}
  plus:
    display_name: Plus
    entitlements: [member, plus]
    tier_group: plans
    tier_rank: 2
    prices:
      monthly: {kind: fixed, fixed: {amount: 8 USD, billing_interval: 1 month}}
  coins:
    display_name: Coins
`))
		require.NoError(t, err)
		require.Empty(t, fixed.Failed)
		require.False(t, priceByKey(t, a.alphaRemote, "plus", "monthly").Archived)
	})

	t.Run("OR-J05-S27/a-file-merchant-refuses-dashboard-catalog-writes", func(t *testing.T) {
		a := newAuthorityWorld(t)
		ctx := t.Context()
		catalogFrom(t, a.alpha, billing.CatalogSourceFile)
		_, err := a.alphaRemote.Catalog().Apply(ctx, catalogFile(t, goldAndSilver))
		require.NoError(t, err)
		gold := productByKey(t, a.alphaRemote, "gold")
		monthly := priceByKey(t, a.alphaRemote, "gold", "monthly")

		for name, args := range map[string][]any{
			"CreateProduct": {billing.CreateProductParams{Key: "console", DisplayName: "Console"}},
			"UpdateProduct": {gold.ID, billing.UpdateProductParams{DisplayName: catalog.Value("Edited"), ExpectedRevision: &gold.Revision}},
			"DeleteProduct": {gold.ID, billing.DeleteProductParams{}},
			"CreatePrice":   {billing.CreatePriceParams{ProductID: gold.ID, Key: "weekly", Currency: "USD", Kind: catalog.PriceFixed, FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(5 * usd), BillingIntervalHours: ptr(168)}}},
			"UpdatePrice":   {monthly.ID, billing.UpdatePriceParams{Archived: catalog.Value(true)}},
			"SetMeter":      {"calls", billing.SetMeterParams{EventType: "edited", Aggregation: catalog.AggregationCount}},
			"SetAllowance":  {"cap", billing.SetAllowanceParams{Meter: "calls", Amount: "100", UsagePeriod: &catalog.UsagePeriod{Interval: "1 month"}}},
		} {
			err := invokeErr(ctx, a.alphaRemote, name, args...)
			failure := requireCode(t, err, billing.CodeCatalogManagedByFile)
			require.Equal(t, http.StatusConflict, failure.Status, name)
		}
		same(t, gold, productByKey(t, a.alphaRemote, "gold"), "nothing changed")
		require.False(t, priceByKey(t, a.alphaRemote, "gold", "monthly").Archived)

		// Reads are the file's catalog; the console is told it is read-only.
		document, err := invoke[*catalog.Application](ctx, a.alphaRemote, "GetCatalogDocument")
		require.NoError(t, err)
		require.ElementsMatch(t, []string{"gold", "silver"}, slices.Collect(maps.Keys(document.Products)))
		access, err := invoke[*billing.AdminAccess](ctx, a.alphaRemote, "GetAdminAccess")
		require.NoError(t, err)
		require.Equal(t, billing.CatalogSourceFile, access.CatalogSource)

		// Another merchant's dashboard is its own.
		_, err = invoke[*billing.Product](ctx, a.betaRemote, "CreateProduct", billing.CreateProductParams{Key: "console", DisplayName: "Console"})
		require.NoError(t, err)
	})

	t.Run("OR-J05-S28/a-dashboard-merchant-refuses-apply", func(t *testing.T) {
		a := newAuthorityWorld(t)
		ctx := t.Context()
		catalogFrom(t, a.alpha, billing.CatalogSourceDashboard)
		document := catalogFile(t, goldAndSilver)
		receipt, err := a.alphaRemote.Catalog().Apply(ctx, document)
		failure := requireCode(t, err, billing.CodeCatalogManagedByDashboard)
		require.Equal(t, http.StatusConflict, failure.Status)
		require.Nil(t, receipt)
		status, raw := a.request(t, http.MethodPost, "/v1/catalog/apply", a.alphaKey.Secret, document)
		require.Equal(t, http.StatusConflict, status, string(raw))
		require.Contains(t, string(raw), `"code":"catalog_managed_by_dashboard"`)
		require.Empty(t, collect(t, a.alphaRemote.Catalog().ListProducts(ctx, billing.ProductListParams{})), "nothing applied")
		access, err := invoke[*billing.AdminAccess](ctx, a.alphaRemote, "GetAdminAccess")
		require.NoError(t, err)
		require.Equal(t, billing.CatalogSourceDashboard, access.CatalogSource)
	})

	t.Run("OR-J05-S29/a-stale-dashboard-edit-gets-409", func(t *testing.T) {
		a := newAuthorityWorld(t)
		ctx := t.Context()
		catalogFrom(t, a.alpha, billing.CatalogSourceDashboard)
		product, err := invoke[*billing.Product](ctx, a.alphaRemote, "CreateProduct", billing.CreateProductParams{Key: "team", DisplayName: "Team"})
		require.NoError(t, err)

		// Two staff edit the product read at one revision at once: one edit
		// lands, the other is refused and changes nothing.
		names := []string{"Team A", "Team B"}
		errs := make([]error, len(names))
		var wg sync.WaitGroup
		for i, name := range names {
			wg.Go(func() {
				_, errs[i] = invoke[*billing.Product](ctx, a.alphaRemote, "UpdateProduct", product.ID, billing.UpdateProductParams{DisplayName: catalog.Value(name), ExpectedRevision: &product.Revision})
			})
		}
		wg.Wait()
		landed := -1
		for i, err := range errs {
			if err == nil {
				require.Equal(t, -1, landed, "one edit lands")
				landed = i
				continue
			}
			failure := requireCode(t, err, billing.CodeRevisionMismatch)
			require.Equal(t, http.StatusConflict, failure.Status)
		}
		require.NotEqual(t, -1, landed, "one edit lands")
		after := productByKey(t, a.alphaRemote, "team")
		require.Equal(t, names[landed], after.DisplayName)
		require.Greater(t, after.Revision, product.Revision)

		// The refused editor reads again and its edit lands.
		_, err = invoke[*billing.Product](ctx, a.alphaRemote, "UpdateProduct", product.ID, billing.UpdateProductParams{DisplayName: catalog.Value("Team C"), ExpectedRevision: &after.Revision})
		require.NoError(t, err)
		require.Equal(t, "Team C", productByKey(t, a.alphaRemote, "team").DisplayName)
	})

	t.Run("OR-J05-S30/switching-the-catalog-source-both-ways", func(t *testing.T) {
		a := newAuthorityWorld(t)
		ctx := t.Context()
		catalogFrom(t, a.alpha, billing.CatalogSourceFile)
		controls, err := a.alpha.Merchant().GetControls(ctx)
		require.NoError(t, err)
		require.Equal(t, billing.CatalogSourceFile, controls.CatalogSource)
		document := catalogFile(t, goldAndSilver)
		_, err = a.alphaRemote.Catalog().Apply(ctx, document)
		require.NoError(t, err)

		// To the dashboard: the file's catalog is where it starts, and the
		// dashboard edits it.
		catalogFrom(t, a.alpha, billing.CatalogSourceDashboard)
		gold := productByKey(t, a.alphaRemote, "gold")
		require.Equal(t, "Gold", gold.DisplayName)
		_, err = invoke[*billing.Product](ctx, a.alphaRemote, "UpdateProduct", gold.ID, billing.UpdateProductParams{DisplayName: catalog.Value("Gold, edited"), ExpectedRevision: &gold.Revision})
		require.NoError(t, err)
		_, err = invoke[*billing.Product](ctx, a.alphaRemote, "CreateProduct", billing.CreateProductParams{Key: "console", DisplayName: "Console"})
		require.NoError(t, err)
		_, err = a.alphaRemote.Catalog().Apply(ctx, document)
		requireCode(t, err, billing.CodeCatalogManagedByDashboard)

		// Back to the file, by the operator's command: the next apply
		// converges, its edit reverted and the product it never declared
		// archived.
		operator(t, a.world, "catalog", "file", merchantRef(a.alpha.MerchantID()), "the catalog is in git again")
		require.Equal(t, "Gold, edited", productByKey(t, a.alphaRemote, "gold").DisplayName, "switching changes no object")
		receipt, err := a.alphaRemote.Catalog().Apply(ctx, document)
		require.NoError(t, err)
		require.ElementsMatch(t, []string{"product gold", "product console"}, changed(receipt))
		require.Equal(t, "Gold", productByKey(t, a.alphaRemote, "gold").DisplayName)
		require.True(t, productByKey(t, a.alphaRemote, "console").Archived)

		// Each switch is in the merchant's history, oldest first.
		var switches []any
		for _, entry := range controlsHistory(t, a.alphaRemote) {
			if strings.Contains(string(entry.Changes), `"catalog_source"`) {
				_, to := changedField(t, entry, "catalog_source")
				switches = append(switches, to)
			}
		}
		require.Equal(t, []any{"file", "dashboard", "file"}, switches)
	})
	t.Run("OR-J05-S31/a-catalog-grown-past-a-documents-cap-still-applies-its-file", func(t *testing.T) {
		a := newAuthorityWorld(t)
		ctx := t.Context()
		posts := func(from, to int) *catalog.Application {
			products := map[string]catalog.ApplyProduct{}
			for i := from; i < to; i++ {
				products[fmt.Sprintf("post-%04d", i)] = catalog.ApplyProduct{DisplayName: catalog.Value(fmt.Sprintf("Post %d", i))}
			}
			return &catalog.Application{SchemaVersion: catalog.ApplicationSchemaVersion, Products: products}
		}
		// While the dashboard has the catalog it stores a text no document
		// may hold.
		_, err := invoke[*billing.Product](ctx, a.alphaRemote, "CreateProduct", billing.CreateProductParams{Key: "essay", DisplayName: "Essay", Description: strings.Repeat("words ", 4000)})
		require.NoError(t, err)
		catalogFrom(t, a.alpha, billing.CatalogSourceFile)
		first, err := a.alphaRemote.Catalog().Apply(ctx, posts(0, catalog.MaxApplicationItems))
		require.NoError(t, err)
		require.Len(t, first.Changes, catalog.MaxApplicationItems+1, "every post, and the essay archived")
		require.True(t, productByKey(t, a.alphaRemote, "essay").Archived)

		// The next file retires the first post and adds one: the catalog now
		// holds more objects than a document may declare, the file fewer.
		next := posts(1, catalog.MaxApplicationItems+1)
		moved, err := a.alphaRemote.Catalog().Apply(ctx, next)
		require.NoError(t, err)
		require.ElementsMatch(t, []string{"product post-0000", "product post-2000"}, changed(moved))
		require.True(t, productByKey(t, a.alphaRemote, "post-0000").Archived)
		again, err := a.alphaRemote.Catalog().Apply(ctx, next)
		require.NoError(t, err)
		require.Empty(t, again.Changes)
		require.Empty(t, again.Failed)

		// The catalog read back as a file is its live products, the archived
		// ones and the essay left out, and applies back unchanged.
		exported, err := invoke[*catalog.Application](ctx, a.alphaRemote, "GetCatalogDocument")
		require.NoError(t, err)
		require.ElementsMatch(t, slices.Collect(maps.Keys(next.Products)), slices.Collect(maps.Keys(exported.Products)))
		back, err := a.alphaRemote.Catalog().Apply(ctx, exported)
		require.NoError(t, err)
		require.Empty(t, back.Changes)

		// The dashboard puts the essay back on sale: the live catalog is past
		// what a document may declare, and holds a text none may hold. It
		// still reads back whole.
		catalogFrom(t, a.alpha, billing.CatalogSourceDashboard)
		essay := productByKey(t, a.alphaRemote, "essay")
		_, err = invoke[*billing.Product](ctx, a.alphaRemote, "UpdateProduct", essay.ID, billing.UpdateProductParams{Archived: catalog.Value(false), ExpectedRevision: &essay.Revision})
		require.NoError(t, err)
		whole, err := invoke[*catalog.Application](ctx, a.alphaRemote, "GetCatalogDocument")
		require.NoError(t, err)
		require.Len(t, whole.Products, catalog.MaxApplicationItems+1)
		require.Equal(t, essay.Description, whole.Products["essay"].Description.Value)
	})

	t.Run("OR-J05-S32/a-document-whose-product-grants-a-key-it-replaces-is-refused", func(t *testing.T) {
		a := newAuthorityWorld(t)
		ctx := t.Context()
		catalogFrom(t, a.alpha, billing.CatalogSourceFile)
		_, err := a.alphaRemote.Catalog().Apply(ctx, catalogFile(t, "schema_version: 1\nproducts:\n  pass: {display_name: Pass, entitlements: [reader]}\n"))
		require.NoError(t, err)
		pass := productByKey(t, a.alphaRemote, "pass")

		// The file renames reader but still grants it: every apply would move
		// the key and grant it back. It is refused whole.
		_, err = catalog.ParseApplicationYAML([]byte("schema_version: 1\nentitlement_replacements: [{from: reader, to: viewer}]\nproducts:\n  pass: {display_name: Pass, entitlements: [reader]}\n"))
		require.ErrorContains(t, err, `product "pass" grants "reader"`)
		status, raw := a.request(t, http.MethodPost, "/v1/catalog/apply", a.alphaKey.Secret, json.RawMessage(`{"schema_version":1,"entitlement_replacements":[{"from":"reader","to":"viewer"}],"products":{"pass":{"display_name":"Pass","entitlements":["reader"]}}}`))
		require.Equal(t, http.StatusBadRequest, status, string(raw))
		require.Contains(t, string(raw), `"code":"invalid_request_body"`)
		same(t, pass, productByKey(t, a.alphaRemote, "pass"), "nothing applied")

		// Declaring the product with the new key renames it once; the file
		// applied again changes nothing.
		renamed := catalogFile(t, "schema_version: 1\nentitlement_replacements: [{from: reader, to: viewer}]\nproducts:\n  pass: {display_name: Pass, entitlements: [viewer]}\n")
		receipt, err := a.alphaRemote.Catalog().Apply(ctx, renamed)
		require.NoError(t, err)
		require.Equal(t, []string{"product pass"}, changed(receipt))
		require.Len(t, receipt.EntitlementChanges, 1)
		require.Equal(t, []string{"viewer"}, receipt.EntitlementChanges[0].Added)
		require.Equal(t, []string{"reader"}, receipt.EntitlementChanges[0].Removed)
		after := productByKey(t, a.alphaRemote, "pass")
		require.Equal(t, []string{"viewer"}, after.Entitlements)
		again, err := a.alphaRemote.Catalog().Apply(ctx, renamed)
		require.NoError(t, err)
		require.Empty(t, again.Changes)
		require.Empty(t, again.EntitlementChanges)
		require.Equal(t, after.Revision, productByKey(t, a.alphaRemote, "pass").Revision)
	})
	t.Run("OR-J05-S33/a-file-that-moves-a-meters-price-to-another-key-applies", func(t *testing.T) {
		a := newAuthorityWorld(t)
		ctx := t.Context()
		catalogFrom(t, a.alpha, billing.CatalogSourceFile)
		file := func(prices string) *catalog.Application {
			return catalogFile(t, "schema_version: 1\nmeters:\n  calls: {event_type: call, aggregation: count}\nproducts:\n  api:\n    display_name: API\n    prices:\n"+prices)
		}
		metered := func(key, amount string, archived bool) string {
			return "      " + key + ": {kind: metered, currency: USD, archived: " + fmt.Sprint(archived) + ", metered: {meter: calls, pricing: {model: per_unit, per_unit: {unit_amount: '" + writtenUSD(amount) + "'}}}}\n"
		}
		active := func() string {
			t.Helper()
			meter, err := invoke[*billing.Meter](ctx, a.alphaRemote, "GetMeter", "calls")
			require.NoError(t, err)
			require.NotNil(t, meter.PriceID)
			price, err := invoke[*billing.Price](ctx, a.alphaRemote, "GetPrice", *meter.PriceID)
			require.NoError(t, err)
			return price.Key
		}
		_, err := a.alphaRemote.Catalog().Apply(ctx, file(metered("standard", "1", false)))
		require.NoError(t, err)
		require.Equal(t, "standard", active())

		// A product has one live price on a meter. The next file drops standard for
		// discounted, which sorts first: standard leaves sale before discounted
		// takes the meter.
		moved, err := a.alphaRemote.Catalog().Apply(ctx, file(metered("discounted", "2", false)))
		require.NoError(t, err)
		require.Empty(t, moved.Failed)
		require.Equal(t, "discounted", active())
		require.True(t, priceByKey(t, a.alphaRemote, "api", "standard").Archived)

		// And back, declaring discounted archived beside standard live again.
		back, err := a.alphaRemote.Catalog().Apply(ctx, file(metered("discounted", "2", true)+metered("standard", "1", false)))
		require.NoError(t, err)
		require.Empty(t, back.Failed)
		require.Equal(t, "standard", active())
	})
	t.Run("OR-J05-S34/a-file-the-cli-applies-reads-its-new-stripe-provider-price-from-stripe", func(t *testing.T) {
		iw := bootImportWorld(t, "stripe")
		catalogFromFile(t, iw.world)
		iw.stripe.AddProduct("prod_cli", "CLI plan")
		iw.stripe.AddPrice(stripemock.Price{ID: "price_cli", Product: "prod_cli", Amount: 1250, Interval: "month"})
		file := filepath.Join(t.TempDir(), "catalog.yaml")
		require.NoError(t, os.WriteFile(file, []byte(`schema_version: 1
products:
  cli-plan:
    display_name: CLI plan
    entitlements: ["plan:cli"]
    provider_prices:
      stripe-monthly: {psp: stripe, price_id: price_cli}
`), 0o600))
		// The operator's CLI reads the merchant's PSPs from the manifest the
		// host declares them in, and Stripe through the world's fake.
		cfg := iw.cfg
		manifest := &merchantbootstrap.BillingConfig{Version: 1, Merchants: map[string]billing.MerchantDocument{"alpha": cfgMerchant(cfg, "alpha").MerchantDocument}}
		receipt, err := hosttools.ApplyMerchantCatalog(t.Context(), slog.Default(), hosttools.CatalogApplyOptions{Config: &cfg, PGXPool: iw.pool,
			MerchantManifest: manifest, Merchant: "alpha:test", File: file, StripeTransport: iw.deps.StripeTransport})
		require.NoError(t, err)
		require.Empty(t, receipt.Failed)
		require.Positive(t, iw.stripe.Reads("/v1/prices/price_cli"), "the CLI reads the price's terms from Stripe")
		price := priceByKey(t, iw.alphaRemote, "cli-plan", "stripe-monthly")
		require.EqualValues(t, 12_500_000, parseUSD(t, price.UnitAmount))
		require.Equal(t, catalog.Currency("USD"), price.Currency)
		require.NotNil(t, price.BillingIntervalMonths)
		require.Equal(t, 1, *price.BillingIntervalMonths)
		require.NotNil(t, price.Provider)
		require.False(t, price.Provider.Retired)
	})
}
