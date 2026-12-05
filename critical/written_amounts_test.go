//go:build integration

package critical_test

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails"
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
	t.Run("OR-J48-S26/a-merchant-units-amounts-are-written-in-whole-units-and-stored-at-its-scale", writtenUnitAmounts)
	t.Run("OR-J48-S22/a-credit-grant-counts-the-merchants-unit-or-a-currency-each-at-its-scale", creditGrantInUnit)
	t.Run("OR-J48-S23/catalog-staff-read-the-merchants-units-without-its-configuration", catalogStaffReadUnits)
	t.Run("OR-J05-S43/the-wire-answers-decimals-while-the-database-and-the-log-keep-native-units", wireDecimalsStoreNative)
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
	require.Equal(t, decUSD(1_000), price.Metered.Pricing.PerUnit.UnitAmount, "0.001 USD is 1,000 native units")
	customer := billing.CustomerID(uuid.New())
	fund(t, w.alpha, customer, "funded-calls", 10_000)
	month, _ := monthOf(w.clock.Now())
	calls := make([]billing.UsageEvent, 7)
	for i := range calls {
		calls[i] = billing.UsageEvent{CustomerID: customer, Invoker: customer.String(), Currency: "USD", EventType: "call",
			Source: "critical", ID: uuid.NewString()}
	}
	settleUsage(t, w.alpha, newStream(), calls...)

	fleet := quietFleet(t, w)
	nextDay(w)
	postDays(t, fleet)
	invoices := periodUsageInvoices(t, w.alpha, customer)
	require.Len(t, invoices, 1)
	same(t, []meteredLine{{meter: "calls", price: price.ID, period: month, quantity: qty("7"), amount: 7_000}}, meteredLines(t, invoices[0]))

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

// A rate of 0.001 USD and a pack of 25.5 USD answer as decimals and are held
// in native units, as before decimals reached the wire: the price's row
// holds 1000, the product's 25500000. A low balance's fact is logged in
// native units and listed as a decimal.
func wireDecimalsStoreNative(t *testing.T) {
	w := newWorld(t, lowAt600)
	receipt, err := declare(t, w.alpha, catalogFile(t, callsCatalog))
	require.NoError(t, err)
	require.Empty(t, receipt.Failed)
	price := priceByKey(t, w.alpha, "api", "calls")
	require.Equal(t, catalog.Decimal("0.001"), price.Metered.Pricing.PerUnit.UnitAmount)
	var stored string
	require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT metered_terms -> 'pricing' -> 'per_unit' ->> 'unit_amount' FROM "+pgx.Identifier{w.schema, "prices"}.Sanitize()+
		" WHERE merchant_id = $1 AND public_id = $2", w.alpha.MerchantID().UUID(), price.ID.String()).Scan(&stored))
	require.Equal(t, "1000", stored, "the row holds native units")

	pack, err := invoke[*billing.Product](t.Context(), w.alpha, "CreateProduct", billing.CreateProductParams{Key: "usd-pack", DisplayName: "USD pack",
		CreditGrant: &catalog.CreditGrantSpec{Currency: "USD", Amount: ptr(catalog.Decimal("25.50"))}})
	require.NoError(t, err)
	require.Equal(t, catalog.Decimal("25.5"), *pack.CreditGrant.Amount, "answered canonical")
	require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT credit_grant ->> 'amount' FROM "+pgx.Identifier{w.schema, "products"}.Sanitize()+
		" WHERE merchant_id = $1 AND key = 'usd-pack'", w.alpha.MerchantID().UUID()).Scan(&stored))
	require.Equal(t, "25500000", stored)

	meterForCapture(t, w)
	customer, _ := fundForBalance(t, w, 1000, nil)
	spend(t, w.alpha, customer, "to-the-line", 400)
	low := balanceFacts(t, w, customer, "balance.low")
	require.Len(t, low, 1)
	require.Equal(t, "600", low[0]["available_amount"], "the log holds native units")
	page, err := invoke[*billing.EventPage](t.Context(), w.alpha, "ListEvents", billing.EventListParams{Types: []string{"balance.low"}, Limit: 10})
	require.NoError(t, err)
	require.Len(t, page.Data, 1)
	var listed billing.BalanceHostEvent
	require.NoError(t, json.Unmarshal(page.Data[0].Data, &listed))
	require.Equal(t, [2]catalog.Decimal{decCredits(600), decCredits(600)}, [2]catalog.Decimal{listed.AvailableAmount, listed.LowBalanceAmount}, "and lists decimals")
}

