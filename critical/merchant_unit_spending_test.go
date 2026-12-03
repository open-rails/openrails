//go:build integration

package critical_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/db/gen"
	moneybalance "github.com/open-rails/openrails/internal/modules/money/balance"
	"github.com/open-rails/openrails/internal/servicelog"
	"github.com/open-rails/openrails/internal/stripemock"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/stretchr/testify/require"
)

// A merchant's own units are bought with money at each pack's own rate, given
// as plan allowances and gifts, and spent on usage and on products priced in
// them; every lot keeps its units, what was paid and in what currency.
func TestMerchantUnits(t *testing.T) {
	t.Run("OR-J48-S01/packs-buy-units-at-their-own-rates", unitPacks)
	t.Run("OR-J48-S02/the-same-units-bought-in-another-currency", unitPackInEUR)
	t.Run("OR-J48-S03/a-plan-allowance-and-a-gift-give-units", unitAllowanceAndGift)
	t.Run("OR-J48-S04/a-unit-priced-product-is-paid-from-the-balance", unitPricedProduct)
	t.Run("OR-J48-S05/usage-priced-in-units-draws-lots-soonest-expiry-first", unitUsage)
	t.Run("OR-J48-S06/an-unspent-pack-expires-in-its-unit", unitExpiry)
	t.Run("OR-J48-S07/a-refund-claws-back-its-lots-units-first", unitRefundByLot)
	t.Run("OR-J48-S08/a-gate-decides-on-the-unit-balance-and-an-overrun-is-forgiven-usage", unitOverrun)
	t.Run("OR-J48-S09/a-packs-reversals-take-what-they-took-as-they-settled", unitReversalsAsSettled)
	t.Run("OR-J48-S10/a-period-whose-price-falls-takes-back-forgiveness-first", unitPriceFalls)
	t.Run("OR-J48-S11/a-usage-sync-takes-usage-in-a-declared-unit-only", unitLeaseUsage)
	t.Run("OR-J48-S12/the-first-balance-in-a-unit-takes-the-units-lock", unitFirstBalance)
	t.Run("OR-J48-S13/a-unit-priced-invoices-revenue-is-its-lots-money-per-currency", unitInvoiceRevenue)
	t.Run("OR-J48-S14/a-packs-chargeback-takes-its-spent-units-money-as-contra-and-the-line-keeps-its-revenue", unitPackChargeback)
	t.Run("OR-J48-S15/a-line-paid-with-given-units-books-no-revenue", unitGiftInvoice)
	t.Run("OR-J48-S16/a-unit-lines-revenue-is-its-spends-lot-money-and-a-packs-chargeback-takes-the-consumed-share-as-contra", unitLineReleases)
	t.Run("OR-J48-S17/a-packs-refund-at-the-provider-takes-its-spent-units-money-as-refunds", unitPackRefund)
	t.Run("OR-J48-S18/a-packs-chargeback-takes-what-its-usage-and-lines-earned-as-contra", unitChargebackSplit)
	t.Run("OR-J48-S19/a-chargeback-of-one-currencys-pack-is-contra-in-that-currency-alone", unitChargebackOneCurrency)
}

// unitPaymentWorld declares GOLD and CREDITS on alpha, whose card PSP is
// Stripe; back starts the clock that long ago, so a test can advance it.
func unitPaymentWorld(t *testing.T, back time.Duration, configure ...func(*billing.MerchantDeclaration)) (*unitShop, *providerLedger) {
	t.Helper()
	a, p := newPaymentWorld(t, func(w *world) {
		w.clock.Advance(-back)
		alpha := cfgMerchant(w.cfg, "alpha")
		alpha.Currencies = []billing.MerchantCurrency{goldUnit, creditsUnit}
		for _, change := range configure {
			change(&alpha)
		}
		setCfgMerchant(&w.cfg, "alpha", alpha)
	})
	return &unitShop{a: a, p: p, alice: billing.CustomerID(uuid.MustParse(a.alice.ID))}, p
}

type unitShop struct {
	a     *authorityWorld
	p     *providerLedger
	alice billing.CustomerID
}

type unitPrice struct {
	key      string
	amount   int64
	currency catalog.Currency
}

// pack is a product granting units of unit for each of prices.
func (s *unitShop) pack(t *testing.T, key string, unit catalog.Currency, units int64, days int, prices ...unitPrice) map[string]billing.PriceID {
	t.Helper()
	product, err := invoke[*billing.Product](t.Context(), s.a.alpha, "CreateProduct", billing.CreateProductParams{Key: key, DisplayName: key, Ownership: catalog.OwnershipConsumable,
		CreditGrant: &catalog.CreditGrantSpec{Currency: unit, Amount: ptr(units), ExpiresAfterDays: ptr(days)}})
	require.NoError(t, err)
	out := map[string]billing.PriceID{}
	for _, p := range prices {
		price, err := invoke[*billing.Price](t.Context(), s.a.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: product.ID, Key: p.key, Currency: p.currency, Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: p.amount}})
		require.NoError(t, err)
		out[p.key] = price.ID
	}
	return out
}

// item is a product with keys, priced in a unit.
func (s *unitShop) item(t *testing.T, key string, ownership catalog.Ownership, amount int64, unit catalog.Currency, keys ...string) billing.PriceID {
	t.Helper()
	product, err := invoke[*billing.Product](t.Context(), s.a.alpha, "CreateProduct", billing.CreateProductParams{Key: key, DisplayName: key, Ownership: ownership, Entitlements: keys})
	require.NoError(t, err)
	price, err := invoke[*billing.Price](t.Context(), s.a.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: product.ID, Key: "price", Currency: unit, Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: amount}})
	require.NoError(t, err)
	return price.ID
}

// buy pays price with a card; it answers the completed invoice.
func (s *unitShop) buy(t *testing.T, price billing.PriceID, total int64, key string) billing.Invoice {
	t.Helper()
	input := billing.CreateMyCheckoutSessionParams{Lines: []billing.LineParams{{PriceID: price}}, ExpectedTotal: ptr(total), Reusable: ptr(true),
		Payment: &billing.PaymentParams{Token: s.p.core.NewPaymentMethod(stripemock.Card{Brand: "visa", Last4: "4242"})}}
	status, raw := s.a.request(t, http.MethodPost, "/v1/me/checkout-sessions", s.a.aliceToken, input, map[string]string{"Idempotency-Key": key})
	require.Equal(t, http.StatusCreated, status, string(raw))
	invoice := paidCheckoutInvoice(t, s.a, raw)
	require.Equal(t, billing.InvoicePaid, invoice.Status)
	require.NotNil(t, invoice.Payment.PaymentID)
	return invoice
}

// spend invoices price, which is in a unit, with no payment: the balance pays.
func (s *unitShop) spend(t *testing.T, price billing.PriceID, key string) (int, []byte) {
	t.Helper()
	return s.a.request(t, http.MethodPost, "/v1/me/checkout-sessions", s.a.aliceToken, billing.CreateMyCheckoutSessionParams{Lines: []billing.LineParams{{PriceID: price}}},
		map[string]string{"Idempotency-Key": key})
}

func unitBalance(t *testing.T, client *openrails.Client, customer billing.CustomerID, unit catalog.Currency, available, pending, posted int64) *billing.Balance {
	t.Helper()
	b, err := invoke[*billing.Balance](t.Context(), client, "GetBalance", customer, billing.GetBalanceParams{Currency: unit})
	require.NoError(t, err)
	require.Equal(t, unit, b.Currency)
	require.Equal(t, available, b.AvailableAmount, "available %s", unit)
	require.Equal(t, pending, b.PendingAmount, "pending %s", unit)
	require.Equal(t, posted, b.BalanceAmount, "posted %s", unit)
	require.Zero(t, b.OwedAmount, "nothing is owed in a unit")
	return b
}

// lots are the customer's lots in unit, oldest first.
func lots(t *testing.T, client *openrails.Client, customer billing.CustomerID, unit catalog.Currency) []billing.CreditGrant {
	t.Helper()
	page, err := invoke[*billing.ListPage[billing.CreditGrant]](t.Context(), client, "ListCreditGrants", billing.CreditGrantListParams{CustomerID: customer, Currency: unit})
	require.NoError(t, err)
	out := make([]billing.CreditGrant, 0, len(page.Items))
	for i := len(page.Items) - 1; i >= 0; i-- {
		out = append(out, page.Items[i])
	}
	return out
}

type unitMove struct {
	Type, Funding, Source, SourceID string
	Amount                          int64
	Lot, Invoice                    *uuid.UUID
}

// unitMoves are the merchant's balance movements in unit, in posting order,
// with the funding of the lot each names.
func unitMoves(t *testing.T, a *authorityWorld, unit catalog.Currency) []unitMove {
	t.Helper()
	rows, err := a.pool.Query(t.Context(), "SELECT x.type, COALESCE(l.funding_source, ''), x.source, x.source_id, x.amount, x.lot_id, x.invoice_id FROM "+booksTable(a.world, "balance_transactions")+" x"+
		" LEFT JOIN "+booksTable(a.world, "credit_lots")+" l ON l.merchant_id = x.merchant_id AND l.id = x.lot_id"+
		" WHERE x.merchant_id = $1 AND x.currency = $2 ORDER BY x.created_at, x.id", a.alpha.MerchantID().UUID(), string(unit))
	require.NoError(t, err)
	defer rows.Close()
	var out []unitMove
	for rows.Next() {
		var m unitMove
		require.NoError(t, rows.Scan(&m.Type, &m.Funding, &m.Source, &m.SourceID, &m.Amount, &m.Lot, &m.Invoice))
		out = append(out, m)
	}
	require.NoError(t, rows.Err())
	return out
}

// unitMoved is what the merchant's movements of typ took in unit, positive.
func unitMoved(t *testing.T, a *authorityWorld, unit catalog.Currency, typ string) int64 {
	t.Helper()
	var n int64
	for _, m := range unitMoves(t, a, unit) {
		if m.Type == typ {
			n -= m.Amount
		}
	}
	return n
}

// unitDeposited is what the merchant's lots in unit of each funding source
// deposited.
func unitDeposited(t *testing.T, a *authorityWorld, unit catalog.Currency) map[string]int64 {
	t.Helper()
	out := map[string]int64{}
	for _, m := range unitMoves(t, a, unit) {
		if m.Type == "deposit" {
			out[m.Funding] += m.Amount
		}
	}
	return out
}

