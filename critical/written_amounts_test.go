//go:build integration

package critical_test

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
)

// A catalog document writes every amount in major units with its currency
// ("0.001 USD"); OpenRails keeps native units. The integer form is refused
// with the written amount it means, and an amount in another currency than
// its price's is refused.
func TestWrittenAmounts(t *testing.T) {
	t.Run("OR-J05-S37/a-rate-card-of-0.001-usd-a-call-bills-exactly", writtenRateBills)
	t.Run("OR-J05-S38/the-integer-form-of-an-amount-is-refused-with-the-written-amount-it-means", integerAmountRefused)
	t.Run("OR-J05-S39/an-amount-in-another-currency-than-its-price-is-refused", foreignAmountRefused)
	t.Run("OR-J48-S21/a-merchant-units-amounts-are-written-in-whole-units-and-stored-at-its-scale", writtenUnitAmounts)
}

// callsCatalog prices each call at 0.001 USD.
const callsCatalog = `schema_version: 1
meters:
  calls: {event_type: call, aggregation: count}
products:
  api:
    display_name: API
    prices:
      calls: {kind: metered, currency: USD, metered: {meter: calls, pricing: {model: per_unit, per_unit: {unit_amount: 0.001 USD}}}}
`

// Seven calls at 0.001 USD bill 0.007 USD: 7,000 native units.
func writtenRateBills(t *testing.T) {
	w := newWorld(t, calendarMonthsAtMonthEnd)
	receipt, err := declare(t, w.alpha, catalogFile(t, callsCatalog))
	require.NoError(t, err)
	require.Empty(t, receipt.Failed)
	price := priceByKey(t, w.alpha, "api", "calls")
	require.EqualValues(t, 1_000, price.Metered.Pricing.PerUnit.UnitAmount, "0.001 USD is 1,000 native units")
	customer := billing.CustomerID(uuid.New())
	fund(t, w.alpha, customer, "funded-calls", 10_000)
	month, _ := monthOf(w.clock.Now())
	calls := make([]billing.UsageItem, 7)
	for i := range calls {
		calls[i] = billing.UsageItem{CustomerID: customer, Invoker: customer.String(), InvokerType: billing.InvokerTypeCustomer, Currency: "USD", EventType: "call",
			Source: "critical", SourceID: uuid.NewString()}
	}
	settleUsage(t, w.alpha, newStream(), numbered(1, calls...)...)

	fleet := startFleet(t, w)
	nextDay(w)
	postDays(t, fleet)
	invoices := periodUsageInvoices(t, w.alpha, customer)
	require.Len(t, invoices, 1)
	same(t, []meteredLine{{meter: "calls", price: price.ID, period: month, quantity: 7, amount: 7_000}}, meteredLines(t, invoices[0]))

	// The live catalog reads back written, and applies back unchanged.
	document, err := invoke[*catalog.Application](t.Context(), w.alpha, "GetCatalogDocument")
	require.NoError(t, err)
	raw, err := json.Marshal(document)
	require.NoError(t, err)
	require.Contains(t, string(raw), `"unit_amount":"0.001 USD"`)
	again, err := declare(t, w.alpha, document)
	require.NoError(t, err)
	require.Empty(t, again.Changes, "the written catalog applies back unchanged")
}

// applyRaw posts a JSON catalog document as a merchant's file.
func applyRaw(t *testing.T, a *authorityWorld, document string) (int, string) {
	t.Helper()
	catalogFrom(t, a.alpha, billing.CatalogSourceFile)
	status, raw := a.request(t, http.MethodPost, "/v1/catalog/apply", a.alphaKey.Secret, json.RawMessage(document))
	return status, string(raw)
}