// applyRaw posts a JSON catalog document as a merchant's file.
func applyRaw(t *testing.T, a *authorityWorld, document string) (int, string) {
	t.Helper()
	catalogFrom(t, a.alpha, billing.CatalogSourceFile)
	status, raw := a.request(t, http.MethodPost, "/v1/catalog/apply", a.alphaKey.Secret, json.RawMessage(document))
	return status, string(raw)
}

// unit_amount "1000", what a price's native units once read, is refused
// naming "0.001 USD", a fixed price's unit_amount naming "9.99 USD", and a
// credit grant's naming "25 USD".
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

// A USD price's rate card in EUR and a fixed amount in another currency than
// its price's are refused.
func foreignAmountRefused(t *testing.T) {
	a := newAuthorityWorld(t)
	for _, tc := range []struct {
		document string
		refusal  string
	}{
		{
			document: `{"schema_version":1,"meters":{"calls":{"event_type":"call","aggregation":"count"}},"products":{"api":{"display_name":"API","prices":{"calls":{"kind":"metered","currency":"USD","metered":{"meter":"calls","pricing":{"model":"per_unit","per_unit":{"unit_amount":"0.001 EUR"}}}}}}}}`,
			refusal:  `unit_amount \"0.001 EUR\" is in EUR, but its price is in USD`,
		},
		{
			document: `{"schema_version":1,"products":{"plan":{"display_name":"Plan","prices":{"monthly":{"kind":"fixed","currency":"EUR","fixed":{"amount":"9.99 USD","billing_interval":"1 month"}}}}}}`,
			refusal:  `amount \"9.99 USD\" is in USD, but its price is in EUR`,
		},
	} {
		status, raw := applyRaw(t, a, tc.document)
		require.Equal(t, http.StatusBadRequest, status, raw)
		require.Contains(t, raw, tc.refusal)
	}
}

// CREDITS counts two decimal places. A rate card of 0.5 CREDITS a call is
// stored as 50, reads back written and applies back unchanged; 0.005
// CREDITS, past its scale, is refused.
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
	require.Equal(t, decCredits(50), priceByKey(t, w.alpha, "api", "calls").Metered.Pricing.PerUnit.UnitAmount, "0.5 at two decimal places")
	document, err := invoke[*catalog.Application](t.Context(), w.alpha, "GetCatalogDocument")
	require.NoError(t, err)
	raw, err := json.Marshal(document)
	require.NoError(t, err)
	require.Contains(t, string(raw), `"unit_amount":"0.5 CREDITS"`)

	again, err := declare(t, w.alpha, document)
	require.NoError(t, err)
	require.Empty(t, again.Changes, "the written unit catalog applies back unchanged")

	_, err = declare(t, w.alpha, unitCatalog("0.005 CREDITS"))
	require.ErrorContains(t, err, `decimal "0.005" has more than 2 decimal places`)
}