func unitPacks(t *testing.T) {
	s, p := unitPaymentWorld(t, 0)
	a := s.a
	gold := s.pack(t, "gold-400", "GOLD", 400, 365, unitPrice{"usd", 20_000_000, "USD"})
	small := s.pack(t, "credits-20", "CREDITS", 2000, 365, unitPrice{"usd", 20_000_000, "USD"})
	bonus := s.pack(t, "credits-55", "CREDITS", 5500, 365, unitPrice{"usd", 50_000_000, "USD"})
	s.buy(t, gold["usd"], 20_000_000, "buy-gold")
	s.buy(t, small["usd"], 20_000_000, "buy-20-credits")
	s.buy(t, bonus["usd"], 50_000_000, "buy-55-credits")
	charged := []int64{}
	for _, effect := range p.effects(t) {
		require.Equal(t, "usd", effect.Currency)
		charged = append(charged, effect.Amount)
	}
	require.ElementsMatch(t, []int64{2000, 2000, 5000}, charged, "the cards paid dollars; no provider sees a unit")

	b := unitBalance(t, a.alpha, s.alice, "GOLD", 400, 0, 400)
	require.Equal(t, &billing.MerchantCurrency{Code: "GOLD", Name: "Gold coins", Symbol: "🪙", Scale: 0}, b.Unit, "a unit's balance names its scale")
	b = unitBalance(t, a.alpha, s.alice, "CREDITS", 7500, 0, 7500)
	require.Equal(t, 2, b.Unit.Scale, "75.00 credits")
	usd, err := invoke[*billing.Balance](t.Context(), a.alpha, "GetBalance", s.alice, billing.GetBalanceParams{Currency: "USD"})
	require.NoError(t, err)
	require.Zero(t, usd.BalanceAmount, "buying units credits no dollars")
	require.Nil(t, usd.Unit)

	goldLots := lots(t, a.alpha, s.alice, "GOLD")
	require.Len(t, goldLots, 1)
	require.EqualValues(t, 400, goldLots[0].Amount)
	require.Equal(t, billing.CreditFundingPurchase, goldLots[0].FundingSource)
	require.EqualValues(t, 20_000_000, *goldLots[0].PaidAmount)
	require.Equal(t, catalog.Currency("USD"), *goldLots[0].PaidCurrency)
	creditLots := lots(t, a.alpha, s.alice, "CREDITS")
	require.Len(t, creditLots, 2)
	require.EqualValues(t, 2000, creditLots[0].Amount)
	require.EqualValues(t, 20_000_000, *creditLots[0].PaidAmount)
	require.EqualValues(t, 5500, creditLots[1].Amount, "the $50 pack's bonus is part of its lot: its rate is $0.909 a credit")
	require.EqualValues(t, 50_000_000, *creditLots[1].PaidAmount)
	require.Equal(t, catalog.Currency("USD"), *creditLots[1].PaidCurrency)

	// Each lot is one deposit of all its units, bought: no bonus from
	// promotional funding, no cash in the unit.
	for unit, want := range map[catalog.Currency][]int64{"GOLD": {400}, "CREDITS": {2000, 5500}} {
		var deposits []int64
		for _, m := range unitMoves(t, a, unit) {
			require.Equal(t, "deposit", m.Type, "%+v", m)
			require.Equal(t, "purchase", m.Funding)
			require.NotNil(t, m.Lot)
			deposits = append(deposits, m.Amount)
		}
		require.Equal(t, want, deposits, unit)
	}
	require.Equal(t, map[billing.BalanceTransactionType]int64{billing.BalanceTransactionDeposit: 400}, balanceMoves(t, a.alpha, s.alice, "GOLD"))
	require.Equal(t, map[billing.BalanceTransactionType]int64{billing.BalanceTransactionDeposit: 7500}, balanceMoves(t, a.alpha, s.alice, "CREDITS"))
	require.EqualValues(t, 90_000_000, creditsSoldIn(t, a.alpha, window(a.world), "USD"), "packs of units are sold in dollars")
	require.EqualValues(t, 90_000_000, held(t, a.alpha, "deferred_revenue_credit", "USD", window(a.world)))
	require.EqualValues(t, 400, held(t, a.alpha, "customer_units", "GOLD", window(a.world)))

	status, raw := a.request(t, http.MethodGet, "/v1/me", a.aliceToken, nil)
	require.Equal(t, http.StatusOK, status, string(raw))
	var me billing.CustomerAccount
	require.NoError(t, json.Unmarshal(raw, &me))
	units := map[catalog.Currency]*billing.MerchantCurrency{}
	for _, b := range me.Balances {
		units[b.Currency] = b.Unit
	}
	require.Equal(t, "Gold coins", units["GOLD"].Name, "the customer's balances name their units")
	require.Equal(t, 2, units["CREDITS"].Scale)
	status, raw = a.request(t, http.MethodGet, "/v1/me/balance/transactions?currency=CREDITS", a.aliceToken, nil)
	require.Equal(t, http.StatusOK, status, string(raw))
	var statement billing.ListPage[billing.BalanceTransaction]
	require.NoError(t, json.Unmarshal(raw, &statement))
	require.Len(t, statement.Items, 2, "the statement lists each pack's deposit")

	// The book moves: packs sold for dollars export and restore.
	archive := archiveBytes(t, a.alpha)
	_, restored := archiveTarget(t, a.world)
	_, err = importArchive(t.Context(), restored, bytes.NewReader(archive))
	require.NoError(t, err)
	moved, err := invoke[*billing.ListPage[billing.CreditGrant]](t.Context(), restored, "ListCreditGrants", billing.CreditGrantListParams{CustomerID: s.alice})
	require.NoError(t, err)
	require.Len(t, moved.Items, 3, "every lot moves with what paid for it")
}

func unitPackInEUR(t *testing.T) {
	s, p := unitPaymentWorld(t, 0)
	a := s.a
	gold := s.pack(t, "gold-400", "GOLD", 400, 365, unitPrice{"usd", 20_000_000, "USD"}, unitPrice{"eur", 18_000_000, "EUR"})
	preview, err := invoke[*billing.Preview](t.Context(), a.alpha, "PreviewInvoice", billing.PreviewParams{CustomerID: s.alice, Lines: []billing.LineParams{{PriceID: gold["eur"]}}})
	require.NoError(t, err)
	require.Equal(t, catalog.Currency("EUR"), preview.Currency)
	require.NotEmpty(t, preview.PaymentOptions, "a card pays the euro price")
	s.buy(t, gold["usd"], 20_000_000, "gold-in-dollars")
	s.buy(t, gold["eur"], 18_000_000, "gold-in-euros")
	currencies := []string{}
	for _, effect := range p.effects(t) {
		currencies = append(currencies, effect.Currency)
	}
	require.ElementsMatch(t, []string{"usd", "eur"}, currencies)
	unitBalance(t, a.alpha, s.alice, "GOLD", 800, 0, 800)
	goldLots := lots(t, a.alpha, s.alice, "GOLD")
	require.Len(t, goldLots, 2, "one GOLD balance, whatever currency bought it")
	require.Equal(t, catalog.Currency("USD"), *goldLots[0].PaidCurrency)
	require.Equal(t, catalog.Currency("EUR"), *goldLots[1].PaidCurrency)
	require.EqualValues(t, 18_000_000, *goldLots[1].PaidAmount)
	require.EqualValues(t, 400, goldLots[1].Amount)
	require.Equal(t, map[string]int64{"USD": 20_000_000, "EUR": 18_000_000},
		split(t, metricTable(t, a.alpha, billing.QueryMetricsParams{Measures: []string{"credits_sold"}, By: []string{"currency"}, Range: window(a.world)}), "currency", "credits_sold"),
		"each pack is sold in the money it is priced in; a merchant's unit is never money")
	for _, currency := range []catalog.Currency{"USD", "EUR"} {
		b, err := invoke[*billing.Balance](t.Context(), a.alpha, "GetBalance", s.alice, billing.GetBalanceParams{Currency: currency})
		require.NoError(t, err)
		require.Zero(t, b.BalanceAmount, "nothing converts: the payments credit no %s", currency)
	}
}

func unitAllowanceAndGift(t *testing.T) {
	s, _ := unitPaymentWorld(t, 800*24*time.Hour)
	a := s.a
	product, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: "pro", DisplayName: "Pro", Entitlements: []string{"pro:member"},
		CreditGrant: &catalog.CreditGrantSpec{Currency: "GOLD", Amount: ptr(int64(100)), ExpiresAfterDays: ptr(90)}})
	require.NoError(t, err)
	price, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: product.ID, Key: "monthly", Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: 10_000_000, BillingIntervalHours: ptr(720)}})
	require.NoError(t, err)
	invoice := s.buy(t, price.ID, 10_000_000, "pro-plan")
	require.NotNil(t, invoice.Lines[0].SubscriptionID)
	access, err := a.alpha.Access().Check(t.Context(), billing.CheckEntitlementsParams{CustomerID: s.alice, Entitlements: []string{"pro:member"}})
	require.NoError(t, err)
	require.True(t, access.Entitlements["pro:member"])
	unitBalance(t, a.alpha, s.alice, "GOLD", 100, 0, 100)

	sub, err := a.alpha.Subscriptions().Get(t.Context(), *invoice.Lines[0].SubscriptionID)
	require.NoError(t, err)
	due := *sub.CurrentPeriodEndsAt
	a.clock.Advance(due.Sub(a.clock.Now()))
	fleet := startFleet(t, a.world)
	runRegistered(t, fleet, "openrails.billing_pass", 2)
	require.Eventually(t, func() bool {
		current, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
		return err == nil && current.CurrentPeriodStartsAt != nil && current.CurrentPeriodStartsAt.Equal(due)
	}, 20*time.Second, 20*time.Millisecond)
	unitBalance(t, a.alpha, s.alice, "GOLD", 200, 0, 200)

	gift, err := a.alpha.Customers().Credit(t.Context(), []billing.CreateCreditGrantParams{{CustomerID: s.alice, Currency: "GOLD", Amount: 25, Source: "critical", SourceID: "goodwill",
		FundingSource: billing.CreditGrantFundingPromotion}})
	require.NoError(t, err)
	require.Nil(t, gift[0].PaidAmount, "a gift is paid for by nobody")
	unitBalance(t, a.alpha, s.alice, "GOLD", 225, 0, 225)

	goldLots := lots(t, a.alpha, s.alice, "GOLD")
	require.Len(t, goldLots, 3)
	for _, lot := range goldLots[:2] {
		require.Equal(t, billing.CreditFundingRecurring, lot.FundingSource, "each paid cycle delivers its allowance")
		require.EqualValues(t, 100, lot.Amount)
		require.EqualValues(t, 10_000_000, *lot.PaidAmount)
		require.Equal(t, catalog.Currency("USD"), *lot.PaidCurrency)
		require.Equal(t, lot.StartsAt.AddDate(0, 0, 90), *lot.ExpiresAt)
	}
	require.Equal(t, billing.CreditFundingPromotion, goldLots[2].FundingSource)
	moves := unitMoves(t, a, "GOLD")
	require.Len(t, moves, 3)
	require.Equal(t, "recurring", moves[0].Funding, "a bought allowance is sold")
	require.Equal(t, "recurring", moves[1].Funding)
	require.Equal(t, "promotion", moves[2].Funding, "a gift of units is given, not sold")
	require.Equal(t, map[string]int64{"recurring": 200, "promotion": 25}, unitDeposited(t, a, "GOLD"))
	require.Equal(t, map[billing.BalanceTransactionType]int64{billing.BalanceTransactionDeposit: 225}, balanceMoves(t, a.alpha, s.alice, "GOLD"))
}

