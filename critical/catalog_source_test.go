//go:build integration

package critical_test

import (
	"encoding/json"
	"fmt"
	"io"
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

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/billing/ops"
	"github.com/open-rails/openrails/catalog"
	internalengine "github.com/open-rails/openrails/internal/engine"
	"github.com/open-rails/openrails/internal/eventstore"
	"github.com/open-rails/openrails/internal/hosttools"
	"github.com/open-rails/openrails/internal/merchant"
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

// catalogDocumentRead is GET /v1/catalog/document over HTTP: the document as
// a file holds it, and why ApplyCatalog would refuse it as one file (its
// OpenRails-Catalog-Not-Applicable header), empty when it applies back.
func catalogDocumentRead(t *testing.T, a *authorityWorld) ([]byte, string) {
	t.Helper()
	request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, a.server.URL+"/v1/catalog/document", nil)
	require.NoError(t, err)
	present(t, a.auth, request, a.alphaKey.Secret)
	response, err := a.server.Client().Do(request)
	require.NoError(t, err)
	defer response.Body.Close()
	raw, err := io.ReadAll(response.Body)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, response.StatusCode, string(raw))
	return raw, response.Header.Get("OpenRails-Catalog-Not-Applicable")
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

func TestMeteredCatalogSchedules(t *testing.T) {
	t.Run("OR-J05-S47/export-and-apply-retain-all-effective-windows", func(t *testing.T) {
		a := newAuthorityWorld(t)
		first, second, cut := dashboardSchedule(t, a)
		ctx := t.Context()
		gap := cut.Add(-20 * time.Minute)
		_, err := a.alphaRemote.Catalog().UpdatePrice(ctx, first.ID, billing.UpdatePriceParams{ExpectedRevision: &second.Revision, EffectiveUntil: catalog.Value(gap)})
		require.NoError(t, err)
		_, err = invoke[*billing.Meter](ctx, a.alphaRemote, "SetMeter", "pages", billing.SetMeterParams{Aggregation: catalog.AggregationCount})
		require.NoError(t, err)
		single := *second.Metered
		single.Meter = "pages"
		_, err = a.alphaRemote.Catalog().CreatePrice(ctx, billing.CreatePriceParams{
			ProductID: second.ProductID, Key: "page-rate", Kind: catalog.PriceMetered, Currency: "USD", Metered: &single,
		})
		require.NoError(t, err)
		a.clock.advanceTo(gap.Add(time.Minute))
		document, err := invoke[*catalog.Application](t.Context(), a.alphaRemote, "GetCatalogDocument")
		require.NoError(t, err)
		got := document.Products["requests"].Prices["rate"]
		raw, err := json.Marshal(got)
		require.NoError(t, err)
		require.Contains(t, string(raw), `"schedule"`)
		require.Contains(t, string(raw), cut.Format(time.RFC3339Nano))

		catalogFrom(t, a.beta, billing.CatalogSourceFile)
		receipt, err := a.betaRemote.Catalog().Apply(t.Context(), document)
		require.NoError(t, err)
		require.Equal(t, 2, receipt.PricesChanged)
		exported, err := invoke[*catalog.Application](t.Context(), a.betaRemote, "GetCatalogDocument")
		require.NoError(t, err)
		same(t, document.Products["requests"].Prices, exported.Products["requests"].Prices)
		require.Len(t, exported.Products["requests"].Prices["page-rate"].Schedule, 1)
		before := scheduleWriteCounts(t, a.world, a.beta.MerchantID())
		replayed, err := a.betaRemote.Catalog().Apply(t.Context(), document)
		require.NoError(t, err)
		require.Empty(t, replayed.Changes)
		require.Equal(t, receipt.AppliedRevision, replayed.AppliedRevision)
		require.Equal(t, before, scheduleWriteCounts(t, a.world, a.beta.MerchantID()))
		require.NotEqual(t, first.ID, second.ID)
	})
	t.Run("OR-J05-S48/omission-keeps-the-old-window-and-withdraws-future-versions", func(t *testing.T) {
		a := newAuthorityWorld(t, calendarMonths, withRedis(t))
		earlyInMonth(a.world)
		first, second, cut := dashboardSchedule(t, a)
		ctx := t.Context()
		thirdFrom := cut.Add(time.Hour)
		third, err := a.alphaRemote.Catalog().CreatePrice(ctx, billing.CreatePriceParams{
			ProductID: first.ProductID, Key: "rate", Kind: catalog.PriceMetered, Currency: "USD",
			EffectiveFrom: &thirdFrom, Metered: second.Metered,
		})
		require.NoError(t, err)
		exported, err := invoke[*catalog.Application](ctx, a.alphaRemote, "GetCatalogDocument")
		require.NoError(t, err)
		catalogFrom(t, a.beta, billing.CatalogSourceFile)
		_, err = a.betaRemote.Catalog().Apply(ctx, exported)
		require.NoError(t, err)
		catalogFrom(t, a.alpha, billing.CatalogSourceFile)
		withdrawal := a.clock.Now().Add(5 * time.Minute).Truncate(time.Microsecond).Add(time.Microsecond)
		for _, api := range []*openrails.Client{a.alphaRemote, a.betaRemote} {
			document := catalogFile(t, "schema_version: 1\n")
			if api == a.alphaRemote {
				document = catalogFile(t, "schema_version: 1\nproducts:\n  requests: {display_name: Requests}\n")
			}
			receipt, err := api.Catalog().Apply(ctx, document)
			require.NoError(t, err)
			require.Equal(t, 1, receipt.PricesChanged)
			current, err := invoke[*catalog.Application](ctx, api, "GetCatalogDocument")
			require.NoError(t, err)
			schedule := current.Products["requests"].Prices["rate"].Schedule
			require.Len(t, schedule, 1)
			sameInstant(t, withdrawal, schedule[0].EffectiveUntil.Value)
			require.Equal(t, api == a.betaRemote, current.Products["requests"].Archived.Value)
			before := scheduleWriteCounts(t, a.world, api.MerchantID())
			replayed, err := api.Catalog().Apply(ctx, document)
			require.NoError(t, err)
			require.Empty(t, replayed.Changes)
			require.Equal(t, before, scheduleWriteCounts(t, a.world, api.MerchantID()))
		}
		for _, id := range []billing.PriceID{second.ID, third.ID} {
			canceled, err := a.alphaRemote.Catalog().GetPrice(ctx, id)
			require.NoError(t, err)
			require.True(t, canceled.Archived)
		}
		a.clock.advanceTo(withdrawal.Add(time.Second))
		for _, api := range []*openrails.Client{a.alphaRemote, a.betaRemote} {
			customer := customerOf(a.alice)
			require.NoError(t, api.Customers().Ensure(ctx, []billing.CustomerID{customer}))
			require.Empty(t, createEvents(t, api,
				billing.UsageEvent{CustomerID: customer, Currency: "USD", EventType: "requests", Source: "critical", ID: "after-withdrawal", Timestamp: withdrawal.Add(time.Microsecond)},
				billing.UsageEvent{CustomerID: customer, Currency: "USD", EventType: "requests", Source: "critical", ID: "withdrawn", Timestamp: withdrawal},
				billing.UsageEvent{CustomerID: customer, Currency: "USD", EventType: "requests", Source: "critical", ID: "before-withdrawal", Timestamp: withdrawal.Add(-time.Microsecond)},
			).Refused)
			dollars(t, api, customer, 1_000_000, 0)
		}
		fleet := quietFleet(t, a.world)
		nextMonth(a.world)
		postDays(t, fleet)
		invoices := periodUsageInvoices(t, a.alphaRemote, customerOf(a.alice))
		require.Len(t, invoices, 1)
		require.Len(t, invoices[0].Lines, 1)
		require.Equal(t, first.ID, *invoices[0].Lines[0].PriceID)
		require.Equal(t, decUSD(1_000_000), invoices[0].Total)
		_, err = a.alphaRemote.Catalog().Apply(ctx, catalogFile(t, "schema_version: 1\n"))
		require.NoError(t, err)
		same(t, invoices, periodUsageInvoices(t, a.alphaRemote, customerOf(a.alice)))
	})
	t.Run("OR-J05-S49/both-sources-rate-and-post-across-the-microsecond-boundary", func(t *testing.T) {
		a := newAuthorityWorld(t, calendarMonths, withRedis(t), func(w *world) {
			beta := cfgMerchant(w.cfg, "beta")
			beta.BillingPeriodBoundary = "calendar_month"
			setCfgMerchant(&w.cfg, "beta", beta)
		})
		earlyInMonth(a.world)
		first, second, cut := dashboardSchedule(t, a)
		ctx := t.Context()
		document, err := invoke[*catalog.Application](ctx, a.alphaRemote, "GetCatalogDocument")
		require.NoError(t, err)
		catalogFrom(t, a.beta, billing.CatalogSourceFile)
		_, err = a.betaRemote.Catalog().Apply(ctx, document)
		require.NoError(t, err)
		a.clock.advanceTo(cut.Add(time.Minute))
		store := internalengine.Graph(a.engine).Runtime.DB.EventStore()
		for _, api := range []*openrails.Client{a.alphaRemote, a.betaRemote} {
			mid := api.MerchantID()
			customer := customerOf(a.alice)
			require.NoError(t, api.Customers().Ensure(ctx, []billing.CustomerID{customer}))
			events := []billing.UsageEvent{
				{CustomerID: customer, EventType: "requests", Source: "critical", ID: "after", Timestamp: cut.Add(time.Microsecond)},
				{CustomerID: customer, EventType: "requests", Source: "critical", ID: "before", Timestamp: cut.Add(-time.Microsecond)},
				{CustomerID: customer, EventType: "requests", Source: "critical", ID: "at", Timestamp: cut},
			}
			require.Empty(t, createEvents(t, api, events...).Refused)
			var ids []uuid.UUID
			for _, event := range events {
				ids = append(ids, eventstore.EventID(mid, event.Source, event.ID))
			}
			stored, err := store.LookupUsageEvents(merchant.WithID(ctx, mid), ids)
			require.NoError(t, err)
			for i, id := range ids {
				at := events[i].Timestamp
				rates := collect(t, api.Catalog().ListPrices(ctx, billing.PriceListParams{ProductKey: "requests", Key: "rate", EffectiveAt: &at, Archived: ptr(false)}))
				require.Len(t, rates, 1)
				var version uuid.UUID
				require.NoError(t, a.pool.QueryRow(ctx, fmt.Sprintf("SELECT id FROM %s.prices WHERE merchant_id=$1 AND public_id=$2", pgx.Identifier{a.schema}.Sanitize()), mid.UUID(), rates[0].ID).Scan(&version))
				require.Len(t, stored[id].Charges, 1)
				require.Equal(t, version, stored[id].Charges[0].PriceID)
			}
			dollars(t, api, customer, 5_000_000, 0)
		}
		fleet := quietFleet(t, a.world)
		nextMonth(a.world)
		postDays(t, fleet)
		for _, api := range []*openrails.Client{a.alphaRemote, a.betaRemote} {
			invoices := periodUsageInvoices(t, api, customerOf(a.alice))
			require.Len(t, invoices, 1)
			require.Len(t, invoices[0].Lines, 2)
			for _, line := range invoices[0].Lines {
				require.NotNil(t, line.PriceID)
				rate, err := api.Catalog().GetPrice(ctx, *line.PriceID)
				require.NoError(t, err)
				if rate.EffectiveFrom == nil {
					require.Equal(t, first.Metered.Pricing.PerUnit.UnitAmount, line.Amount)
				} else {
					require.Equal(t, decUSD(4_000_000), line.Amount)
					sameInstant(t, cut, *rate.EffectiveFrom)
				}
			}
		}
		require.NotEqual(t, first.ID, second.ID)
	})
	t.Run("OR-J05-S50/date-patch-is-revisioned-and-protects-admitted-future-events", func(t *testing.T) {
		a := newAuthorityWorld(t)
		first, second, cut := dashboardSchedule(t, a)
		ctx, api := t.Context(), a.alphaRemote
		before := objectHistory(t, api, billing.LogObjectPrice, "requests:rate")
		end := cut.Add(-time.Minute)
		edited, err := api.Catalog().UpdatePrice(ctx, first.ID, billing.UpdatePriceParams{
			ExpectedRevision: &second.Revision, EffectiveUntil: catalog.Value(end),
		})
		require.NoError(t, err)
		sameInstant(t, end, *edited.EffectiveUntil)
		require.Greater(t, edited.Revision, second.Revision)
		history := objectHistory(t, api, billing.LogObjectPrice, "requests:rate")
		require.Len(t, history, len(before)+1)
		require.Contains(t, changeOf(t, history[0]).Fields, "schedule")
		_, err = api.Catalog().UpdatePrice(ctx, first.ID, billing.UpdatePriceParams{
			ExpectedRevision: &second.Revision, EffectiveUntil: catalog.Value(end),
		})
		require.Equal(t, http.StatusConflict, requireCode(t, err, billing.CodeRevisionMismatch).Status)
		customer := customerOf(a.alice)
		require.NoError(t, api.Customers().Ensure(ctx, []billing.CustomerID{customer}))
		at := a.clock.Now().Add(4 * time.Minute).UTC().Truncate(time.Microsecond)
		require.Empty(t, createEvents(t, api, billing.UsageEvent{CustomerID: customer, EventType: "requests", Source: "critical", ID: "within-skew", Timestamp: at}).Refused)
		_, err = api.Catalog().UpdatePrice(ctx, first.ID, billing.UpdatePriceParams{
			ExpectedRevision: &edited.Revision, EffectiveUntil: catalog.Value(at),
		})
		require.ErrorContains(t, err, "earliest safe effective time")
		got, err := api.Catalog().GetPrice(ctx, first.ID)
		require.NoError(t, err)
		sameInstant(t, end, *got.EffectiveUntil)
		require.Equal(t, edited.Revision, got.Revision)
	})
	t.Run("OR-J05-S51/invalid-windows-cannot-install-part-of-an-offer", func(t *testing.T) {
		a := newAuthorityWorld(t)
		_, _, cut := dashboardSchedule(t, a)
		ctx, api := t.Context(), a.alphaRemote
		catalogFrom(t, a.alpha, billing.CatalogSourceFile)
		document, err := invoke[*catalog.Application](ctx, api, "GetCatalogDocument")
		require.NoError(t, err)
		original, err := json.Marshal(document)
		require.NoError(t, err)
		for _, invalid := range []string{
			strings.Replace(string(original), `"effective_from":null,`, "", 1),
			strings.Replace(string(original), `"effective_from":"`+cut.Format(time.RFC3339Nano)+`"`, `"effective_from":null`, 1),
			strings.Replace(string(original), `"effective_until":null`, `"effective_until":"`+cut.Format(time.RFC3339Nano)+`"`, 1),
		} {
			status, _ := a.request(t, http.MethodPost, "/v1/catalog/apply", a.alphaKey.Secret, json.RawMessage(invalid))
			require.Equal(t, http.StatusBadRequest, status)
		}
		product := document.Products["requests"]
		rate := product.Prices["rate"]
		conflict := rate.Schedule[1]
		conflict.EffectiveFrom = catalog.Value(cut.Add(time.Minute))
		valid := conflict
		valid.EffectiveFrom = catalog.Value(cut.Add(-2 * time.Minute))
		valid.EffectiveUntil = catalog.Value(cut.Add(-time.Minute))
		// The first interval fits a gap in the existing offer. The next
		// overlaps, so the savepoint must also discard the first insertion.
		rate.Schedule[0].EffectiveUntil = catalog.Value(cut.Add(-3 * time.Minute))
		product.Prices["rate"] = rate
		_, err = api.Catalog().Apply(ctx, document)
		require.NoError(t, err)
		product.Prices["collision"] = catalog.ApplyPrice{Kind: catalog.PriceMetered, Schedule: []catalog.MeteredPriceInterval{valid, conflict}}
		receipt, err := api.Catalog().Apply(ctx, document)
		require.Error(t, err)
		require.Equal(t, []string{"price collision of requests"}, failed(receipt))
		require.Empty(t, collect(t, api.Catalog().ListPrices(ctx, billing.PriceListParams{ProductKey: "requests", Key: "collision"})))

		customer := customerOf(a.alice)
		require.NoError(t, api.Customers().Ensure(ctx, []billing.CustomerID{customer}))
		start, end := cut.Add(-time.Microsecond), cut.Add(time.Microsecond)
		_, err = api.Customers().CreatePriceOverride(ctx, customer, billing.CreateCustomerPriceOverrideParams{
			MeterKey: "requests", Currency: "USD", EffectiveFrom: start, EffectiveUntil: &end,
			Pricing: catalog.RatePrice{Model: catalog.ModelPerUnit, PerUnit: &catalog.PerUnitPrice{UnitAmount: "0.25"}},
		})
		require.NoError(t, err)
		a.clock.advanceTo(cut.Add(time.Minute))
		for _, use := range []struct {
			id    string
			at    time.Time
			total int64
		}{
			{"before-override", cut.Add(-4 * time.Minute), 1_000_000},
			{"during-override", cut, 1_250_000},
			{"after-override", end, 3_250_000},
		} {
			require.Empty(t, createEvents(t, api, billing.UsageEvent{CustomerID: customer, EventType: "requests", Source: "critical", ID: use.id, Timestamp: use.at}).Refused)
			dollars(t, api, customer, use.total, 0)
		}
	})
}