// unit_amount "1000", what a price's native units once read, is refused
// naming "0.001 USD"; so are a fixed price's unit_amount and a credit
// grant's integer amount beside a currency.
func integerAmountRefused(t *testing.T) {
	a := newAuthorityWorld(t)
	for document, hint := range map[string]string{
		`{"schema_version":1,"meters":{"calls":{"event_type":"call","aggregation":"count"}},"products":{"api":{"display_name":"API","prices":{"calls":{"kind":"metered","currency":"USD","metered":{"meter":"calls","pricing":{"model":"per_unit","per_unit":{"unit_amount":"1000"}}}}}}}}`: `unit_amount \"1000\" needs a currency: write \"0.001 USD\"`,
		`{"schema_version":1,"products":{"plan":{"display_name":"Plan","prices":{"monthly":{"kind":"fixed","currency":"USD","fixed":{"unit_amount":"9990000","billing_interval":"1 month"}}}}}}`:                                                                                            `unit_amount \"9990000\" needs a currency: write \"9.99 USD\"`,
		`{"schema_version":1,"products":{"pack":{"display_name":"Pack","credit_grant":{"currency":"USD","amount":"25000000"},"prices":{"buy":{"kind":"fixed","fixed":{"amount":"25 USD"}}}}}}`:                                                                                              `credit_grant.amount \"25000000\" needs a currency: write \"25 USD\"`,
	} {
		status, raw := applyRaw(t, a, document)
		require.Equal(t, http.StatusBadRequest, status, raw)
		require.Contains(t, raw, hint)
	}
	products, err := invoke[*billing.ListPage[billing.Product]](t.Context(), a.alpha, "ListProducts", billing.ProductListParams{Keys: []string{"api", "plan", "pack"}})
	require.NoError(t, err)
	require.Empty(t, products.Items, "nothing applied")
}

// A USD price's rate card in EUR, and a credit grant naming another currency
// than its amount's, are refused.
func foreignAmountRefused(t *testing.T) {
	a := newAuthorityWorld(t)
	for document, refusal := range map[string]string{
		`{"schema_version":1,"meters":{"calls":{"event_type":"call","aggregation":"count"}},"products":{"api":{"display_name":"API","prices":{"calls":{"kind":"metered","currency":"USD","metered":{"meter":"calls","pricing":{"model":"per_unit","per_unit":{"unit_amount":"0.001 EUR"}}}}}}}}`: `unit_amount \"0.001 EUR\" is in EUR, but its price is in USD`,
		`{"schema_version":1,"products":{"plan":{"display_name":"Plan","prices":{"monthly":{"kind":"fixed","currency":"EUR","fixed":{"amount":"9.99 USD","billing_interval":"1 month"}}}}}}`:                                                                                                     `amount \"9.99 USD\" is in USD, but its price is in EUR`,
	} {
		status, raw := applyRaw(t, a, document)
		require.Equal(t, http.StatusBadRequest, status, raw)
		require.Contains(t, raw, refusal)
	}
}

// CREDITS counts two decimal places. A rate card of 0.5 CREDITS a call is
// stored as 50 and reads back written; 0.005 CREDITS, past its scale, is
// refused.
func writtenUnitAmounts(t *testing.T) {
	w := newWorld(t, func(w *world) {
		m := cfgMerchant(w.cfg, "alpha")
		m.Currencies = []billing.MerchantCurrency{{Code: "CREDITS", Name: "Credits", Scale: 2}}
		setCfgMerchant(&w.cfg, "alpha", m)
	})
	unitCatalog := func(amount string) *catalog.Application {
		return catalogFile(t, `schema_version: 1
meters:
  calls: {event_type: call, aggregation: count}
products:
  api:
    display_name: API
    prices:
      calls: {kind: metered, currency: CREDITS, metered: {meter: calls, pricing: {model: per_unit, per_unit: {unit_amount: `+amount+`}}}}
`)
	}
	receipt, err := declare(t, w.alpha, unitCatalog("0.5 CREDITS"))
	require.NoError(t, err)
	require.Empty(t, receipt.Failed)
	require.EqualValues(t, 50, priceByKey(t, w.alpha, "api", "calls").Metered.Pricing.PerUnit.UnitAmount, "0.5 at two decimal places")
	document, err := invoke[*catalog.Application](t.Context(), w.alpha, "GetCatalogDocument")
	require.NoError(t, err)
	raw, err := json.Marshal(document)
	require.NoError(t, err)
	require.Contains(t, string(raw), `"unit_amount":"0.5 CREDITS"`)

	_, err = declare(t, w.alpha, unitCatalog("0.005 CREDITS"))
	require.ErrorContains(t, err, "CREDITS counts 2 decimal places")
}