func unitPricedProduct(t *testing.T) {
	s, _ := unitPaymentWorld(t, 0)
	a := s.a
	gold := s.pack(t, "gold-400", "GOLD", 400, 365, unitPrice{"usd", 20_000_000, "USD"})
	sword := s.item(t, "sword", catalog.OwnershipUnique, 50, "GOLD", "shop:sword")
	chest := s.item(t, "chest", catalog.OwnershipConsumable, 1000, "GOLD", "shop:chest")

	preview, err := invoke[*billing.Preview](t.Context(), a.alpha, "PreviewInvoice", billing.PreviewParams{CustomerID: s.alice, Lines: []billing.LineParams{{PriceID: sword}}})
	require.NoError(t, err)
	require.Equal(t, catalog.Currency("GOLD"), preview.Currency)
	require.EqualValues(t, 50, preview.Total)
	require.Empty(t, preview.PaymentOptions, "no provider takes a unit")

	status, raw := s.spend(t, sword, "sword-unfunded")
	require.Equal(t, http.StatusPaymentRequired, status, string(raw))
	require.Contains(t, string(raw), string(billing.CodeInsufficientCredits))
	invoices, err := invoke[*billing.ListPage[billing.Invoice]](t.Context(), a.alpha, "ListInvoices", billing.InvoiceListParams{CustomerID: s.alice})
	require.NoError(t, err)
	require.Empty(t, invoices.Items, "a refused invoice is not created")

	s.buy(t, gold["usd"], 20_000_000, "buy-gold")
	status, raw = s.spend(t, sword, "sword")
	require.Equal(t, http.StatusCreated, status, string(raw))
	invoice := paidCheckoutInvoice(t, s.a, raw)
	require.Equal(t, billing.InvoicePaid, invoice.Status, "the balance paid it as it was created")
	require.Equal(t, billing.PaymentIntentSucceeded, invoice.Payment.Status)
	require.Nil(t, invoice.Payment.PaymentID, "no payment moved money")
	require.Equal(t, catalog.Currency("GOLD"), invoice.Currency)
	require.EqualValues(t, 50, invoice.Total)
	require.NotNil(t, invoice.Number)
	access, err := a.alpha.Access().Check(t.Context(), billing.CheckEntitlementsParams{CustomerID: s.alice, Entitlements: []string{"shop:sword"}})
	require.NoError(t, err)
	require.True(t, access.Entitlements["shop:sword"], "the product's key is held")
	unitBalance(t, a.alpha, s.alice, "GOLD", 350, 0, 350)

	var spends []unitMove
	for _, m := range unitMoves(t, a, "GOLD") {
		if m.Type == "spend" {
			spends = append(spends, m)
		}
	}
	require.Len(t, spends, 1)
	require.EqualValues(t, -50, spends[0].Amount)
	require.Equal(t, invoice.ID.UUID(), *spends[0].Invoice, "the spend names its invoice")
	require.Equal(t, "order_line", spends[0].Source)
	require.Equal(t, invoice.Lines[0].ID.UUID().String(), spends[0].SourceID, "and its line")
	require.Equal(t, map[string]int64{"one_time_revenue": 2_500_000}, revenueIn(t, a.alpha, window(a.world), "USD"), "50 GOLD of $20 for 400")
	require.Equal(t, map[billing.BalanceTransactionType]int64{billing.BalanceTransactionDeposit: 400, billing.BalanceTransactionSpend: -50}, balanceMoves(t, a.alpha, s.alice, "GOLD"))

	status, raw = s.spend(t, sword, "sword")
	require.Equal(t, http.StatusOK, status, "a retry answers the invoice the balance paid: %s", raw)
	again := paidCheckoutInvoice(t, s.a, raw)
	require.Equal(t, invoice.ID, again.ID)
	unitBalance(t, a.alpha, s.alice, "GOLD", 350, 0, 350)
	status, raw = s.spend(t, sword, "sword-again")
	require.Equal(t, http.StatusConflict, status, string(raw))
	require.Contains(t, string(raw), "already_owned")
	status, raw = s.spend(t, chest, "chest")
	require.Equal(t, http.StatusPaymentRequired, status, string(raw))
	unitBalance(t, a.alpha, s.alice, "GOLD", 350, 0, 350)

	// No card takes an invoice in a unit.
	potion := s.item(t, "potion", catalog.OwnershipConsumable, 5, "GOLD")
	status, raw = a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, billing.CreateMyCheckoutSessionParams{Lines: []billing.LineParams{{PriceID: potion}}, ExpectedTotal: ptr(int64(5)),
		Payment: &billing.PaymentParams{Token: s.p.core.NewPaymentMethod(stripemock.Card{Brand: "visa", Last4: "4242"})}}, map[string]string{"Idempotency-Key": "potion-by-card"})
	require.Equal(t, http.StatusBadRequest, status, string(raw))
	require.Contains(t, string(raw), `"param":"payment"`)
	// The merchant's backend buys in units for the customer.
	bought, err := a.alpha.Invoices().Create(t.Context(), "potion-by-backend", billing.CreateInvoiceParams{CustomerID: s.alice, Lines: []billing.LineParams{{PriceID: potion}}})
	require.NoError(t, err)
	require.Equal(t, billing.InvoicePaid, bought.Status)
	unitBalance(t, a.alpha, s.alice, "GOLD", 345, 0, 345)

	// A unit price is a one-off the balance pays: it bills no cycle and
	// buys no credit.
	_, err = invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: mustProduct(t, a, "sword"), Key: "monthly", Currency: "GOLD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: 10, BillingIntervalHours: ptr(720)}})
	requireCode(t, err, billing.CodeInvalidParam)
	_, err = invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: mustProduct(t, a, "gold-400"), Key: "in-gold", Currency: "GOLD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: 10}})
	requireCode(t, err, billing.CodeInvalidParam)
}

func mustProduct(t *testing.T, a *authorityWorld, key string) billing.ProductID {
	t.Helper()
	products, err := invoke[*billing.ListPage[billing.Product]](t.Context(), a.alpha, "ListProducts", billing.ProductListParams{Keys: []string{key}})
	require.NoError(t, err)
	require.Len(t, products.Items, 1)
	return products.Items[0].ID
}

// imageMeter prices an image at 4 GOLD.
func imageMeter(t *testing.T, a *authorityWorld) billing.ProductID {
	t.Helper()
	images, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: "images", DisplayName: "Images"})
	require.NoError(t, err)
	_, err = setMeterAndPrice(t.Context(), a.alpha, "images", billing.SetMeterParams{EventType: "image", ValueProperty: "images", Aggregation: catalog.AggregationSum}, billing.CreatePriceParams{Kind: catalog.PriceMetered, ProductID: images.ID, Metered: &catalog.MeteredPrice{MeteredTerms: catalog.MeteredTerms{Pricing: catalog.RatePrice{Model: catalog.ModelPerUnit, PerUnit: &catalog.PerUnitPrice{UnitAmount: 4}}}}, Currency: "GOLD"})
	require.NoError(t, err, "4 GOLD an image")
	return images.ID
}

// admitImages admits n images of customer's in GOLD.
func admitImages(t *testing.T, a *authorityWorld, customer billing.CustomerID, id string, n int64) decided {
	t.Helper()
	return admitOne(t, a.alpha, billing.AdmitParams{RequestID: id, CustomerID: customer, Invoker: customer.String(), InvokerType: billing.InvokerTypeCustomer, Currency: "GOLD",
		Usage: &billing.UsageEstimate{EventType: "image", Dimensions: map[string]int64{"images": n}}})
}

func imageUse(n int64) billing.CaptureUsage {
	return billing.CaptureUsage{Dimensions: map[string]int64{"images": n}}
}

// useImages settles n images of customer's usage through a stream of its own.
func useImages(t *testing.T, a *authorityWorld, customer billing.CustomerID, id string, n int64) {
	t.Helper()
	settleUsage(t, a.alpha, newStream(), numbered(1, billing.UsageItem{CustomerID: customer, Invoker: customer.String(), InvokerType: billing.InvokerTypeCustomer,
		Currency: "GOLD", EventType: "image", Dimensions: map[string]int64{"images": n}, Source: "critical", SourceID: id})...)
}