func scheduleWriteCounts(t *testing.T, w *world, id billing.MerchantID) [6]int64 {
	t.Helper()
	schema := pgx.Identifier{w.schema}.Sanitize()
	var counts [6]int64
	err := w.pool.QueryRow(t.Context(), fmt.Sprintf(`SELECT
		(SELECT count(*) FROM %[1]s.prices WHERE merchant_id=$1),
		(SELECT coalesce(sum(edits),0) FROM %[1]s.prices WHERE merchant_id=$1),
		(SELECT catalog_revision FROM %[1]s.merchants WHERE id=$1),
		(SELECT count(*) FROM %[1]s.merchant_config_changes WHERE merchant_id=$1),
		(SELECT count(*) FROM %[1]s.usage_price_reactivations WHERE merchant_id=$1),
		(SELECT count(*) FROM %[1]s.destructive_actions WHERE merchant_id=$1)
	`, schema), id.UUID()).Scan(&counts[0], &counts[1], &counts[2], &counts[3], &counts[4], &counts[5])
	require.NoError(t, err)
	return counts
}

func dashboardSchedule(t *testing.T, a *authorityWorld) (*billing.Price, *billing.Price, time.Time) {
	t.Helper()
	ctx, api := t.Context(), a.alphaRemote
	_, err := invoke[*billing.Meter](ctx, api, "SetMeter", "requests", billing.SetMeterParams{Aggregation: catalog.AggregationCount})
	require.NoError(t, err)
	product, err := api.Catalog().CreateProduct(ctx, billing.CreateProductParams{Key: "requests", DisplayName: "Requests"})
	require.NoError(t, err)
	req := billing.CreatePriceParams{ProductID: product.ID, Key: "rate", Kind: catalog.PriceMetered, Currency: "USD",
		Metered: &catalog.MeteredPrice{Meter: "requests", MeteredTerms: catalog.MeteredTerms{
			Pricing: catalog.RatePrice{Model: catalog.ModelPerUnit, PerUnit: &catalog.PerUnitPrice{UnitAmount: "1"}},
		}}}
	first, err := api.Catalog().CreatePrice(ctx, req)
	require.NoError(t, err)
	cut := a.clock.Now().Add(time.Hour).UTC().Truncate(time.Microsecond)
	req.EffectiveFrom = &cut
	req.Metered.Pricing.PerUnit.UnitAmount = "2"
	second, err := api.Catalog().CreatePrice(ctx, req)
	require.NoError(t, err)
	return first, second, cut
}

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
		headers := map[string]string{"Idempotency-Key": "partial-catalog"}
		status, raw := a.request(t, http.MethodPost, "/v1/catalog/apply", a.alphaKey.Secret, document, headers)
		require.Equal(t, http.StatusUnprocessableEntity, status, string(raw))
		var first struct{ Error billing.ErrorDetails }
		require.NoError(t, json.Unmarshal(raw, &first))
		require.Equal(t, billing.CodeCatalogApplyFailed, first.Error.Code)
		receipt := first.Error.CatalogReceipt
		require.NotNil(t, receipt, "the receipt comes with the error")
		require.ElementsMatch(t, []string{"price monthly of plus", "price legacy of coins"}, failed(receipt))
		for _, f := range receipt.Failed {
			require.NotEmpty(t, f.Message)
		}
		require.ElementsMatch(t, []string{"product basic", "price monthly of basic", "product plus", "product coins"}, changed(receipt))
		require.False(t, priceByKey(t, a.alphaRemote, "basic", "monthly").Archived)
		require.Empty(t, collect(t, a.alphaRemote.Catalog().ListPrices(ctx, billing.PriceListParams{ProductKey: "plus"})))
		require.Empty(t, collect(t, a.alphaRemote.Catalog().ListPrices(ctx, billing.PriceListParams{ProductKey: "coins"})))

		status, raw = a.request(t, http.MethodPost, "/v1/catalog/apply", a.alphaKey.Secret, document, headers)
		require.Equal(t, http.StatusUnprocessableEntity, status, string(raw))
		var replay struct{ Error billing.ErrorDetails }
		require.NoError(t, json.Unmarshal(raw, &replay))
		require.Equal(t, billing.CodeCatalogApplyFailed, replay.Error.Code)
		same(t, receipt, replay.Error.CatalogReceipt)

		again, err := a.alphaRemote.Catalog().Apply(ctx, document)
		failure := requireCode(t, err, billing.CodeCatalogApplyFailed)
		same(t, again, failure.CatalogReceipt)
		require.Empty(t, again.Changes)
		require.ElementsMatch(t, []string{"price monthly of plus", "price legacy of coins"}, failed(again))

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
		_, refusal := catalogDocumentRead(t, a)
		require.Empty(t, refusal, "a document within the caps applies back as one file")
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
		_, refusal = catalogDocumentRead(t, a)
		require.Contains(t, refusal, `product "essay"`, "the read says why it cannot be applied back as one file")
	})

	t.Run("OR-J05-S53/a-catalog-at-a-documents-cap-applies-back-and-one-past-it-says-why-it-cannot", func(t *testing.T) {
		a := newAuthorityWorld(t)
		ctx := t.Context()
		catalogFrom(t, a.alpha, billing.CatalogSourceFile)
		// A mixed catalog: default entitlements, a meter and its allowance,
		// fields declared at their defaults, a credit grant in the
		// merchant's unit, and posts filling it to exactly the item cap.
		document := catalogFile(t, `schema_version: 1
default_entitlements: [member]
meters:
  calls: {event_type: call, aggregation: count}
allowances:
  daily:
    amount: "100"
    meter: calls
    usage_period: {interval: "1 day"}
products:
  plan:
    display_name: Plan
    description: ""
    archived: false
    entitlements: [plan]
    prices:
      monthly: {kind: fixed, archived: false, fixed: {amount: 9.99 USD, billing_interval: 1 month}}
  pack:
    display_name: Pack
    credit_grant: {amount: 100 CREDITS}
    prices:
      buy: {kind: fixed, fixed: {amount: 10 USD}}
`)
		// Seven items so far: the list, the meter, the allowance, two
		// products and their two prices.
		for i := range catalog.MaxApplicationItems - 7 {
			document.Products[fmt.Sprintf("post-%04d", i)] = catalog.ApplyProduct{DisplayName: catalog.Value(fmt.Sprintf("Post %d", i))}
		}
		require.NoError(t, document.Validate(), "exactly at the cap")
		receipt, err := a.alphaRemote.Catalog().Apply(ctx, document)
		require.NoError(t, err)
		require.Empty(t, receipt.Failed)

		// Read back, it is a file that applies as one, changing nothing.
		raw, refusal := catalogDocumentRead(t, a)
		require.Empty(t, refusal)
		require.Contains(t, string(raw), `"amount":"100 CREDITS"`)
		exported, err := catalog.ParseApplicationJSON(raw)
		require.NoError(t, err)
		require.Equal(t, catalog.Value([]string{"member"}), exported.DefaultEntitlements)
		require.Contains(t, exported.Meters, "calls")
		require.Contains(t, exported.Allowances, "daily")
		back, err := a.alphaRemote.Catalog().Apply(ctx, exported)
		require.NoError(t, err)
		require.Empty(t, back.Changes, "the read document applies back unchanged")
		require.Empty(t, back.Failed)

		// The dashboard adds one product: the catalog is one item past the
		// cap. It still reads whole, and says it cannot be applied back as
		// one file.
		catalogFrom(t, a.alpha, billing.CatalogSourceDashboard)
		_, err = invoke[*billing.Product](ctx, a.alphaRemote, "CreateProduct", billing.CreateProductParams{Key: "extra", DisplayName: "Extra"})
		require.NoError(t, err)
		raw, refusal = catalogDocumentRead(t, a)
		const tooLarge = "catalog application exceeds the cap of 2000 items one file may hold: the catalog it describes is too large to apply back as one file"
		require.Equal(t, tooLarge, refusal)
		var whole catalog.Application
		require.NoError(t, json.Unmarshal(raw, &whole))
		require.Len(t, whole.Products, len(document.Products)+1)

		// Back to a file, the operator's apply of that read refuses it whole,
		// naming the cap, and applies nothing.
		catalogFrom(t, a.alpha, billing.CatalogSourceFile)
		file := filepath.Join(t.TempDir(), "catalog.json")
		require.NoError(t, os.WriteFile(file, raw, 0o600))
		out, err := hostCLICommand(t, a.world, nil, "catalog", "apply", file, "--merchant", "alpha:test").CombinedOutput()
		require.Error(t, err, string(out))
		require.Contains(t, string(out), tooLarge)
		require.False(t, productByKey(t, a.alphaRemote, "extra").Archived, "nothing applied")
	})

	t.Run("OR-J05-S54/without-the-event-store-the-read-keeps-meters-and-allowances-and-applies-back", func(t *testing.T) {
		a := newAuthorityWorld(t, withoutEventStore)
		ctx := t.Context()
		catalogFrom(t, a.alpha, billing.CatalogSourceFile)
		receipt, err := a.alphaRemote.Catalog().Apply(ctx, catalogFile(t, `schema_version: 1
meters:
  tokens: {event_type: chat, value_property: tokens, aggregation: sum}
allowances:
  daily:
    amount: "0"
    levels: [{entitlement: basic, amount: "100"}]
    meter: tokens
    usage_period: {interval: "1 day"}
products:
  basic:
    display_name: Basic
    entitlements: [basic]
    prices:
      monthly: {kind: fixed, fixed: {amount: 5 USD, billing_interval: 1 month}}
`))
		require.NoError(t, err)
		require.Empty(t, receipt.Failed)

		// The usage definitions stay in the read, which applies back as one
		// file and changes nothing.
		raw, refusal := catalogDocumentRead(t, a)
		require.Empty(t, refusal)
		exported, err := catalog.ParseApplicationJSON(raw)
		require.NoError(t, err)
		require.Contains(t, exported.Meters, "tokens")
		require.Contains(t, exported.Allowances, "daily")
		back, err := a.alphaRemote.Catalog().Apply(ctx, exported)
		require.NoError(t, err)
		require.Empty(t, back.Changes)
		require.Empty(t, back.Failed)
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
		active := func(at time.Time) string {
			t.Helper()
			prices := collect(t, a.alphaRemote.Catalog().ListPrices(ctx, billing.PriceListParams{
				ProductKey: "api", EffectiveAt: &at, Archived: ptr(false),
			}))
			require.Len(t, prices, 1)
			return prices[0].Key
		}
		_, err := a.alphaRemote.Catalog().Apply(ctx, file(metered("standard", "1", false)))
		require.NoError(t, err)
		require.Equal(t, "standard", active(a.clock.Now()))

		// The omitted key ends where the new key starts, even when the new key
		// sorts first.
		cut := a.clock.Now().Add(5 * time.Minute).UTC().Truncate(time.Microsecond).Add(time.Microsecond)
		next := file(metered("discounted", "2", false))
		product := next.Products["api"]
		discounted := product.Prices["discounted"]
		product.Prices["discounted"] = catalog.ApplyPrice{Kind: catalog.PriceMetered, Schedule: []catalog.MeteredPriceInterval{{
			EffectiveFrom: catalog.Value(cut), EffectiveUntil: catalog.Null[time.Time](),
			Currency: discounted.Currency, Metered: discounted.Metered,
		}}}
		moved, err := a.alphaRemote.Catalog().Apply(ctx, next)
		require.NoError(t, err)
		require.Empty(t, moved.Failed)
		require.Equal(t, "standard", active(cut.Add(-time.Microsecond)))
		require.Equal(t, "discounted", active(cut))

		// A legacy archive also withdraws prospectively. Restore standard with
		// a new interval, keeping the terms already used before the first cut.
		a.clock.advanceTo(cut)
		resume := cut.Add(5*time.Minute + time.Microsecond)
		current, err := a.alphaRemote.Catalog().GetDocument(ctx)
		require.NoError(t, err)
		declared := file(metered("discounted", "2", true))
		standard := current.Products["api"].Prices["standard"]
		again := standard.Schedule[0]
		again.EffectiveFrom, again.EffectiveUntil = catalog.Value(resume), catalog.Null[time.Time]()
		standard.Schedule = append(standard.Schedule, again)
		declared.Products["api"].Prices["standard"] = standard
		back, err := a.alphaRemote.Catalog().Apply(ctx, declared)
		require.NoError(t, err)
		require.Empty(t, back.Failed)
		require.Equal(t, "discounted", active(resume.Add(-time.Microsecond)))
		require.Equal(t, "standard", active(resume))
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