// A pack of 100 CREDITS for 10 USD is stored at the unit's two places and
// reads back written, as a pack of 25 USD credit is at the dollar's six; a
// unit price on a grant that is not from_payment is refused.
func creditGrantInUnit(t *testing.T) {
	// Writes full: the top-up is sold at the end.
	a := newAuthorityWorld(t, fullWrites, func(w *world) {
		m := cfgMerchant(w.cfg, "alpha")
		m.Currencies = []billing.MerchantCurrency{{Code: "CREDITS", Name: "Credits", Scale: 2}}
		setCfgMerchant(&w.cfg, "alpha", m)
	})
	w := a.world
	receipt, err := declare(t, w.alpha, catalogFile(t, `schema_version: 1
products:
  pack:
    display_name: Pack
    credit_grant: {amount: 100 CREDITS}
    prices:
      buy: {kind: fixed, fixed: {amount: 10 USD}}
`))
	require.NoError(t, err)
	require.Empty(t, receipt.Failed)
	pack := productByKey(t, w.alpha, "pack")
	require.EqualValues(t, "CREDITS", pack.CreditGrant.Currency)
	require.Equal(t, decCredits(10_000), *pack.CreditGrant.Amount, "100 at two decimal places")
	document, err := invoke[*catalog.Application](t.Context(), w.alpha, "GetCatalogDocument")
	require.NoError(t, err)
	raw, err := json.Marshal(document.Products["pack"])
	require.NoError(t, err)
	require.Contains(t, string(raw), `"credit_grant":{"amount":"100 CREDITS"`)

	receipt, err = declare(t, w.alpha, catalogFile(t, `schema_version: 1
products:
  usd-pack:
    display_name: USD pack
    credit_grant: {amount: 25 USD}
    prices:
      buy: {kind: fixed, fixed: {amount: 20 USD}}
`))
	require.NoError(t, err)
	require.Empty(t, receipt.Failed)
	usdPack := productByKey(t, w.alpha, "usd-pack")
	require.EqualValues(t, "USD", usdPack.CreditGrant.Currency)
	require.Equal(t, money("25 USD"), *usdPack.CreditGrant.Amount)
	document, err = invoke[*catalog.Application](t.Context(), w.alpha, "GetCatalogDocument")
	require.NoError(t, err)
	raw, err = json.Marshal(document.Products["usd-pack"])
	require.NoError(t, err)
	require.Contains(t, string(raw), `"credit_grant":{"amount":"25 USD"`)
	_, err = catalog.ParseApplicationYAML([]byte("schema_version: 1\nproducts:\n  priced: {display_name: P, credit_grant: {amount: 5 CREDITS, unit_price: 1 USD}}\n"))
	require.ErrorContains(t, err, `credit_grant.unit_price: only a from_payment grant takes one`)

	// A top-up of the unit applies and is sold: it grants what was paid
	// divided by its unit price (OR-J22-S306).
	receipt, err = declare(t, w.alpha, catalogFile(t, `schema_version: 1
products:
  top-up:
    display_name: Top up
    credit_grant: {currency: CREDITS, from_payment: true, unit_price: 1 USD}
    prices:
      buy: {kind: fixed, fixed: {amount: 10 USD}}
`))
	require.NoError(t, err)
	require.Empty(t, receipt.Failed)
	stored := productByKey(t, w.alpha, "top-up").CreditGrant
	require.Equal(t, &catalog.UnitPrice{Amount: decUSD(1_000_000), Currency: "USD"}, stored.UnitPrice, "the unit's price is stored")
	_, err = w.alpha.Invoices().Create(t.Context(), billing.CreateInvoiceParams{CustomerID: billing.CustomerID(uuid.New()),
		Lines: []billing.LineParams{{PriceID: priceByKey(t, w.alpha, "top-up", "buy").ID}}}, openrails.WithIdempotencyKey("top-up"))
	require.NoError(t, err)
}

// Staff who read the catalog and not the merchant's configuration read its
// units, which its prices count, and nothing else of it.
func catalogStaffReadUnits(t *testing.T) {
	a := newAuthorityWorld(t, func(w *world) {
		m := cfgMerchant(w.cfg, "alpha")
		m.Currencies = []billing.MerchantCurrency{{Code: "CREDITS", Name: "Credits", Scale: 2}, {Code: "GOLD", Name: "Gold coins", Symbol: "G"}}
		setCfgMerchant(&w.cfg, "alpha", m)
	})
	staff := consoleStaff(t, a, "catalog-reader", billing.MerchantCatalogRead)
	status, raw := a.request(t, http.MethodGet, "/v1/units", staff, nil)
	require.Equal(t, http.StatusOK, status, string(raw))
	var units billing.ListPage[billing.MerchantCurrency]
	require.NoError(t, json.Unmarshal(raw, &units))
	require.Len(t, units.Items, 2)
	declared := map[catalog.Currency]billing.MerchantCurrency{}
	for _, u := range units.Items {
		declared[u.Code] = u
	}
	require.Equal(t, "Credits", declared["CREDITS"].Name)
	require.Equal(t, 2, declared["CREDITS"].Scale)
	require.Equal(t, "Gold coins", declared["GOLD"].Name)
	require.Equal(t, "G", declared["GOLD"].Symbol)
	require.Zero(t, declared["GOLD"].Scale)
	status, raw = a.request(t, http.MethodGet, "/v1/configuration", staff, nil)
	require.Equal(t, http.StatusForbidden, status, string(raw))
}