func unitUsage(t *testing.T) {
	s, _ := unitPaymentWorld(t, 0)
	a := s.a
	images := imageMeter(t, a)
	tokens, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: "tokens", DisplayName: "Tokens"})
	require.NoError(t, err)
	_, err = setMeterAndPrice(t.Context(), a.alpha, "tokens", billing.SetMeterParams{EventType: "completion", ValueProperty: "tokens", Aggregation: catalog.AggregationSum}, billing.CreatePriceParams{Kind: catalog.PriceMetered, ProductID: tokens.ID, Metered: &catalog.MeteredPrice{MeteredTerms: catalog.MeteredTerms{Pricing: catalog.RatePrice{Model: catalog.ModelPerUnit, PerUnit: &catalog.PerUnitPrice{UnitAmount: 100, DivideBy: 1000}}}}, Currency: "CREDITS"})
	require.NoError(t, err, "1 credit per 1k tokens")
	_, err = setMeterAndPrice(t.Context(), a.alpha, "gems", billing.SetMeterParams{EventType: "gem", ValueProperty: "n", Aggregation: catalog.AggregationSum}, billing.CreatePriceParams{Kind: catalog.PriceMetered, ProductID: images, Metered: &catalog.MeteredPrice{MeteredTerms: catalog.MeteredTerms{Pricing: catalog.RatePrice{Model: catalog.ModelDynamic}}}, Currency: "GEMS"})
	requireCode(t, err, billing.CodeCurrencyUnsupported)

	// A rate card naming no currency is money: it prices no unit.
	pings, err := catalog.ParseApplicationYAML([]byte("schema_version: 1\nmeters:\n  pings: {event_type: ping, value_property: n, aggregation: sum}\nproducts:\n  pings: {display_name: Pings, prices: {pings: {kind: metered, metered: {meter: pings, pricing: {model: per_unit, per_unit: {unit_amount: \"1\"}}}}}}\n"))
	require.NoError(t, err)
	_, err = a.alpha.Catalog().Apply(t.Context(), pings)
	require.NoError(t, err)

	customer := billing.CustomerID(uuid.New())
	_, err = a.alpha.Customers().Credit(t.Context(), []billing.CreateCreditGrantParams{
		{CustomerID: customer, Currency: "GOLD", Amount: 100, Source: "critical", SourceID: "lasting"},
		{CustomerID: customer, Currency: "GOLD", Amount: 10, Source: "critical", SourceID: "soon", ExpiresAt: ptr(a.clock.Now().Add(48 * time.Hour))},
		{CustomerID: customer, Currency: "CREDITS", Amount: 500, Source: "critical", SourceID: "credits"},
	})
	require.NoError(t, err)
	admit := func(id, event string, dims map[string]int64) decided {
		return admitOne(t, a.alpha, billing.AdmitParams{RequestID: id, CustomerID: customer, Invoker: customer.String(), InvokerType: billing.InvokerTypeCustomer,
			Currency: map[string]catalog.Currency{"image": "GOLD", "completion": "CREDITS"}[event], Usage: &billing.UsageEstimate{EventType: event, Dimensions: dims}})
	}
	_, err = newGate(t, a.alpha, openrails.GateDeps{}).Admit(t.Context(), billing.AdmitParams{RequestID: "pings", CustomerID: customer, Invoker: customer.String(),
		InvokerType: billing.InvokerTypeCustomer, Currency: "GOLD", Usage: &billing.UsageEstimate{EventType: "ping", Dimensions: map[string]int64{"n": 3}}})
	requireCode(t, err, billing.CodeUsageNotPriced)
	// An open ticket holds nothing on the server; captured usage is pending.
	three := admit("three-images", "image", map[string]int64{"images": 3})
	require.True(t, three.Allowed(), "%+v", three.Refusal())
	unitBalance(t, a.alpha, customer, "GOLD", 110, 0, 110)
	three.capture(t, imageUse(3))
	unitBalance(t, a.alpha, customer, "GOLD", 98, 12, 110)
	completion := admit("tokens", "completion", map[string]int64{"tokens": 2500})
	require.True(t, completion.Allowed(), "%+v", completion.Refusal())
	unitBalance(t, a.alpha, customer, "CREDITS", 500, 0, 500)
	completion.capture(t, billing.CaptureUsage{Dimensions: map[string]int64{"tokens": 2500}})
	unitBalance(t, a.alpha, customer, "CREDITS", 250, 250, 500)

	// The day's posting takes the usage: the lot expiring soonest pays. The
	// clock first passes the gates' own.
	fleet := quietFleet(t, a.world)
	a.clock.Advance(time.Since(a.clock.Now()) + time.Second)
	nextDay(a.world)
	require.False(t, runPass(t, fleet))
	unitBalance(t, a.alpha, customer, "GOLD", 98, 0, 98)
	unitBalance(t, a.alpha, customer, "CREDITS", 250, 0, 250)
	drawn := map[int64]int64{}
	for _, lot := range lots(t, a.alpha, customer, "GOLD") {
		drawn[lot.Amount] = lot.SpentAmount
	}
	require.Equal(t, map[int64]int64{100: 2, 10: 10}, drawn, "soonest expiry first, one spend per lot")

	// Admitted usage the units cannot cover takes what they hold and leaves
	// nothing owed: a unit is never owed.
	thin := billing.CustomerID(uuid.New())
	_, err = a.alpha.Customers().Credit(t.Context(), []billing.CreateCreditGrantParams{{CustomerID: thin, Currency: "GOLD", Amount: 10, Source: "critical", SourceID: "thin"}})
	require.NoError(t, err)
	over := admitImages(t, a, thin, "over", 2)
	require.True(t, over.Allowed())
	over.capture(t, imageUse(4))
	unitBalance(t, a.alpha, thin, "GOLD", -6, 16, 10)
	a.clock.Advance(time.Since(a.clock.Now()) + time.Second)
	nextDay(a.world)
	require.False(t, runPass(t, fleet))
	unitBalance(t, a.alpha, thin, "GOLD", 0, 0, 0)
	_, err = a.alpha.Customers().Credit(t.Context(), []billing.CreateCreditGrantParams{{CustomerID: thin, Currency: "GOLD", Amount: 5, Source: "critical", SourceID: "after"}})
	require.NoError(t, err)
	unitBalance(t, a.alpha, thin, "GOLD", 5, 0, 5)
	var arrears int
	require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+booksTable(a.world, "balance_transactions")+
		" WHERE merchant_id = $1 AND owed <> 0 AND currency IN ('GOLD', 'CREDITS')", a.alpha.MerchantID().UUID()).Scan(&arrears))
	require.Zero(t, arrears, "nothing is owed in a unit")
	requireDenied(t, admitImages(t, a, thin, "beyond", 2), billing.DenyInsufficientBalance)
}

func unitOverrun(t *testing.T) {
	// A delegated invoker's failed-usage limit in dollars binds no unit.
	s, _ := unitPaymentWorld(t, 0, func(alpha *billing.MerchantDeclaration) {
		alpha.DelegatedInvokerWastedSpendLimits = []billing.BudgetWindow{{Key: "burst", WindowSeconds: 900, Limit: 5_000_000, Currency: "USD"}}
	})
	a := s.a
	imageMeter(t, a)
	_, err := a.alpha.Customers().Credit(t.Context(), []billing.CreateCreditGrantParams{{CustomerID: s.alice, Currency: "GOLD", Amount: 20, Source: "critical", SourceID: "twenty"}})
	require.NoError(t, err)

	// What a gate holds is taken from the unit balance it decides on: a
	// request beyond what is left is refused.
	g := newGate(t, a.alpha, openrails.GateDeps{})
	images := func(id, invoker string, n int64) decided {
		ticket, err := g.Admit(t.Context(), billing.AdmitParams{RequestID: id, CustomerID: s.alice, Invoker: invoker, InvokerType: billing.InvokerTypeCustomer, Currency: "GOLD",
			Usage: &billing.UsageEstimate{EventType: "image", Dimensions: map[string]int64{"images": n}}})
		require.NoError(t, err)
		return decided{g, ticket}
	}
	first := images("first", s.alice.String(), 3)
	require.True(t, first.Allowed())
	unitBalance(t, a.alpha, s.alice, "GOLD", 20, 0, 20)
	requireDenied(t, images("beyond", s.alice.String(), 3), billing.DenyInsufficientBalance)
	delegated := admitOne(t, a.alpha, billing.AdmitParams{RequestID: "agent", CustomerID: s.alice, Invoker: "agent-1", InvokerType: billing.InvokerTypeDelegated, Currency: "GOLD",
		Usage: &billing.UsageEstimate{EventType: "image", Dimensions: map[string]int64{"images": 1}}})
	// Nothing grants a delegated invoker spend; its failed-usage gate, which
	// runs first, neither converts the dollar limit into GOLD (no rate
	// does) nor cuts it off.
	requireDenied(t, delegated, billing.DenyDelegatedSpendNotAllowed)
	phone := images("second", "alice-phone", 2)
	require.True(t, phone.Allowed())

	// The first request overruns its estimate: 5 images cost 20 and the
	// second 8, against 20 in the lots. The day's posting takes the 20 and
	// forgives 8: nothing is owed in a unit.
	used := a.clock.Now()
	first.capture(t, imageUse(5))
	phone.capture(t, imageUse(2))
	unitBalance(t, a.alpha, s.alice, "GOLD", -8, 28, 20)
	fleet := quietFleet(t, a.world)
	a.clock.Advance(time.Since(a.clock.Now()) + time.Second)
	nextDay(a.world)
	require.False(t, runPass(t, fleet))
	unitBalance(t, a.alpha, s.alice, "GOLD", 0, 0, 0)
	_, err = a.alpha.Customers().Credit(t.Context(), []billing.CreateCreditGrantParams{{CustomerID: s.alice, Currency: "GOLD", Amount: 1, Source: "critical", SourceID: "after"}})
	require.NoError(t, err)
	unitBalance(t, a.alpha, s.alice, "GOLD", 1, 0, 1)
	var posted, forgiven int64
	require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT sum(amount), sum(forgiven) FROM "+pgx.Identifier{a.schema, "usage_receipts"}.Sanitize()+
		" WHERE merchant_id = $1 AND customer_id = $2", a.alpha.MerchantID().UUID(), s.alice.UUID()).Scan(&posted, &forgiven))
	require.Equal(t, [2]int64{28, 8}, [2]int64{posted, forgiven}, "the posting records what it forgave")
	require.Equal(t, [][]lineForgiveness{{{"images", 28, 8}}}, receiptForgiveness(t, a, s.alice), "and on which line")
	var owed int
	require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+booksTable(a.world, "balance_transactions")+
		" WHERE merchant_id = $1 AND customer_id = $2 AND type = 'owed_accrual'", a.alpha.MerchantID().UUID(), s.alice.UUID()).Scan(&owed))
	require.Zero(t, owed, "nothing is owed in a unit")

	require.Equal(t, map[string]int64{"charged": 20, "forgiven": 8}, usageChargedBetween(t, a, s.alice, used, a.clock.Now()), "the overrun shows as forgiven usage")
	// A posting knows no invoker: each invoker's usage is what it charged,
	// and the forgiveness moves out of charged with none.
	require.Equal(t, map[string]int64{s.alice.String() + "/charged": 20, "alice-phone/charged": 8, "/charged": -8, "/forgiven": 8},
		usageChargedBetween(t, a, s.alice, used, a.clock.Now(), "invoker"))

	status, raw := a.request(t, http.MethodGet, "/v1/me/usage?currency=GOLD", a.aliceToken, nil)
	require.Equal(t, http.StatusOK, status, string(raw))
	var usage billing.Usage
	require.NoError(t, json.Unmarshal(raw, &usage))
	require.Len(t, usage.Rows, 1)
	require.Equal(t, "image", usage.Rows[0].Key)
	require.EqualValues(t, 28, usage.Rows[0].Amount, "the customer's usage in the unit is what it cost")
}

func unitExpiry(t *testing.T) {
	s, _ := unitPaymentWorld(t, 800*24*time.Hour)
	a := s.a
	gold := s.pack(t, "gold-monthly", "GOLD", 400, 30, unitPrice{"usd", 20_000_000, "USD"})
	potion := s.item(t, "potion", catalog.OwnershipConsumable, 50, "GOLD")
	s.buy(t, gold["usd"], 20_000_000, "buy-gold")
	status, raw := s.spend(t, potion, "potion")
	require.Equal(t, http.StatusCreated, status, string(raw))
	lot := lots(t, a.alpha, s.alice, "GOLD")[0]
	require.Equal(t, lot.StartsAt.AddDate(0, 0, 30), *lot.ExpiresAt)

	a.clock.Advance(lot.ExpiresAt.Sub(a.clock.Now()))
	status, raw = s.spend(t, potion, "potion-at-expiry")
	require.Equal(t, http.StatusPaymentRequired, status, "a lapsed lot is never drawn: %s", raw)
	fleet := startFleet(t, a.world)
	runRegistered(t, fleet, "openrails.billing_pass", 1)
	unitBalance(t, a.alpha, s.alice, "GOLD", 0, 0, 0)
	lot = lots(t, a.alpha, s.alice, "GOLD")[0]
	require.Equal(t, billing.CreditGrantExpired, lot.State)
	require.EqualValues(t, 350, lot.ExpiredAmount)
	require.EqualValues(t, 50, lot.SpentAmount)
	var expired []unitMove
	for _, m := range unitMoves(t, a, "GOLD") {
		if m.Type == "expire" {
			expired = append(expired, m)
		}
	}
	require.Len(t, expired, 1)
	require.EqualValues(t, -350, expired[0].Amount, "what was left expires in the unit, once")
	require.Equal(t, map[billing.BalanceTransactionType]int64{billing.BalanceTransactionDeposit: 400, billing.BalanceTransactionSpend: -50, billing.BalanceTransactionExpire: -350},
		balanceMoves(t, a.alpha, s.alice, "GOLD"))
	require.Equal(t, map[string]int64{"one_time_revenue": 2_500_000, "breakage_revenue": 17_500_000}, revenueIn(t, a.alpha, window(a.world), "USD"),
		"the potion's 50 GOLD, and the 350 lapsed at the pack's rate")
	require.Zero(t, held(t, a.alpha, "deferred_revenue_credit", "USD", window(a.world)))

	// Usage captured while a lot lived posts before it lapses: the lot pays
	// it, and only what is left expires. Usage is recent: the event store
	// keeps 80 days of it, so this world's clock starts two days back.
	u, _ := unitPaymentWorld(t, 48*time.Hour)
	b := u.a
	imageMeter(t, b)
	lapsing := billing.CustomerID(uuid.New())
	_, err := b.alpha.Customers().Credit(t.Context(), []billing.CreateCreditGrantParams{{CustomerID: lapsing, Currency: "GOLD", Amount: 10, Source: "critical", SourceID: "lapsing",
		ExpiresAt: ptr(b.clock.Now().Add(time.Hour))}})
	require.NoError(t, err)
	captured := b.clock.Now()
	useImages(t, b, lapsing, "before-lapse", 2)
	b.clock.Advance(26 * time.Hour)
	runRegistered(t, startFleet(t, b.world), "openrails.billing_pass", 1)
	lot = lots(t, b.alpha, lapsing, "GOLD")[0]
	require.Equal(t, billing.CreditGrantExpired, lot.State)
	require.EqualValues(t, 8, lot.SpentAmount, "the lot pays the usage of its life")
	require.EqualValues(t, 2, lot.ExpiredAmount)
	require.Equal(t, map[string]int64{"charged": 8}, usageByCharge(t, b, lapsing, captured), "nothing forgiven")
}

// usageByCharge is customer's usage_charged in GOLD on day's UTC day, by
// charge.
func usageByCharge(t *testing.T, a *authorityWorld, customer billing.CustomerID, day time.Time) map[string]int64 {
	t.Helper()
	return usageCharged(t, a, customer, day)
}

// usageCharged is customer's usage_charged in GOLD on day's UTC day, by the
// dimensions by and then charge, keyed by their values joined with "/".
func usageCharged(t *testing.T, a *authorityWorld, customer billing.CustomerID, day time.Time, by ...string) map[string]int64 {
	t.Helper()
	return usageChargedBetween(t, a, customer, day, day, by...)
}

// usageChargedBetween is usageCharged over the UTC days from one to another.
func usageChargedBetween(t *testing.T, a *authorityWorld, customer billing.CustomerID, from, to time.Time, by ...string) map[string]int64 {
	t.Helper()
	dims := append(slices.Clone(by), "charge")
	result, err := invoke[*billing.MetricsResult](t.Context(), a.alpha, "QueryMetrics", billing.QueryMetricsParams{Measures: []string{"usage_charged"}, By: dims,
		Filters: map[string][]string{"customer": {customer.String()}, "currency": {"GOLD"}},
		Range:   &billing.MetricsRange{From: from.UTC().Format(time.DateOnly), To: to.UTC().Format(time.DateOnly)}})
	require.NoError(t, err)
	columns := map[string]int{}
	for i, c := range result.Columns {
		columns[c.Name] = i
	}
	amount, ok := columns["usage_charged"]
	require.True(t, ok, "%+v", result.Columns)
	out := map[string]int64{}
	for _, row := range result.Rows {
		var n int64
		_, err := fmt.Sscan(fmt.Sprint(row[amount]), &n)
		require.NoError(t, err)
		key := make([]string, len(dims))
		for i, d := range dims {
			c, ok := columns[d]
			require.True(t, ok, "%+v", result.Columns)
			key[i] = fmt.Sprint(row[c])
		}
		out[strings.Join(key, "/")] += n
	}
	return out
}

func unitRefundByLot(t *testing.T) {
	s, p := unitPaymentWorld(t, 0)
	a := s.a
	gold := s.pack(t, "gold-400", "GOLD", 400, 365, unitPrice{"usd", 20_000_000, "USD"})
	potion := s.item(t, "potion", catalog.OwnershipConsumable, 100, "GOLD")
	invoice := s.buy(t, gold["usd"], 20_000_000, "buy-gold")
	payment := *invoice.Payment.PaymentID
	status, raw := s.spend(t, potion, "potion")
	require.Equal(t, http.StatusCreated, status, string(raw))
	unitBalance(t, a.alpha, s.alice, "GOLD", 300, 0, 300)

	refund, err := a.alpha.Payments().Refund(t.Context(), "a-quarter", payment, billing.RefundPaymentParams{Amount: 5_000_000, Reason: "A quarter back"})
	require.NoError(t, err)
	require.Equal(t, billing.PaymentSucceeded, refund.Status)
	require.EqualValues(t, -5_000_000, refund.Amount, "the refund is dollars")
	unitBalance(t, a.alpha, s.alice, "GOLD", 200, 0, 200)
	lot := lots(t, a.alpha, s.alice, "GOLD")[0]
	require.EqualValues(t, 200, lot.RemainingAmount, "a quarter of the price takes a quarter of the units, from those left")

	// The other $15 is charged back. The 100 spent units stay spent.
	var charge, intent string
	for _, effect := range p.effects(t) {
		if effect.Kind == "charge" {
			charge, intent = effect.ID, effect.Operation
		}
	}
	require.NotEmpty(t, charge)
	notice := func(id, kind string, object stripemock.Object) {
		body := stripeNotice(t, id, kind, object)
		status, raw := callback(t, a, "acct_e2e", body, stripeSignature(body, "whsec_critical_fixture"))
		require.Equal(t, http.StatusOK, status, raw)
	}
	dispute := stripemock.Object{"id": "dp_gold", "object": "dispute", "amount": 1500, "currency": "usd", "charge": charge, "payment_intent": intent, "status": "needs_response", "reason": "fraudulent"}
	notice("evt_gold_dispute", "charge.dispute.created", dispute)
	unitBalance(t, a.alpha, s.alice, "GOLD", 0, 0, 0)
	lot = lots(t, a.alpha, s.alice, "GOLD")[0]
	require.Zero(t, lot.RemainingAmount)
	sources := map[string]int64{}
	for _, m := range unitMoves(t, a, "GOLD") {
		if m.Lot != nil && *m.Lot == lot.ID.UUID() && m.Type != "deposit" && m.Type != "spend" {
			sources[m.Source] -= m.Amount
			require.Equal(t, "refund", m.Type, "a reversal withdraws its units")
		}
	}
	require.Equal(t, map[string]int64{"credit": 300}, sources)
	require.ElementsMatch(t, []int64{5_000_000, 15_000_000}, reversalCash(t, a, payment), "each reversal's cash is dollars")

	dispute["status"] = "won"
	notice("evt_gold_dispute_won", "charge.dispute.closed", dispute)
	unitBalance(t, a.alpha, s.alice, "GOLD", 0, 0, 0)
	require.EqualValues(t, 300, unitMoved(t, a, "GOLD", "refund"))
	require.Equal(t, map[string]int64{"purchase": 400}, unitDeposited(t, a, "GOLD"))
	require.ElementsMatch(t, []int64{5_000_000, 15_000_000, -15_000_000}, reversalCash(t, a, payment))

	_, err = a.alpha.Customers().Credit(t.Context(), []billing.CreateCreditGrantParams{{
		CustomerID: s.alice, Currency: "GOLD", Amount: 200, Source: "critical", SourceID: "compensation",
	}})
	require.NoError(t, err)
	unitBalance(t, a.alpha, s.alice, "GOLD", 200, 0, 200)
	notice("evt_gold_dispute_won_replay", "charge.dispute.closed", dispute)
	unitBalance(t, a.alpha, s.alice, "GOLD", 200, 0, 200)
	require.Equal(t, map[billing.BalanceTransactionType]int64{billing.BalanceTransactionDeposit: 600, billing.BalanceTransactionSpend: -100, billing.BalanceTransactionRefund: -300},
		balanceMoves(t, a.alpha, s.alice, "GOLD"))
	require.Equal(t, map[string]int64{"one_time_revenue": 5_000_000}, revenueIn(t, a.alpha, window(a.world), "USD"), "the potion's $5; the won chargeback's contra came back")
	require.Zero(t, held(t, a.alpha, "deferred_revenue_credit", "USD", window(a.world)))
}

func unitReversalsAsSettled(t *testing.T) {
	// R1 settles 20 minutes on: a payment is never dated ahead of the
	// database's clock, so the clock starts an hour back.
	s, p := unitPaymentWorld(t, time.Hour)
	a := s.a
	gold := s.pack(t, "gold-400", "GOLD", 400, 365, unitPrice{"usd", 20_000_000, "USD"})
	toolkit, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: "toolkit", DisplayName: "Toolkit", Ownership: catalog.OwnershipConsumable, Entitlements: []string{"toolkit:owned"}})
	require.NoError(t, err)
	toolkitPrice, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: toolkit.ID, Key: "toolkit", Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: 30_000_000}})
	require.NoError(t, err)
	input := billing.CreateMyCheckoutSessionParams{Lines: []billing.LineParams{{PriceID: gold["usd"]}, {PriceID: toolkitPrice.ID}}, ExpectedTotal: ptr(int64(50_000_000)), Reusable: ptr(true),
		Payment: &billing.PaymentParams{Token: p.core.NewPaymentMethod(stripemock.Card{Brand: "visa", Last4: "4242"})}}
	status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, input, map[string]string{"Idempotency-Key": "pack-and-toolkit"})
	require.Equal(t, http.StatusCreated, status, string(raw))
	invoice := paidCheckoutInvoice(t, a, raw)
	require.Equal(t, billing.InvoicePaid, invoice.Status)
	payment := *invoice.Payment.PaymentID
	unitBalance(t, a.alpha, s.alice, "GOLD", 400, 0, 400)

	// R1, $15 back, is sent but its answer is lost. Units stay available.
	p.mu.Lock()
	p.lostRefundResponse = true
	p.mu.Unlock()
	_, _ = a.alpha.Payments().Refund(t.Context(), "r1", payment, billing.RefundPaymentParams{Amount: 15_000_000, Reason: "Part back"})
	unitBalance(t, a.alpha, s.alice, "GOLD", 400, 0, 400)

	// R2 settles first and takes 300 GOLD. R1 can take the remaining 100.
	var charge, intent string
	for _, effect := range p.effects(t) {
		if effect.Kind == "charge" {
			charge, intent = effect.ID, effect.Operation
		}
	}
	require.NotEmpty(t, charge)
	notice := func(id, kind string, object stripemock.Object) {
		body := stripeNotice(t, id, kind, object)
		status, raw := callback(t, a, "acct_e2e", body, stripeSignature(body, "whsec_critical_fixture"))
		require.Equal(t, http.StatusOK, status, raw)
	}
	dispute := stripemock.Object{"id": "dp_invoice", "object": "dispute", "amount": 1500, "currency": "usd", "charge": charge, "payment_intent": intent, "status": "needs_response", "reason": "fraudulent"}
	notice("evt_invoice_dispute", "charge.dispute.created", dispute)
	unitBalance(t, a.alpha, s.alice, "GOLD", 100, 0, 100)

	// R1 settles after it: it takes what is left of its share, not what it
	// would have taken first.
	p.mu.Lock()
	p.lostRefundResponse = false
	p.mu.Unlock()
	a.clock.Advance(20 * time.Minute)
	fleet := startFleet(t, a.world)
	jobs, err := fleet.JobList(t.Context(), river.NewJobListParams().Kinds("openrails.provider_operation"))
	require.NoError(t, err)
	for _, job := range jobs.Jobs {
		if job.State != rivertype.JobStateCompleted && job.State != rivertype.JobStateRunning {
			_, err = fleet.JobRetry(t.Context(), job.ID)
			require.NoError(t, err)
		}
	}
	require.Eventually(t, func() bool {
		read, err := a.alpha.Payments().Get(t.Context(), payment)
		return err == nil && read.AmountRefunded == 30_000_000
	}, 20*time.Second, 20*time.Millisecond, "R2's $15 and R1's")
	unitBalance(t, a.alpha, s.alice, "GOLD", 0, 0, 0)
	lot := lots(t, a.alpha, s.alice, "GOLD")[0]
	var refunded int64
	for _, m := range unitMoves(t, a, "GOLD") {
		if m.Lot == nil || *m.Lot != lot.ID.UUID() {
			continue
		}
		require.NotEqual(t, "consumed_credit", m.Source, "none of it consumed")
		if m.Type == "refund" {
			refunded -= m.Amount
		}
	}
	require.EqualValues(t, 400, refunded, "the two reversals take the 400 once")
	require.ElementsMatch(t, []int64{15_000_000, 15_000_000}, reversalCash(t, a, payment), "R2's chargeback and R1's refund, each once")

	// Winning R2's dispute restores its cash.
	dispute["status"] = "won"
	notice("evt_invoice_dispute_won", "charge.dispute.closed", dispute)
	unitBalance(t, a.alpha, s.alice, "GOLD", 0, 0, 0)
	require.ElementsMatch(t, []int64{15_000_000, 15_000_000, -15_000_000}, reversalCash(t, a, payment))
	require.EqualValues(t, 400, unitMoved(t, a, "GOLD", "refund"))
	require.Equal(t, map[billing.BalanceTransactionType]int64{billing.BalanceTransactionDeposit: 400, billing.BalanceTransactionRefund: -400}, balanceMoves(t, a.alpha, s.alice, "GOLD"))
	require.Equal(t, map[string]int64{"one_time_revenue": 30_000_000, "refunds": -10_000_000}, revenueIn(t, a.alpha, window(a.world), "USD"),
		"R1 took the pack's last $5 and $10 of the toolkit")
	require.Zero(t, held(t, a.alpha, "deferred_revenue_credit", "USD", window(a.world)))
}

// reversalCash is the cash each settled reversal of payment returned: a
// recovery's is negative.
func reversalCash(t *testing.T, a *authorityWorld, payment billing.PaymentID) []int64 {
	t.Helper()
	rows, err := a.pool.Query(t.Context(), "SELECT -amount FROM "+booksTable(a.world, "payments")+
		" WHERE merchant_id = $1 AND refunded_payment_id = $2 AND status = 'succeeded' AND deleted_at IS NULL ORDER BY created_at, id", a.alpha.MerchantID().UUID(), payment.UUID())
	require.NoError(t, err)
	out, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	require.NoError(t, err)
	return out
}

func unitPriceFalls(t *testing.T) {
	s, _ := unitPaymentWorld(t, 0)
	a := s.a
	earlyInMonth(a.world)
	images, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: "images", DisplayName: "Images"})
	require.NoError(t, err)
	// 4 GOLD an image up to 5, 1 each once there are more.
	price := tiers(catalog.TierModeVolume, 4, 1, 5)
	_, err = setMeterAndPrice(t.Context(), a.alpha, "images", billing.SetMeterParams{EventType: "image", ValueProperty: "images", Aggregation: catalog.AggregationSum}, billing.CreatePriceParams{Kind: catalog.PriceMetered, ProductID: images.ID, Metered: &catalog.MeteredPrice{MeteredTerms: catalog.MeteredTerms{Pricing: price}}, Currency: "GOLD"})
	require.NoError(t, err)
	grant := func(id string, amount int64) {
		t.Helper()
		_, err := a.alpha.Customers().Credit(t.Context(), []billing.CreateCreditGrantParams{{CustomerID: s.alice, Currency: "GOLD", Amount: amount, Source: "critical", SourceID: id}})
		require.NoError(t, err)
	}
	grant("ten", 10)
	day := a.clock.Now().UTC()
	useImages(t, a, s.alice, "five", 5)
	unitBalance(t, a.alpha, s.alice, "GOLD", -10, 20, 10)
	// Five images cost 20: the day's posting takes the 10 and forgives 10.
	fleet := startFleet(t, a.world)
	nextDay(a.world)
	postDays(t, fleet)
	unitBalance(t, a.alpha, s.alice, "GOLD", 0, 0, 0)
	grant("one", 1)
	unitBalance(t, a.alpha, s.alice, "GOLD", 1, 0, 1)
	// A sixth of the same day, reported late, brings the period's price to
	// 6: it posted 20. Its marginal price is never below zero.
	settleUsage(t, a.alpha, newStream(), numbered(1, billing.UsageItem{CustomerID: s.alice, Invoker: s.alice.String(), InvokerType: billing.InvokerTypeCustomer,
		Currency: "GOLD", EventType: "image", Dimensions: map[string]int64{"images": 1}, Source: "critical", SourceID: "sixth", OccurredAt: day.Add(time.Hour)})...)
	unitBalance(t, a.alpha, s.alice, "GOLD", 1, 0, 1)
	nextDay(a.world)
	postDays(t, fleet)
	type posting struct{ amount, forgiven int64 }
	postings := func() []posting {
		rows, err := a.pool.Query(t.Context(), "SELECT amount, forgiven FROM "+pgx.Identifier{a.schema, "usage_receipts"}.Sanitize()+
			" WHERE merchant_id = $1 AND customer_id = $2 ORDER BY created_at, id", a.alpha.MerchantID().UUID(), s.alice.UUID())
		require.NoError(t, err)
		defer rows.Close()
		var out []posting
		for rows.Next() {
			var r posting
			require.NoError(t, rows.Scan(&r.amount, &r.forgiven))
			out = append(out, r)
		}
		require.NoError(t, rows.Err())
		return out
	}
	// The posting that takes it credits the 14 the period's receipts took
	// beyond its price: the 10 forgiven are taken back first, and only the 4
	// the lots paid beyond it comes back.
	require.Equal(t, []posting{{20, 10}, {-14, -10}}, postings(), "the fall is credited at the posting that takes it")
	require.Equal(t, [][]lineForgiveness{{{"images", 20, 10}}, {{"images", -14, -10}}}, receiptForgiveness(t, a, s.alice),
		"the falling line takes back what its period forgave")
	unitBalance(t, a.alpha, s.alice, "GOLD", 5, 0, 5)
	// Its late window closing changes nothing.
	a.clock.Advance(70 * 24 * time.Hour)
	postDays(t, fleet)
	require.Equal(t, []posting{{20, 10}, {-14, -10}}, postings())
	unitBalance(t, a.alpha, s.alice, "GOLD", 5, 0, 5)
}

func unitLeaseUsage(t *testing.T) {
	s, _ := unitPaymentWorld(t, 0)
	a := s.a
	imageMeter(t, a)
	_, err := a.alpha.Customers().Credit(t.Context(), []billing.CreateCreditGrantParams{{CustomerID: s.alice, Currency: "GOLD", Amount: 20, Source: "critical", SourceID: "twenty"}})
	require.NoError(t, err)
	item := billing.UsageItem{CustomerID: s.alice, Invoker: s.alice.String(), InvokerType: billing.InvokerTypeCustomer, Currency: "GOLD", EventType: "image",
		Dimensions: map[string]int64{"images": 1}, Source: "critical", SourceID: "gate"}
	undeclared := item
	undeclared.Currency, undeclared.SourceID = "SILVER", "undeclared"
	out := syncUsage(t, a.alpha, billing.SyncUsageParams{StreamID: newStream(), Usage: numbered(1, item, undeclared)})
	require.Equal(t, billing.CodeCurrencyUnsupported, refusedItem(t, out, 2).Error.Code, "a unit the merchant does not declare is refused")
	unitBalance(t, a.alpha, s.alice, "GOLD", 16, 4, 20)
}

func unitFirstBalance(t *testing.T) {
	s, _ := unitPaymentWorld(t, 0)
	a := s.a
	hold := func() pgx.Tx {
		t.Helper()
		tx, err := a.pool.Begin(t.Context())
		require.NoError(t, err)
		t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
		_, err = tx.Exec(t.Context(), "SELECT pg_advisory_xact_lock(hashtextextended($1, 0))", moneybalance.UnitsLock(a.alpha.MerchantID().UUID()))
		require.NoError(t, err)
		return tx
	}
	give := func(id string) chan error {
		done := make(chan error, 1)
		go func() {
			_, err := a.alpha.Customers().Credit(t.Context(), []billing.CreateCreditGrantParams{{CustomerID: s.alice, Currency: "GOLD", Amount: 10, Source: "critical", SourceID: id}})
			done <- err
		}()
		return done
	}
	// Alice is a customer already.
	_, err := a.alpha.Customers().Credit(t.Context(), []billing.CreateCreditGrantParams{{CustomerID: s.alice, Currency: "USD", Amount: 1_000_000, Source: "critical", SourceID: "dollar"}})
	require.NoError(t, err)
	// A settings change removing GOLD holds the units lock: the gift that
	// opens the first GOLD balance waits for it, before it locks alice, so
	// her other money waits for nothing.
	tx := hold()
	first := give("first")
	select {
	case err := <-first:
		t.Fatalf("the first GOLD balance did not wait for the units lock: %v", err)
	case <-time.After(500 * time.Millisecond):
	}
	probe, err := a.pool.Begin(t.Context())
	require.NoError(t, err)
	_, err = probe.Exec(t.Context(), "SELECT id FROM "+pgx.Identifier{a.schema, "customers"}.Sanitize()+" WHERE merchant_id = $1 AND id = $2 FOR NO KEY UPDATE NOWAIT",
		a.alpha.MerchantID().UUID(), s.alice.UUID())
	require.NoError(t, err, "the waiting gift holds no customer lock")
	require.NoError(t, probe.Rollback(t.Context()))
	require.NoError(t, tx.Rollback(t.Context()))
	select {
	case err := <-first:
		require.NoError(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("the gift did not finish once the lock was free")
	}
	var scale int
	require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT DISTINCT unit_scale FROM "+pgx.Identifier{a.schema, "credit_lots"}.Sanitize()+" WHERE merchant_id = $1 AND unit = 'GOLD'",
		a.alpha.MerchantID().UUID()).Scan(&scale))
	require.Zero(t, scale, "the lot records GOLD at the scale it was declared")

	// Once GOLD has a lot, a gift takes no lock.
	hold()
	select {
	case err := <-give("second"):
		require.NoError(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("a gift in a counted unit waited for the units lock")
	}
	unitBalance(t, a.alpha, s.alice, "GOLD", 20, 0, 20)
}

// lineForgiveness is one receipt line's meter, amount and forgiveness.
type lineForgiveness struct {
	meter            string
	amount, forgiven int64
}

// receiptForgiveness is what each of customer's usage receipts forgave, by
// line, in posting order.
func receiptForgiveness(t *testing.T, a *authorityWorld, customer billing.CustomerID) [][]lineForgiveness {
	t.Helper()
	var out [][]lineForgiveness
	for _, r := range usageReceiptRows(t, a.world, customer) {
		lines := []lineForgiveness{}
		for _, l := range r.lines {
			lines = append(lines, lineForgiveness{l.MeterKey, l.Amount, l.Forgiven})
		}
		out = append(out, lines)
	}
	return out
}

func unitInvoiceRevenue(t *testing.T) {
	s, _ := unitPaymentWorld(t, 0)
	a := s.a
	// $20 for 400 GOLD that lapse in 30 days, and €18 for 400 that last a
	// year: the dollars are drawn first.
	dollars := s.pack(t, "gold-month", "GOLD", 400, 30, unitPrice{"usd", 20_000_000, "USD"})
	euros := s.pack(t, "gold-year", "GOLD", 400, 365, unitPrice{"eur", 18_000_000, "EUR"})
	s.buy(t, dollars["usd"], 20_000_000, "buy-dollars")
	s.buy(t, euros["eur"], 18_000_000, "buy-euros")
	statue := s.item(t, "statue", catalog.OwnershipConsumable, 600, "GOLD", "statue:owned")
	passProduct, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: "pass", DisplayName: "Pass", Ownership: catalog.OwnershipConsumable, Entitlements: []string{"pass:active"}})
	require.NoError(t, err)
	pass, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: passProduct.ID, Key: "price", Currency: "GOLD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: 100, AccessDurationHours: ptr(720)}})
	require.NoError(t, err)

	invoice := func(price billing.PriceID, key string) billing.Invoice {
		t.Helper()
		status, raw := s.spend(t, price, key)
		require.Equal(t, http.StatusCreated, status, string(raw))
		o := paidCheckoutInvoice(t, s.a, raw)
		require.Equal(t, billing.InvoicePaid, o.Status)
		return o
	}

	// 600 GOLD: the 400 bought for $20, then 200 of the 400 bought for €18.
	// The statue earns, in each currency, the money its lots released, at
	// once.
	bought := invoice(statue, "statue")
	statueRevenue := func() map[string]int64 {
		return map[string]int64{"USD": revenueIn(t, a.alpha, window(a.world), "USD")["one_time_revenue"], "EUR": revenueIn(t, a.alpha, window(a.world), "EUR")["one_time_revenue"]}
	}
	require.Equal(t, map[string]int64{"USD": 20_000_000, "EUR": 9_000_000}, statueRevenue())
	// Recording the invoice's service again changes nothing.
	reapplyInvoice(t, a, bought.ID)
	require.Equal(t, map[string]int64{"USD": 20_000_000, "EUR": 9_000_000}, statueRevenue())

	// A 30-day pass of 100 GOLD is €4.50 of the euro lot, recognised over
	// its 30 days.
	invoice(pass.ID, "pass")
	require.Positive(t, held(t, a.alpha, "deferred_revenue", "EUR", window(a.world)), "recognised as the pass runs")
	fleet := startFleet(t, a.world)
	a.clock.Advance(31 * 24 * time.Hour)
	runRegistered(t, fleet, "openrails.billing_pass", 1)
	require.Zero(t, held(t, a.alpha, "deferred_revenue", "EUR", window(a.world)), "all of it once the pass ends")
	require.Equal(t, map[string]int64{"one_time_revenue": 20_000_000}, revenueIn(t, a.alpha, window(a.world), "USD"))
	require.Equal(t, map[string]int64{"one_time_revenue": 13_500_000}, revenueIn(t, a.alpha, window(a.world), "EUR"), "the statue's €9 and the pass's €4.50")
	require.EqualValues(t, 4_500_000, held(t, a.alpha, "deferred_revenue_credit", "EUR", window(a.world)), "100 GOLD left of the euro lot")
	require.Zero(t, held(t, a.alpha, "deferred_revenue_credit", "USD", window(a.world)))

	// The lots, their movements and the lines' service move with a billing
	// archive.
	archive := archiveBytes(t, a.alpha)
	_, restored := archiveTarget(t, a.world)
	_, err = importArchive(t.Context(), restored, bytes.NewReader(archive))
	require.NoError(t, err)
	moved, err := invoke[*billing.ListPage[billing.CreditGrant]](t.Context(), restored, "ListCreditGrants", billing.CreditGrantListParams{CustomerID: s.alice, Currency: "GOLD"})
	require.NoError(t, err)
	require.Len(t, moved.Items, 2)
}

// reapplyInvoice records a completed invoice's service again.
func reapplyInvoice(t *testing.T, a *authorityWorld, invoice billing.InvoiceID) {
	t.Helper()
	require.NoError(t, booksTx(t, a.world, func(ctx context.Context, q *gen.Queries) error {
		return servicelog.Record(ctx, q, a.alpha.MerchantID().UUID(), invoice.UUID(), nil)
	}))
}

// packCharge is the card charge Stripe made last, and its payment intent.
func packCharge(t *testing.T, p *providerLedger) (charge, intent string) {
	t.Helper()
	for _, effect := range p.effects(t) {
		if effect.Kind == "charge" && effect.ID != "" {
			charge, intent = effect.ID, effect.Operation
		}
	}
	require.NotEmpty(t, charge)
	return charge, intent
}

// stripeEvent delivers one of Stripe's notices to alpha.
func stripeEvent(t *testing.T, a *authorityWorld, id, kind string, object stripemock.Object) {
	t.Helper()
	body := stripeNotice(t, id, kind, object)
	status, out := callback(t, a, "acct_e2e", body, stripeSignature(body, "whsec_critical_fixture"))
	require.Equal(t, http.StatusOK, status, out)
}

// unitPass prices a 30-day pass in GOLD and buys it from alice's balance.
func unitPass(t *testing.T, s *unitShop, gold int64) billing.InvoiceID {
	t.Helper()
	product, err := invoke[*billing.Product](t.Context(), s.a.alpha, "CreateProduct", billing.CreateProductParams{Key: "pass", DisplayName: "Pass", Ownership: catalog.OwnershipConsumable, Entitlements: []string{"pass:active"}})
	require.NoError(t, err)
	price, err := invoke[*billing.Price](t.Context(), s.a.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: product.ID, Key: "price", Currency: "GOLD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: gold, AccessDurationHours: ptr(720)}})
	require.NoError(t, err)
	status, raw := s.spend(t, price.ID, "pass")
	require.Equal(t, http.StatusCreated, status, string(raw))
	invoice := paidCheckoutInvoice(t, s.a, raw)
	return invoice.ID
}

func unitPackChargeback(t *testing.T) {
	// A reversal is a payment, never dated ahead of the database's clock: the
	// clock starts far enough back to advance through the pass.
	s, p := unitPaymentWorld(t, 40*24*time.Hour)
	a := s.a
	dollars := s.pack(t, "gold-400", "GOLD", 400, 365, unitPrice{"usd", 20_000_000, "USD"})
	s.buy(t, dollars["usd"], 20_000_000, "buy-gold")
	// A 30-day pass of 200 GOLD is $10 of the pack, recognised over its window.
	unitPass(t, s, 200)
	require.Positive(t, held(t, a.alpha, "deferred_revenue", "USD", window(a.world)))

	// Halfway through, a $15 chargeback of the pack: the 200 GOLD left are
	// $10 of it, returned out of the lot's deferral; the other $5 is what the
	// lot's spent units earned, taken as chargebacks. The pass keeps its $10.
	a.clock.Advance(15 * 24 * time.Hour)
	charge, intent := packCharge(t, p)
	dispute := stripemock.Object{"id": "dp_pass", "object": "dispute", "amount": 1500, "currency": "usd", "charge": charge, "payment_intent": intent, "status": "needs_response", "reason": "fraudulent"}
	stripeEvent(t, a, "evt_pass_dispute", "charge.dispute.created", dispute)
	unitBalance(t, a.alpha, s.alice, "GOLD", 0, 0, 0)
	require.EqualValues(t, -5_000_000, revenueIn(t, a.alpha, window(a.world), "USD")["chargebacks"], "the consumed share is contra at the chargeback")
	require.Zero(t, held(t, a.alpha, "deferred_revenue_credit", "USD", window(a.world)))

	// Winning the dispute five days later gives the $5 back to chargebacks;
	// the units it withdrew stay withdrawn.
	a.clock.Advance(5 * 24 * time.Hour)
	dispute["status"] = "won"
	stripeEvent(t, a, "evt_pass_dispute_won", "charge.dispute.closed", dispute)
	require.Zero(t, revenueIn(t, a.alpha, window(a.world), "USD")["chargebacks"])

	// The pass earns its $10 by its end.
	fleet := startFleet(t, a.world)
	a.clock.Advance(11 * 24 * time.Hour)
	runRegistered(t, fleet, "openrails.billing_pass", 1)
	require.Equal(t, map[string]int64{"one_time_revenue": 10_000_000}, revenueIn(t, a.alpha, window(a.world), "USD"))
	require.Zero(t, held(t, a.alpha, "deferred_revenue", "USD", window(a.world)))
	require.Zero(t, held(t, a.alpha, "deferred_revenue_credit", "USD", window(a.world)))
}

func unitPackRefund(t *testing.T) {
	// A reversal is a payment, never dated ahead of the database's clock: the
	// clock starts far enough back to advance through the pass.
	s, p := unitPaymentWorld(t, 20*24*time.Hour)
	a := s.a
	dollars := s.pack(t, "gold-400", "GOLD", 400, 365, unitPrice{"usd", 20_000_000, "USD"})
	s.buy(t, dollars["usd"], 20_000_000, "buy-gold")
	unitPass(t, s, 200)

	// Halfway through, $15 is refunded at Stripe's dashboard: it takes the
	// 200 GOLD left and $5 of what the lot's spent units earned, as a refund.
	a.clock.Advance(15 * 24 * time.Hour)
	charge, intent := packCharge(t, p)
	stripeEvent(t, a, "evt_pass_refund", "refund.created", stripemock.Object{"id": "re_pass", "object": "refund", "amount": int64(1500), "currency": "usd",
		"charge": charge, "payment_intent": intent, "status": "succeeded", "reason": "requested_by_customer", "metadata": map[string]string{}})
	unitBalance(t, a.alpha, s.alice, "GOLD", 0, 0, 0)
	got := revenueIn(t, a.alpha, window(a.world), "USD")
	require.EqualValues(t, -5_000_000, got["refunds"], "the consumed share against refunds")
	require.Zero(t, got["chargebacks"], "not chargebacks")

	// The pass ends: it earns its $10; the refund's $5 stays contra.
	a.clock.Advance(16 * 24 * time.Hour)
	runRegistered(t, startFleet(t, a.world), "openrails.billing_pass", 1)
	require.Equal(t, map[string]int64{"one_time_revenue": 10_000_000, "refunds": -5_000_000}, revenueIn(t, a.alpha, window(a.world), "USD"))
	require.Zero(t, held(t, a.alpha, "deferred_revenue_credit", "USD", window(a.world)))
}

func unitChargebackSplit(t *testing.T) {
	// A reversal is a payment, never dated ahead of the database's clock: the
	// clock starts far enough back to advance through the pass.
	s, p := unitPaymentWorld(t, 20*24*time.Hour)
	a := s.a
	imageMeter(t, a)
	dollars := s.pack(t, "gold-400", "GOLD", 400, 365, unitPrice{"usd", 20_000_000, "USD"})
	s.buy(t, dollars["usd"], 20_000_000, "buy-gold")
	// 25 images at 4 GOLD, $5 of the pack, are usage; the pass, posted a
	// second later, draws 200 GOLD, $10, after the usage.
	useImages(t, a, s.alice, "images", 25)
	a.clock.Advance(time.Second)
	unitPass(t, s, 200)
	unitBalance(t, a.alpha, s.alice, "GOLD", 100, 0, 100)

	// The whole $20 charged back: $5 for the 100 GOLD left, out of the lot's
	// deferral, and $15 for what the lot spent, contra at the chargeback: the
	// images' $5 and the pass's $10 alike.
	a.clock.Advance(15 * 24 * time.Hour)
	charge, intent := packCharge(t, p)
	stripeEvent(t, a, "evt_split_dispute", "charge.dispute.created", stripemock.Object{"id": "dp_split", "object": "dispute", "amount": 2000, "currency": "usd",
		"charge": charge, "payment_intent": intent, "status": "needs_response", "reason": "fraudulent"})
	require.EqualValues(t, -15_000_000, revenueIn(t, a.alpha, window(a.world), "USD")["chargebacks"])
	require.Zero(t, held(t, a.alpha, "deferred_revenue_credit", "USD", window(a.world)))

	// The pass earns its $10 by its end: the pack's money nets to nothing.
	a.clock.Advance(16 * 24 * time.Hour)
	runRegistered(t, startFleet(t, a.world), "openrails.billing_pass", 1)
	require.Equal(t, map[string]int64{"usage_revenue": 5_000_000, "one_time_revenue": 10_000_000, "chargebacks": -15_000_000}, revenueIn(t, a.alpha, window(a.world), "USD"),
		"the images' $5 and the pass's $10, both charged back")
	require.Zero(t, netRevenueIn(t, a.alpha, window(a.world), "USD"))
}

func unitChargebackOneCurrency(t *testing.T) {
	s, p := unitPaymentWorld(t, 0)
	a := s.a
	// $20 for 400 GOLD lasting 300 days, then €18 for 400 lasting a year:
	// the dollars are drawn first.
	dollars := s.pack(t, "gold-dollars", "GOLD", 400, 300, unitPrice{"usd", 20_000_000, "USD"})
	euros := s.pack(t, "gold-euros", "GOLD", 400, 365, unitPrice{"eur", 18_000_000, "EUR"})
	s.buy(t, dollars["usd"], 20_000_000, "buy-dollars")
	s.buy(t, euros["eur"], 18_000_000, "buy-euros")
	statue := s.item(t, "statue", catalog.OwnershipConsumable, 600, "GOLD", "statue:owned")
	status, raw := s.spend(t, statue, "statue")
	require.Equal(t, http.StatusCreated, status, string(raw))
	paidCheckoutInvoice(t, s.a, raw)
	require.Equal(t, map[string]int64{"one_time_revenue": 20_000_000}, revenueIn(t, a.alpha, window(a.world), "USD"))
	require.Equal(t, map[string]int64{"one_time_revenue": 9_000_000}, revenueIn(t, a.alpha, window(a.world), "EUR"))

	// The euro pack charged back: €9 for the 200 GOLD left, and the €9 its
	// other 200 paid for the statue, contra in euros alone.
	charge, intent := packCharge(t, p)
	stripeEvent(t, a, "evt_euro_dispute", "charge.dispute.created", stripemock.Object{"id": "dp_euro", "object": "dispute", "amount": 1800, "currency": "eur",
		"charge": charge, "payment_intent": intent, "status": "needs_response", "reason": "fraudulent"})
	unitBalance(t, a.alpha, s.alice, "GOLD", 0, 0, 0)
	require.Equal(t, map[string]int64{"one_time_revenue": 20_000_000}, revenueIn(t, a.alpha, window(a.world), "USD"), "the dollar lot's money stands")
	require.Equal(t, map[string]int64{"one_time_revenue": 9_000_000, "chargebacks": -9_000_000}, revenueIn(t, a.alpha, window(a.world), "EUR"))
}

func unitGiftInvoice(t *testing.T) {
	s, _ := unitPaymentWorld(t, 0)
	a := s.a
	statue := s.item(t, "statue", catalog.OwnershipConsumable, 100, "GOLD", "statue:owned")
	_, err := a.alpha.Customers().Credit(t.Context(), []billing.CreateCreditGrantParams{{CustomerID: s.alice, Currency: "GOLD", Amount: 100, Source: "critical", SourceID: "gift"}})
	require.NoError(t, err)
	status, raw := s.spend(t, statue, "statue")
	require.Equal(t, http.StatusCreated, status, string(raw))
	invoice := paidCheckoutInvoice(t, s.a, raw)
	require.Equal(t, billing.InvoicePaid, invoice.Status)
	require.Empty(t, revenueIn(t, a.alpha, window(a.world), "USD"), "given units carry no money to recognise")
	require.Zero(t, held(t, a.alpha, "deferred_revenue", "USD", window(a.world)))
	require.Contains(t, hostCLI(t, a.world, "balance-audit", "--merchant", "id:"+a.alpha.MerchantID().String()), "Balance integrity OK")
}

func unitLineReleases(t *testing.T) {
	s, p := unitPaymentWorld(t, 0)
	a := s.a
	dollars := s.pack(t, "gold-400", "GOLD", 400, 365, unitPrice{"usd", 20_000_000, "USD"})
	s.buy(t, dollars["usd"], 20_000_000, "buy-gold")
	statue := s.item(t, "statue", catalog.OwnershipConsumable, 100, "GOLD", "statue:owned")
	status, raw := s.spend(t, statue, "statue")
	require.Equal(t, http.StatusCreated, status, string(raw))
	// 100 GOLD of $20 for 400: the statue earns $5 at once.
	require.Equal(t, map[string]int64{"one_time_revenue": 5_000_000}, revenueIn(t, a.alpha, window(a.world), "USD"))
	require.EqualValues(t, 15_000_000, held(t, a.alpha, "deferred_revenue_credit", "USD", window(a.world)))

	// A $16 chargeback of the pack withdraws the 300 GOLD left, $15 out of
	// the lot's deferral; the other $1 is the statue's money, contra at the
	// chargeback. The statue's own revenue stands.
	charge, intent := packCharge(t, p)
	stripeEvent(t, a, "evt_statue_dispute", "charge.dispute.created", stripemock.Object{"id": "dp_statue", "object": "dispute", "amount": 1600, "currency": "usd",
		"charge": charge, "payment_intent": intent, "status": "needs_response", "reason": "fraudulent"})
	unitBalance(t, a.alpha, s.alice, "GOLD", 0, 0, 0)
	require.Equal(t, map[string]int64{"one_time_revenue": 5_000_000, "chargebacks": -1_000_000}, revenueIn(t, a.alpha, window(a.world), "USD"))
	require.Zero(t, held(t, a.alpha, "deferred_revenue_credit", "USD", window(a.world)))
	require.Contains(t, hostCLI(t, a.world, "balance-audit", "--merchant", "id:"+a.alpha.MerchantID().String()), "Balance integrity OK")
}
