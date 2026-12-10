//go:build integration

package critical_test

import (
	"context"
	"encoding/json"
	"fmt"
	"math/big"
	"net/http"
	"net/url"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/embedded"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/entitlements"
	"github.com/open-rails/openrails/internal/modules/invoices/observed"
	"github.com/open-rails/openrails/internal/servicelog"
	"github.com/open-rails/openrails/internal/stripemock"
)

// TestRevenueRecognition is journey J41: a paid line's service earns its
// money on read, as each accounting month ends, at each change to its money
// and at its end.
func TestRevenueRecognition(t *testing.T) {
	t.Run("OR-J41-S01/a-monthly-plan-bought-mid-month-recognises-at-the-boundary-and-the-end", func(t *testing.T) {
		start := nextYearly(time.Date(2026, time.June, 15, 12, 0, 0, 0, time.UTC), 1)
		y := start.Year()
		a, provider := newPaymentWorld(t, atClock(start))
		price := calendarPrice(t, a, "monthly", amount("10 USD"), 1)
		invoice := buy(t, a, provider, "monthly-plan", []billing.LineParams{{PriceID: price}}, 10_000_000)
		line, payment := invoice.Lines[0].ID.UUID(), invoice.Payment.PaymentID.UUID()
		same(t, &lineService{Starts: start, Ends: start.AddDate(0, 1, 0)}, serviceOf(t, a.world, line), "the period paid is the service sold")

		var psp uuid.UUID
		var paidAt time.Time
		require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT psp_id, occurred_at FROM "+booksTable(a.world, "payments")+" WHERE merchant_id=$1 AND id=$2", a.alpha.MerchantID().UUID(), payment).Scan(&psp, &paidAt))
		require.Equal(t, map[string]int64{"psp_" + psp.String(): 10_000_000}, keyed(t, metricTable(t, a.alpha, billing.QueryMetricsParams{Measures: []string{"cash"}, By: []string{"psp"},
			Range: instants(paidAt.Add(-time.Hour), paidAt.Add(time.Hour)), Filters: map[string][]string{"cash_kind": {"payment"}}}), "cash", "psp"), "the cash is its PSP's")
		require.Empty(t, revenueByMonth(t, a.alpha, time.UTC, isoDay(y, time.June, 1), isoDay(y, time.June, 30), "USD"), "nothing is earned before the clock reaches June's end")
		require.EqualValues(t, 10_000_000, heldAsDayEnds(t, a.alpha, "deferred_revenue", "USD", isoDay(y, time.June, 30)))

		// Midnight on 1 July ends June: 15.5 of the period's 30 days, dated
		// the last instant of June.
		fleet := startFleet(t, a.world)
		passAt(t, a, fleet, time.Date(y, time.July, 1, 1, 0, 0, 0, time.UTC))
		require.Equal(t, map[string]int64{isoMonth(y, time.June) + "|subscription_revenue": 5_166_666}, revenueByMonth(t, a.alpha, time.UTC, isoDay(y, time.June, 1), isoDay(y, time.June, 30), "USD"))
		require.EqualValues(t, 4_833_334, heldAsDayEnds(t, a.alpha, "deferred_revenue", "USD", isoDay(y, time.June, 30)), "July's share is deferred as June ends")

		// The period's end earns the rest.
		end := start.AddDate(0, 1, 0)
		passAt(t, a, fleet, end.Add(time.Hour))
		require.Equal(t, map[string]int64{isoMonth(y, time.June) + "|subscription_revenue": 5_166_666, isoMonth(y, time.July) + "|subscription_revenue": 4_833_334},
			revenueByMonth(t, a.alpha, time.UTC, isoDay(y, time.June, 1), isoDay(y, time.July, 31), "USD"))
		require.Zero(t, heldAsDayEnds(t, a.alpha, "deferred_revenue", "USD", isoDay(y, time.July, 31)))
	})

	t.Run("OR-J41-S02/an-annual-calendar-plan-recognises-a-twelfth-a-month-and-a-zone-boundary-follows-dst", func(t *testing.T) {
		// Bought at midnight on 1 January of a leap year in UTC: each month a
		// twelfth, leap February included.
		start := nextYearly(time.Date(2024, time.January, 1, 0, 0, 0, 0, time.UTC), 4)
		leap := start.Year()
		a, provider := newPaymentWorld(t, atClock(start))
		price := calendarPrice(t, a, "annual", amount("120 USD"), 12)
		invoice := buy(t, a, provider, "annual-plan", []billing.LineParams{{PriceID: price}}, 120_000_000)
		same(t, &lineService{Starts: start, Ends: start.AddDate(1, 0, 0)}, serviceOf(t, a.world, invoice.Lines[0].ID.UUID()))
		fleet := startFleet(t, a.world)
		passAt(t, a, fleet, time.Date(leap, time.March, 1, 1, 0, 0, 0, time.UTC))
		require.Equal(t, map[string]int64{isoMonth(leap, time.January) + "|subscription_revenue": 10_000_000, isoMonth(leap, time.February) + "|subscription_revenue": 10_000_000},
			revenueByMonth(t, a.alpha, time.UTC, isoDay(leap, time.January, 1), isoDay(leap, time.February, 29), "USD"), "a twelfth a month, leap February included")
		require.EqualValues(t, 100_000_000, heldAsDayEnds(t, a.alpha, "deferred_revenue", "USD", isoDay(leap, time.February, 29)))

		// In New York the April boundary is midnight EDT, an hour before the
		// period bought at midnight EST ends.
		ny, err := time.LoadLocation("America/New_York")
		require.NoError(t, err)
		bought := nextYearly(time.Date(2026, time.March, 1, 0, 0, 0, 0, ny), 1)
		y := bought.Year()
		n, nprovider := newPaymentWorld(t, atClock(bought), func(w *world) {
			alpha := cfgMerchant(w.cfg, "alpha")
			alpha.Accounting = &billing.AccountingSettings{Timezone: "America/New_York"}
			setCfgMerchant(&w.cfg, "alpha", alpha)
		})
		monthly := calendarPrice(t, n, "monthly", amount("10 USD"), 1)
		norder := buy(t, n, nprovider, "new-york-plan", []billing.LineParams{{PriceID: monthly}}, 10_000_000)
		ends := bought.UTC().AddDate(0, 1, 0)
		same(t, &lineService{Starts: bought.UTC(), Ends: ends}, serviceOf(t, n.world, norder.Lines[0].ID.UUID()), "a calendar period runs in UTC")
		april := time.Date(y, time.April, 1, 0, 0, 0, 0, ny).UTC()
		require.Equal(t, isoDay(y, time.April, 1)+"T04:00:00Z", april.Format(time.RFC3339))
		nfleet := startFleet(t, n.world)
		passAt(t, n, nfleet, april.Add(30*time.Minute))
		passAt(t, n, nfleet, ends.Add(30*time.Minute))
		require.Equal(t, map[string]int64{isoMonth(y, time.March) + "|subscription_revenue": 9_986_559, isoMonth(y, time.April) + "|subscription_revenue": 13_441},
			revenueByMonth(t, n.alpha, ny, isoDay(y, time.March, 1), isoDay(y, time.April, 30), "USD"), "743 of 744 hours fall in New York's March")
		days := map[string]int64{}
		for _, row := range metricTable(t, n.alpha, billing.QueryMetricsParams{Measures: []string{"recognized_revenue"}, By: []string{"time"}, Grain: "day",
			Range: &billing.MetricsRange{From: isoDay(y, time.March, 30), To: isoDay(y, time.April, 1)}, Filters: map[string][]string{"currency": {"USD"}}}) {
			at, err := time.Parse(time.RFC3339, fmt.Sprint(row["time"]))
			require.NoError(t, err)
			if v := whole(t, row["recognized_revenue"]); v != 0 {
				days[at.In(ny).Format(time.DateOnly)] = v
			}
		}
		require.Equal(t, map[string]int64{isoDay(y, time.March, 31): 9_986_559, isoDay(y, time.April, 1): 13_441}, days, "each recognition on the day before its boundary")
		require.EqualValues(t, 13_441, heldAsDayEnds(t, n.alpha, "deferred_revenue", "USD", isoDay(y, time.March, 31)))
	})

	t.Run("OR-J41-S03/lifetime-access-at-once-a-pass-ratable-and-seats-funded-per-seat", func(t *testing.T) {
		start := nextYearly(time.Date(2026, time.May, 10, 10, 0, 0, 0, time.UTC), 1)
		y := start.Year()
		a, provider := newPaymentWorld(t, atClock(start))
		lifetime := oneOffPrice(t, a, "lifetime", amount("25 USD"), nil)
		pass := oneOffPrice(t, a, "pass", amount("9 USD"), ptr(720))
		team, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: "team", DisplayName: "Team", Entitlements: []string{"team:member"}})
		require.NoError(t, err)
		seat, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: team.ID, Key: "team-month", Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(4_000_000),
			BillingIntervalHours: ptr(720), AccessDurationHours: ptr(720), Quantity: &catalog.Quantity{Min: 1, Max: 5}}})
		require.NoError(t, err)

		owned := buy(t, a, provider, "lifetime", []billing.LineParams{{PriceID: lifetime}}, 25_000_000)
		bought := buy(t, a, provider, "pass", []billing.LineParams{{PriceID: pass}}, 9_000_000)
		seats := buy(t, a, provider, "seats", []billing.LineParams{{PriceID: seat.ID, Quantity: ptr(3)}}, 12_000_000)

		// Lifetime access is delivered at once; a pass is earned over its
		// access window; seats over their period, funded per seat.
		ls := serviceOf(t, a.world, owned.Lines[0].ID.UUID())
		require.NotNil(t, ls)
		sameInstant(t, ls.Starts, ls.Ends, "delivery at once")
		require.NotNil(t, bought.Lines[0].EntitlementGrantID)
		same(t, &lineService{Starts: start, Ends: start.Add(720 * time.Hour)}, serviceOf(t, a.world, bought.Lines[0].ID.UUID()))
		same(t, &lineService{Starts: start, Ends: start.Add(720 * time.Hour)}, serviceOf(t, a.world, seats.Lines[0].ID.UUID()))

		// 518 of 720 hours fall in May.
		june := time.Date(y, time.June, 1, 0, 0, 0, 0, time.UTC)
		fleet := startFleet(t, a.world)
		passAt(t, a, fleet, june.Add(time.Hour))
		may := isoMonth(y, time.May)
		require.Equal(t, map[string]int64{may + "|one_time_revenue": 31_475_000, may + "|subscription_revenue": 8_633_333},
			revenueByMonth(t, a.alpha, time.UTC, isoDay(y, time.May, 1), isoDay(y, time.May, 31), "USD"), "lifetime whole, the pass and the seats 518 of 720 hours")
		require.EqualValues(t, 5_891_667, heldAsDayEnds(t, a.alpha, "deferred_revenue", "USD", isoDay(y, time.May, 31)), "the pass's 2.525 and the seats' 3.366667")
	})

	t.Run("OR-J41-S04/provider-bills-recognise-their-service-and-non-cash-settlement-is-a-revenue-adjustment", func(t *testing.T) {
		w := newWorld(t)
		start := time.Date(2026, time.August, 3, 0, 0, 0, 0, time.UTC)
		end := start.Add(720 * time.Hour)
		now := start.Add(time.Hour)
		product, err := invoke[*billing.Product](t.Context(), w.alpha, "CreateProduct", billing.CreateProductParams{Key: "plan", DisplayName: "Plan", Entitlements: []string{"plan:member"}})
		require.NoError(t, err)
		_, err = invoke[*billing.Price](t.Context(), w.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: product.ID, Key: "plan-month", Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(20_000_000), BillingIntervalHours: ptr(720), AccessDurationHours: ptr(720)}})
		require.NoError(t, err)
		priceID := priceUUID(t, w, product.ID.UUID())
		plan := observed.Line{PriceID: &priceID, ProductID: ptr(product.ID.UUID()), Description: "Plan", Quantity: ptr(1), BillingIntervalHours: ptr(720)}
		type rebill struct {
			rail, policy, owner, currency string
			total, cash, nonCash          int64
			lines                         []observed.Line
		}
		withAmount := func(l observed.Line, amount int64) observed.Line {
			l.UnitAmount, l.Amount = amount, amount
			return l
		}
		cash := map[string]int64{}
		for _, r := range []rebill{
			// A Stripe invoice: 20.00 less a 2.00 provider discount plus 1.00
			// of tax, 3.00 of it paid from the customer's Stripe balance. The
			// tax is no revenue.
			{rail: "stripe", policy: "provider", owner: observed.OwnerProvider, currency: "USD", total: 19_000_000, cash: 16_000_000, nonCash: 3_000_000,
				lines: []observed.Line{withAmount(plan, 20_000_000), {Source: "provider_adjustment", Description: "Stripe invoice discount", Amount: -2_000_000},
					{Source: "provider_adjustment", Description: "Stripe invoice tax", UnitAmount: 1_000_000, Amount: 1_000_000}}},
			{rail: "nmi", policy: "nmi_schedule", owner: observed.OwnerNMISchedule, currency: "USD", total: 10_000_000, cash: 10_000_000,
				lines: []observed.Line{withAmount(plan, 10_000_000)}},
			{rail: "ccbill", policy: "provider", owner: observed.OwnerProvider, currency: "USD", total: 10_000_000, cash: 10_000_000,
				lines: []observed.Line{withAmount(plan, 10_000_000)}},
			// A Solana pull in USDC, its scale six decimals.
			{rail: "solana", policy: "engine", owner: observed.OwnerEngine, currency: "USDC", total: 9_990_000, cash: 9_990_000,
				lines: []observed.Line{withAmount(plan, 9_990_000)}},
		} {
			psp := railPSP(t, w, r.rail)
			// A customer holds one subscription to a product: one each.
			customer := uuid.New()
			sub := fixtureSubscription(t, w, customer, product.ID.UUID(), priceID, psp, r.rail, r.policy, start, end, nil)
			settlement := "cash"
			if r.nonCash > 0 {
				settlement = "mixed"
			}
			transaction := r.rail + "-rebill-" + start.Format("20060102")
			result := recordBill(t, w, observed.Bill{
				PSPID: psp, CustomerID: customer, SubscriptionID: &sub, Owner: r.owner, Kind: "renewal",
				SourceKind: r.rail + "_rebill", SourceKey: transaction, Currency: r.currency, Total: r.total,
				PeriodStart: start, PeriodEnd: end, DueAt: start, Lines: r.lines,
				Payment: &gen.BillingPayment{CustomerID: customer, SubscriptionID: &sub, Rail: new(r.rail), TransactionID: transaction,
					Amount: r.cash, Currency: r.currency, OccurredAt: now},
				Settled: true, SettlementSource: settlement,
			}, now)
			require.True(t, result.Completed, r.rail)
			same(t, []lineService{{Starts: start, Ends: end}}, invoiceServices(t, w, result.Invoice.ID), "%s: the plan sells the period; the adjustments sell none", r.rail)
			cash["psp_"+psp.String()] = r.cash
		}
		applied := instants(now.Add(-time.Hour), now.Add(time.Hour))
		require.Equal(t, cash, keyed(t, metricTable(t, w.alpha, billing.QueryMetricsParams{Measures: []string{"cash"}, By: []string{"psp"}, Range: applied,
			Filters: map[string][]string{"cash_kind": {"payment"}}}), "cash", "psp"), "each PSP's cash in its own currency")
		// An hour of each period is earned at payment: Stripe's 18.00 (20.00
		// less the discount, its 3.00 non-cash included), the others' whole.
		require.Equal(t, map[string]int64{"subscription_revenue": 25_000 + 13_888 + 13_888, "revenue_adjustments": -3_000_000}, revenueIn(t, w.alpha, applied, "USD"),
			"the Stripe balance's non-cash settlement is an adjustment")
		require.Equal(t, map[string]int64{"subscription_revenue": 13_875}, revenueIn(t, w.alpha, applied, "USDC"))
	})

	t.Run("OR-J41-S05/a-seat-increase-defers-its-charge-over-the-rest-of-the-period", func(t *testing.T) {
		start := nextYearly(time.Date(2026, time.August, 12, 6, 0, 0, 0, time.UTC), 1)
		y := start.Year()
		a, provider := newPaymentWorld(t, atClock(start))
		team, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: "team", DisplayName: "Team", Entitlements: []string{"team:member"}})
		require.NoError(t, err)
		seat, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: team.ID, Key: "team-day", Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(10_000_000),
			BillingIntervalHours: ptr(24), AccessDurationHours: ptr(24), Quantity: &catalog.Quantity{Min: 1, Max: 5}}})
		require.NoError(t, err)
		invoice := buy(t, a, provider, "team", []billing.LineParams{{PriceID: seat.ID, Quantity: ptr(1)}}, 10_000_000)
		sub := *invoice.Lines[0].SubscriptionID

		// Two more seats half way through the day: 2 × 10.00 × 12/24.
		accepted := start.Add(12 * time.Hour)
		a.clock.advanceTo(accepted)
		status, raw := a.request(t, http.MethodPost, "/v1/me/subscriptions/"+sub.String()+"/change", a.aliceToken, map[string]any{"quantity": 3}, map[string]string{"Idempotency-Key": "more-seats"})
		require.Equal(t, http.StatusOK, status, string(raw))
		var added billing.SubscriptionChange
		require.NoError(t, json.Unmarshal(raw, &added))
		require.Equal(t, "succeeded", added.Status, string(raw))
		require.Equal(t, decUSD(10_000_000), added.AmountDueNow)
		end := start.Add(24 * time.Hour)
		same(t, []lineService{{Starts: start, Ends: end}, {Starts: accepted, Ends: end}}, subscriptionServices(t, a.world, sub.UUID()),
			"the added seats' charge is earned over what is left of the period")
		require.EqualValues(t, 20_000_000, heldAsDayEnds(t, a.alpha, "deferred_revenue", "USD", isoDay(y, time.August, 12)), "both charges wait for the period's end")

		fleet := startFleet(t, a.world)
		passAt(t, a, fleet, end.Add(30*time.Minute))
		require.Equal(t, map[string]int64{isoMonth(y, time.August) + "|subscription_revenue": 20_000_000}, revenueByMonth(t, a.alpha, time.UTC, isoDay(y, time.August, 1), isoDay(y, time.August, 31), "USD"))
		require.Zero(t, heldAsDayEnds(t, a.alpha, "deferred_revenue", "USD", isoDay(y, time.August, 13)))
	})

	t.Run("OR-J41-S07/an-external-payment-pays-its-bill-and-a-payment-beyond-the-bill-earns-nothing", func(t *testing.T) {
		a, p := newPaymentWorld(t)
		customer := billing.CustomerID(uuid.MustParse(a.alice.ID))
		invoice := unpaidSale(t, a, p, customer, "external-invoice")
		_, err := invoke[*billing.Payment](t.Context(), a.alpha, "RecordExternalPayment", billing.RecordExternalPaymentParams{InvoiceID: invoice.ID, Amount: decUSD(30_000_000), TransactionID: "bank-receipt-0001"})
		require.NoError(t, err)
		sold := serviceOf(t, a.world, invoice.Lines[0].ID.UUID())
		require.NotNil(t, sold)
		sameInstant(t, sold.Starts, sold.Ends, "delivered at once")
		require.Equal(t, map[string]int64{"one_time_revenue": 30_000_000}, revenueIn(t, a.alpha, window(a.world), "USD"), "money received outside OpenRails pays its bill")

		// A provider bill paid twice: the second capture is beyond it.
		var psp uuid.UUID
		require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT id FROM "+booksTable(a.world, "psps")+" WHERE merchant_id=$1 AND rail='stripe'", a.alpha.MerchantID().UUID()).Scan(&psp))
		sale := invoice.Lines[0]
		salePrice := priceUUID(t, a.world, sale.ProductID.UUID())
		now := a.clock.Now().UTC().Truncate(time.Microsecond)
		bill := func(transaction string) observed.Bill {
			return observed.Bill{PSPID: psp, CustomerID: customer.UUID(), Owner: observed.OwnerProvider, Kind: "purchase", SourceKind: "provider_purchase", SourceKey: "twice-paid",
				Currency: "USD", Total: 10_000_000, Lines: []observed.Line{{PriceID: &salePrice, ProductID: ptr(sale.ProductID.UUID()), Description: "Sale", Quantity: ptr(1), UnitAmount: 10_000_000, Amount: 10_000_000}},
				Payment: &gen.BillingPayment{CustomerID: customer.UUID(), Rail: new(string(models.RailStripe)), TransactionID: transaction, Amount: 10_000_000, Currency: "USD",
					OccurredAt: now},
				Settled: true, SettlementSource: "cash"}
		}
		paid := recordBill(t, a.world, bill("ch_twice_first"), now)
		require.True(t, paid.Completed)
		again := recordBill(t, a.world, bill("ch_twice_second"), now)
		require.True(t, again.PaymentCreated)
		require.False(t, again.Completed)
		require.Equal(t, map[string]int64{"one_time_revenue": 40_000_000}, revenueIn(t, a.alpha, window(a.world), "USD"),
			"the remitted sale and the provider's sale once: the second capture is applied to nothing")
	})

	t.Run("OR-J41-S08/an-immediate-cancellation-without-a-refund-forfeits-the-remainder", func(t *testing.T) {
		start := nextYearly(time.Date(2026, time.September, 10, 8, 0, 0, 0, time.UTC), 1)
		y := start.Year()
		a, provider := newPaymentWorld(t, atClock(start))
		sub := buyMembership(t, a, a.alpha, provider, 24)
		same(t, []lineService{{Starts: start, Ends: start.Add(24 * time.Hour)}}, subscriptionServices(t, a.world, sub.ID.UUID()))

		canceled := start.Add(6 * time.Hour)
		a.clock.advanceTo(canceled)
		_, err := a.alpha.Subscriptions().Cancel(t.Context(), sub.ID, billing.CancelSubscriptionParams{Reason: "Ended by the merchant", RevokeAccess: true})
		require.NoError(t, err)
		same(t, []lineService{{Starts: start, Ends: start.Add(24 * time.Hour), Ended: &canceled}}, subscriptionServices(t, a.world, sub.ID.UUID()),
			"the line's service ends with the subscription")

		// Six hours earned and the rest forfeited, at the end.
		fleet := startFleet(t, a.world)
		passAt(t, a, fleet, canceled.Add(time.Hour))
		require.Equal(t, map[string]int64{isoMonth(y, time.September) + "|subscription_revenue": 10_000_000}, revenueByMonth(t, a.alpha, time.UTC, isoDay(y, time.September, 1), isoDay(y, time.September, 30), "USD"))
		require.Zero(t, heldAsDayEnds(t, a.alpha, "deferred_revenue", "USD", isoDay(y, time.September, 10)))
	})

	t.Run("OR-J41-S09/a-usage-invoices-payment-settles-what-is-owed", func(t *testing.T) {
		for _, collection := range []string{"card", "remittance"} {
			t.Run(collection, func(t *testing.T) {
				a, _, customer := usageBillingWorld(t, collection == "remittance")
				oneUsage(t, a.alpha, usageInput(customer, "billed-work", 3))
				// The pass posts usage taken in before its instant.
				a.clock.Advance(time.Second)
				fleet := startFleet(t, a.world)
				if collection == "remittance" {
					postUsageMonth(t, a.world, fleet)
				}
				runUsageDue(t, fleet)
				invoice := oneUsageInvoice(t, a, customer)
				if collection == "remittance" {
					require.Equal(t, billing.InvoiceOpen, invoice.Status)
					_, err := invoke[*billing.Payment](t.Context(), a.alpha, "RecordExternalPayment", billing.RecordExternalPaymentParams{InvoiceID: invoice.ID, Amount: decUSD(30_000_000), TransactionID: "bank-usage-receipt"})
					require.NoError(t, err)
				} else {
					eventually(t, func() bool { return oneUsageInvoice(t, a, customer).Status == billing.InvoicePaid }, 15*time.Second, 20*time.Millisecond)
				}
				require.Empty(t, invoiceServices(t, a.world, invoice.ID.UUID()), "a usage invoice sells no service: its usage was revenue as it accrued")
				require.Empty(t, balanceMoves(t, a.alpha, customer, "USD"), "the payment pays what is owed; the wallet never moved")
				owedIsReceivable(t, a, customer, 0)
				require.Equal(t, map[string]int64{"usage_revenue": 30_000_000}, revenueIn(t, a.alpha, window(a.world), "USD"), "revenue as the usage accrued, once")
				require.Zero(t, held(t, a.alpha, "usage_receivable", "USD", window(a.world)), "collected")
			})
		}
	})

	t.Run("OR-J41-S10/revoked-access-ends-its-line-and-earns-the-rest-there", func(t *testing.T) {
		start := nextYearly(time.Date(2026, time.May, 10, 10, 0, 0, 0, time.UTC), 1)
		y := start.Year()
		a, provider := newPaymentWorld(t, atClock(start))
		pass := oneOffPrice(t, a, "pass", amount("9 USD"), ptr(720))
		invoice := buy(t, a, provider, "pass", []billing.LineParams{{PriceID: pass}}, 9_000_000)
		line, access := invoice.Lines[0].ID.UUID(), *invoice.Lines[0].EntitlementGrantID

		// Revoked five days in: 120 of 720 hours earned, the rest forfeited.
		revoked := start.Add(120 * time.Hour)
		a.clock.advanceTo(revoked)
		{
			_, err := a.alpha.Entitlements().Revoke(t.Context(), access, billing.RevokeEntitlementGrantParams{Reason: "Ended by the merchant"})
			require.NoError(t, err)
		}
		same(t, &lineService{Starts: start, Ends: start.Add(720 * time.Hour), Ended: &revoked}, serviceOf(t, a.world, line))
		fleet := startFleet(t, a.world)
		passAt(t, a, fleet, revoked.Add(time.Hour))
		require.Equal(t, map[string]int64{isoMonth(y, time.May) + "|one_time_revenue": 9_000_000}, revenueByMonth(t, a.alpha, time.UTC, isoDay(y, time.May, 1), isoDay(y, time.May, 31), "USD"),
			"five days earned and the rest forfeited at the revocation")
		require.Zero(t, heldAsDayEnds(t, a.alpha, "deferred_revenue", "USD", isoDay(y, time.May, 15)))
	})

	t.Run("OR-J41-S11/a-late-payment-on-an-invoice-another-holds-earns-nothing", func(t *testing.T) {
		a, provider := newPaymentWorld(t, func(w *world) {
			w.deps.ProviderEndpoints = embedded.ProviderEndpoints{CCBillWebhookSources: []string{"127.0.0.1/32"}}
			m := cfgMerchant(w.cfg, "alpha")
			m.PSPs["ccbill"] = billing.CCBillPSP{ClientAccnum: "999999", Subaccounts: []string{"0000"}, DefaultSubaccount: "0000", Environment: billing.EnvironmentSandbox, Salts: map[string]string{"0000": "critical-ccbill-salt"}}.PSPConfig()
			setCfgMerchant(&w.cfg, "alpha", m)
		})
		product, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: "member", DisplayName: "Member", Entitlements: []string{"member:paid"}})
		require.NoError(t, err)
		price, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: product.ID, Key: "member-monthly", Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(10_000_000),
			BillingIntervalHours: ptr(720), AccessDurationHours: ptr(720)}})
		require.NoError(t, err)
		_, err = invoke[*billing.Price](t.Context(), a.alpha, "CreateProviderPrice", billing.CreateProviderPriceParams{ProductID: product.ID, Key: "member-ccbill", PSP: "ccbill", FlexID: "critical-flex",
			Currency: "USD", UnitAmount: ptr(decUSD(10_000_000)), BillingIntervalHours: ptr(720)})
		require.NoError(t, err)
		lines := []billing.LineParams{{PriceID: price.ID}}
		status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions/preview", a.aliceToken, billing.PreviewMyCheckoutSessionParams{Lines: lines})
		require.Equal(t, http.StatusOK, status, string(raw))
		var preview billing.Preview
		require.NoError(t, json.Unmarshal(raw, &preview))
		var page billing.PSPID
		for _, option := range preview.PaymentOptions {
			if option.Rail == "ccbill" {
				page = option.PSPID
			}
		}
		require.False(t, page.IsZero(), string(raw))

		// Alice opens the CCBill page and leaves; the invoice expires and she
		// buys the membership by card in another.
		status, raw = a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, billing.CreateMyCheckoutSessionParams{Lines: lines, ExpectedTotal: ptr(decUSD(10_000_000)),
			Payment: &billing.PaymentParams{PSPID: &page, ReturnURL: alphaSite + "/paid"}}, map[string]string{"Idempotency-Key": "ccbill-page"})
		require.Equal(t, http.StatusCreated, status, string(raw))
		abandoned := readCheckout(t, raw)
		link, err := url.Parse(*abandoned.Payment.NextAction.URL)
		require.NoError(t, err)
		a.clock.Advance(25 * time.Hour)
		fleet := startFleet(t, a.world)
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		expired, err := a.alpha.Checkouts().Get(t.Context(), abandoned.ID)
		require.NoError(t, err)
		require.Equal(t, billing.CheckoutSessionExpired, expired.Status)
		card := buy(t, a, provider, "card-instead", lines, 10_000_000)

		// The page is completed after all: the money lands on the expired
		// invoice, whose membership the card's invoice holds. It is kept for
		// refund and funds no line.
		sale := map[string]any{"subscriptionId": "0778899001122334466", "transactionId": "0812233445566778831", "reservationId": link.Query().Get("reservationId"),
			"flexId": "critical-flex", "username": a.alice.Username, "billedInitialPrice": "10.00", "billedRecurringPrice": "10.00", "billedCurrencyCode": "840",
			"nextRenewalDate": a.clock.Now().UTC().Add(720 * time.Hour).Format(time.DateOnly), "cardType": "VISA", "last4": "1111"}
		status, body := ccbillNotice(t, a, "NewSaleSuccess", sale)
		require.Equal(t, http.StatusOK, status, body)
		var late uuid.UUID
		require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT id FROM "+booksTable(a.world, "payments")+" WHERE merchant_id=$1 AND transaction_id='812233445566778831'",
			a.alpha.MerchantID().UUID()).Scan(&late))
		require.Empty(t, invoiceServices(t, a.world, abandoned.ID.UUID()))
		require.Len(t, invoiceServices(t, a.world, card.ID.UUID()), 1)
		// The CCBill PSP, held for its missing credentials, holds the late
		// payment: read through now, its figures are known.
		destinationRead(t, a.world, a.alpha)
		require.EqualValues(t, 10_000_000, paidRevenue(t, a.alpha, a.world), "the card's bill, earned and deferred; the late payment waits for its refund")
		lateIncidents := incidentsOf(t, a.alpha, incidents.ChargeUnexpected, incidents.ChargeLateCheckout, "")
		require.Len(t, lateIncidents, 1)
		require.Equal(t, late.String(), lateIncidents[0].ItemKey)
	})

	t.Run("OR-J41-S12/a-purchase-earns-over-the-access-its-grant-gives-once-granted", func(t *testing.T) {
		start := nextYearly(time.Date(2026, time.July, 6, 9, 0, 0, 0, time.UTC), 1)
		y := start.Year()
		a, _ := newPaymentWorld(t, atClock(start))
		oneOffPrice(t, a, "pass", amount("9 USD"), ptr(720))
		products, err := invoke[*billing.ListPage[billing.Product]](t.Context(), a.alpha, "ListProducts", billing.ProductListParams{Keys: []string{"pass"}})
		require.NoError(t, err)
		require.Len(t, products.Items, 1)
		product := products.Items[0].ID.UUID()
		customer := billing.CustomerID(uuid.MustParse(a.alice.ID))
		var psp uuid.UUID
		require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT id FROM "+booksTable(a.world, "psps")+" WHERE merchant_id=$1 AND rail='stripe'", a.alpha.MerchantID().UUID()).Scan(&psp))
		now := a.clock.Now().UTC().Truncate(time.Microsecond)
		priceID := priceUUID(t, a.world, product)

		// The provider's sale, and its tax, is recorded before its access is
		// granted: its timed line sells no service yet. The tax is no revenue.
		paid := recordBill(t, a.world, observed.Bill{PSPID: psp, CustomerID: customer.UUID(), Owner: observed.OwnerProvider, Kind: "purchase", SourceKind: "provider_purchase", SourceKey: "pass-sale",
			Currency: "USD", Total: 10_000_000, Lines: []observed.Line{{PriceID: &priceID, ProductID: &product, Description: "Pass", Quantity: ptr(1), UnitAmount: 9_000_000, Amount: 9_000_000, AccessDurationHours: ptr(720)},
				{Source: "provider_adjustment", Description: "Stripe invoice tax", UnitAmount: 1_000_000, Amount: 1_000_000}},
			Payment: &gen.BillingPayment{CustomerID: customer.UUID(), Rail: new(string(models.RailStripe)), TransactionID: "ch_pass_sale", Amount: 10_000_000, Currency: "USD",
				OccurredAt: now},
			Settled: true, SettlementSource: "cash"}, now)
		require.True(t, paid.Completed)
		require.Empty(t, invoiceServices(t, a.world, paid.Invoice.ID), "no access yet, no service to recognise over")
		require.Zero(t, paidRevenue(t, a.alpha, a.world), "nothing is earned or deferred until it serves")

		// Its grant stacks after ten days the customer already holds; the
		// caller that grants it records the invoice's service.
		database, err := producerDB(a.pool, a.schema)
		require.NoError(t, err)
		ctx := merchant.WithID(t.Context(), a.alpha.MerchantID())
		from, until := now.Add(240*time.Hour), now.Add(960*time.Hour)
		paymentID := paid.Payment.ID
		granted, err := entitlements.NewEntitlementService(database, a.clock).PushAccess(ctx, entitlements.PushAccessParams{UserID: customer.UUID().String(), CustomerID: customer.UUID(), ProductID: product,
			NotBefore: &from, EndsAt: &until, SourceType: models.AccessSourcePurchase, SourceID: paymentID.String(), PaymentID: &paymentID})
		require.NoError(t, err)
		require.NotNil(t, granted)
		recordServices(t, a.world, paid.Invoice.ID)
		same(t, []lineService{{Starts: from, Ends: until}}, invoiceServices(t, a.world, paid.Invoice.ID), "earned over the window granted")
		require.EqualValues(t, 9_000_000, paidRevenue(t, a.alpha, a.world), "the pass, deferred; the tax is no revenue")

		// Revoked before it began: forfeited whole at its start.
		{
			_, err := a.alpha.Entitlements().Revoke(t.Context(), billing.EntitlementGrantID(granted.ID), billing.RevokeEntitlementGrantParams{Reason: "Ended by the merchant"})
			require.NoError(t, err)
		}
		same(t, []lineService{{Starts: from, Ends: until, Ended: &from}}, invoiceServices(t, a.world, paid.Invoice.ID))
		fleet := startFleet(t, a.world)
		passAt(t, a, fleet, from.Add(time.Hour))
		require.Equal(t, map[string]int64{isoMonth(y, time.July) + "|one_time_revenue": 9_000_000}, revenueByMonth(t, a.alpha, time.UTC, isoDay(y, time.July, 1), isoDay(y, time.July, 31), "USD"),
			"forfeited whole at its start; the tax is no revenue")
	})

	t.Run("OR-J41-S14/an-end-before-the-line-is-paid-reaches-it", func(t *testing.T) {
		w := newWorld(t)
		start := time.Date(2026, time.August, 3, 0, 0, 0, 0, time.UTC)
		end, now := start.Add(720*time.Hour), start.Add(time.Hour)
		product, err := invoke[*billing.Product](t.Context(), w.alpha, "CreateProduct", billing.CreateProductParams{Key: "plan", DisplayName: "Plan", Entitlements: []string{"plan:member"}})
		require.NoError(t, err)
		_, err = invoke[*billing.Price](t.Context(), w.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: product.ID, Key: "plan-month", Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(10_000_000), BillingIntervalHours: ptr(720), AccessDurationHours: ptr(720)}})
		require.NoError(t, err)
		priceID, productID := priceUUID(t, w, product.ID.UUID()), product.ID.UUID()
		customer := uuid.New()
		psp := railPSP(t, w, "ccbill")

		// Imported canceled ten days before: the provider bills the next
		// period anyway. The charge serves nothing and is earned at payment.
		canceled := start.Add(-240 * time.Hour)
		sub := fixtureSubscription(t, w, customer, productID, priceID, psp, "ccbill", "provider", start.Add(-720*time.Hour), start, &canceled)
		bill := recordBill(t, w, observed.Bill{PSPID: psp, CustomerID: customer, SubscriptionID: &sub, Owner: observed.OwnerProvider, Kind: "renewal",
			SourceKind: "ccbill_rebill", SourceKey: "after-cancel", Currency: "USD", Total: 10_000_000, PeriodStart: start, PeriodEnd: end, DueAt: start,
			Lines: []observed.Line{{PriceID: &priceID, ProductID: &productID, Description: "Plan", Quantity: ptr(1), UnitAmount: 10_000_000, Amount: 10_000_000, BillingIntervalHours: ptr(720)}},
			Payment: &gen.BillingPayment{CustomerID: customer, SubscriptionID: &sub, Rail: new(string(models.RailCCBill)), TransactionID: "ccbill-after-cancel", Amount: 10_000_000,
				Currency: "USD", OccurredAt: now},
			Settled: true, SettlementSource: "cash"}, now)
		require.True(t, bill.Completed)
		same(t, []lineService{{Starts: start, Ends: end, Ended: &start}}, invoiceServices(t, w, bill.Invoice.ID), "the end before the line reaches it at its start")
		require.Equal(t, map[string]int64{"2026-08|subscription_revenue": 10_000_000}, revenueByMonth(t, w.alpha, time.UTC, "2026-08-01", "2026-08-31", "USD"),
			"a charge that serves nothing is earned at payment")
		require.Zero(t, heldAsDayEnds(t, w.alpha, "deferred_revenue", "USD", "2026-08-03"))
		require.Len(t, incidentsOf(t, w.alpha, incidents.PullChargeAfterCancel, "", ""), 1, "and the charge is a person's to refund")
	})

	t.Run("OR-J41-S16/no-payment-funds-a-bill-beyond-what-it-brought", func(t *testing.T) {
		start := nextYearly(time.Date(2026, time.July, 6, 9, 0, 0, 0, time.UTC), 1)
		a, _ := newPaymentWorld(t, atClock(start))
		pass, passProduct := catalogLine(t, a, "pass", 22_000_000, ptr(720))
		sale, saleProduct := catalogLine(t, a, "sale", 14_000_000, nil)
		customer := uuid.MustParse(a.alice.ID)
		now := a.clock.Now().UTC().Truncate(time.Microsecond)

		// A bill of 36.00 that 20.00 in two payments paid: its sale is
		// delivered at once, its pass waits for its access.
		invoice, _ := rawInvoice(t, a.world, customer, "USD", &now, rawLine{price: &pass, product: &passProduct, amount: 22_000_000, accessHours: ptr(720)},
			rawLine{price: &sale, product: &saleProduct, amount: 14_000_000})
		own := rawReceipt(t, a.world, customer, invoice, 5_000_000, now.Add(-2*time.Hour))
		_, err := a.pool.Exec(t.Context(), "UPDATE "+booksTable(a.world, "invoices")+" SET payment_id=$3 WHERE merchant_id=$1 AND id=$2", a.alpha.MerchantID().UUID(), invoice, own)
		require.NoError(t, err)
		rawReceipt(t, a.world, customer, invoice, 15_000_000, now.Add(-time.Hour))
		recordServices(t, a.world, invoice)
		require.Len(t, invoiceServices(t, a.world, invoice), 1)

		// A payment reported late sorts between the two; the access is
		// granted, and the invoice's service recorded again. The bill's
		// money is each payment's, the invoice's own first, then by when
		// taken, until no line lacks anything: 32.50 of its 36.00, the sale
		// 12.638889 of it, the pass the rest.
		rawReceipt(t, a.world, customer, invoice, 12_500_000, now.Add(-90*time.Minute))
		until := now.Add(720 * time.Hour)
		database, err := producerDB(a.pool, a.schema)
		require.NoError(t, err)
		ctx := merchant.WithID(t.Context(), a.alpha.MerchantID())
		_, err = entitlements.NewEntitlementService(database, a.clock).PushAccess(ctx, entitlements.PushAccessParams{UserID: customer.String(), CustomerID: customer, ProductID: passProduct,
			NotBefore: &now, EndsAt: &until, SourceType: models.AccessSourcePurchase, SourceID: own.String(), PaymentID: &own})
		require.NoError(t, err)
		recordServices(t, a.world, invoice)
		require.Len(t, invoiceServices(t, a.world, invoice), 2)
		require.Equal(t, map[string]int64{"one_time_revenue": 12_638_889}, revenueIn(t, a.alpha, window(a.world), "USD"), "the sale, delivered when the money arrived")
		require.EqualValues(t, 32_500_000, paidRevenue(t, a.alpha, a.world), "never more than the three payments brought")
	})
}

// catalogLine is a one-off price of a new product, and that product.
func catalogLine(t *testing.T, a *authorityWorld, key string, amount int64, hours *int) (price, product uuid.UUID) {
	t.Helper()
	oneOffPrice(t, a, key, amount, hours)
	products, err := invoke[*billing.ListPage[billing.Product]](t.Context(), a.alpha, "ListProducts", billing.ProductListParams{Keys: []string{key}})
	require.NoError(t, err)
	require.Len(t, products.Items, 1)
	product = products.Items[0].ID.UUID()
	return priceUUID(t, a.world, product), product
}

// rawLine is a line of a rawInvoice: a catalog line when it names a price, else
// a provider's line.
type rawLine struct {
	price, product *uuid.UUID
	amount         int64
	accessHours    *int
}

// rawInvoice is a paid merchant bill as stored data, written by no writer:
// made and paid at made (the database's now when nil). It returns the invoice
// and its first line.
func rawInvoice(t *testing.T, w *world, customer uuid.UUID, currency string, made *time.Time, lines ...rawLine) (invoice, first uuid.UUID) {
	t.Helper()
	mid := w.alpha.MerchantID().UUID()
	invoice = uuid.New()
	var total int64
	for _, l := range lines {
		total += l.amount
	}
	_, err := w.pool.Exec(t.Context(), "INSERT INTO "+booksTable(w, "customers")+" (merchant_id, id) VALUES ($1, $2) ON CONFLICT DO NOTHING", mid, customer)
	require.NoError(t, err)
	_, err = w.pool.Exec(t.Context(), "INSERT INTO "+booksTable(w, "invoices")+" (merchant_id, id, customer_id, origin, status, currency, subtotal, total, number, payment_status, collection_owner, collection_method, finalized_at, completed_at, created_at, updated_at)"+
		" VALUES ($1, $2, $3, 'merchant', 'paid', $4, $5, $5, (SELECT COALESCE(max(number), 0) + 1000 FROM "+booksTable(w, "invoices")+" WHERE merchant_id = $1), 'succeeded', 'provider', 'charge_automatically',"+
		" COALESCE($6::timestamptz, now()), COALESCE($6::timestamptz, now()), COALESCE($6::timestamptz, now()), COALESCE($6::timestamptz, now()))", mid, invoice, customer, currency, total, made)
	require.NoError(t, err)
	for i, l := range lines {
		id := uuid.New()
		if i == 0 {
			first = id
		}
		var source, ownership *string
		if l.price == nil {
			source = ptr("provider_line")
		} else {
			ownership = ptr("consumable")
		}
		_, err := w.pool.Exec(t.Context(), "INSERT INTO "+booksTable(w, "invoice_lines")+" (merchant_id, id, invoice_id, customer_id, position, price_id, product_id, description, quantity, unit_amount, amount, ownership, access_duration_hours, source)"+
			" VALUES ($1, $2, $3, $4, $5, $6, $7, 'Fixture line', 1, $8, $8, $9, $10, $11)", mid, id, invoice, customer, i, l.price, l.product, l.amount, ownership, l.accessHours, source)
		require.NoError(t, err)
	}
	return invoice, first
}

// rawReceipt is a payment received outside OpenRails toward an invoice, as
// stored data.
func rawReceipt(t *testing.T, w *world, customer, invoice uuid.UUID, amount int64, at time.Time) uuid.UUID {
	t.Helper()
	id := uuid.New()
	_, err := w.pool.Exec(t.Context(), "INSERT INTO "+booksTable(w, "payments")+" (merchant_id, id, customer_id, invoice_id, channel, transaction_id, amount, currency, occurred_at)"+
		" VALUES ($1, $2, $3, $4, 'manual', $5, $6, 'USD', $7)", w.alpha.MerchantID().UUID(), id, customer, invoice, "receipt-"+id.String(), amount, at)
	require.NoError(t, err)
	return id
}

// atClock sets a world's clock before its engine starts.
func atClock(at time.Time) func(*world) {
	return func(w *world) { w.clock.advanceTo(at) }
}

// nextYearly is at moved forward by whole steps of years until it is more
// than a day after the wall: a calendar shape (a month's length, a leap
// February, a zone's shift) at its next occurrence, for a world to start at.
func nextYearly(at time.Time, years int) time.Time {
	after := time.Now().Add(24 * time.Hour)
	for !at.After(after) {
		at = at.AddDate(years, 0, 0)
	}
	return at
}

// isoDay is a date as a metrics range names it; isoMonth a month as a
// revenue report keys it.
func isoDay(year int, month time.Month, day int) string {
	return time.Date(year, month, day, 0, 0, 0, 0, time.UTC).Format(time.DateOnly)
}

func isoMonth(year int, month time.Month) string {
	return time.Date(year, month, 1, 0, 0, 0, 0, time.UTC).Format("2006-01")
}

// passAt moves the clock to at and runs one billing pass.
func passAt(t *testing.T, a *authorityWorld, fleet *river.Client[pgx.Tx], at time.Time) {
	t.Helper()
	a.clock.advanceTo(at)
	runRegistered(t, fleet, "openrails.billing_pass", 1)
}

// calendarPrice is a recurring price of a new product, billed every months.
func calendarPrice(t *testing.T, a *authorityWorld, key string, amount int64, months int) billing.PriceID {
	t.Helper()
	product, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: key, DisplayName: key, Entitlements: []string{key + ":member"}})
	require.NoError(t, err)
	price, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: product.ID, Key: key, Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(amount), BillingIntervalMonths: ptr(months)}})
	require.NoError(t, err)
	return price.ID
}

// oneOffPrice is a one-time price of a new product, with access for hours or
// for good.
func oneOffPrice(t *testing.T, a *authorityWorld, key string, amount int64, hours *int) billing.PriceID {
	t.Helper()
	product, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: key, DisplayName: key, Entitlements: []string{key + ":owned"}})
	require.NoError(t, err)
	price, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: product.ID, Key: key, Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(amount), AccessDurationHours: hours}})
	require.NoError(t, err)
	return price.ID
}

// buy is alice paying for lines with a new card she keeps.
func buy(t *testing.T, a *authorityWorld, provider *providerLedger, key string, lines []billing.LineParams, total int64) billing.Invoice {
	t.Helper()
	input := billing.CreateMyCheckoutSessionParams{Lines: lines, ExpectedTotal: ptr(decUSD(total)), Reusable: ptr(true),
		Payment: &billing.PaymentParams{Token: provider.core.NewPaymentMethod(stripemock.Card{Brand: "visa", Last4: "4242"})}}
	status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, input, map[string]string{"Idempotency-Key": key})
	require.Equal(t, http.StatusCreated, status, string(raw))
	invoice := paidCheckoutInvoice(t, a, raw)
	require.Equal(t, billing.InvoicePaid, invoice.Status, string(raw))
	require.NotNil(t, invoice.Payment.PaymentID)
	return invoice
}

// lineService is the service an invoice line sells, as fulfilment recorded
// it, and its early end.
type lineService struct {
	Starts, Ends time.Time
	Ended        *time.Time
}

func lineServicesWhere(t *testing.T, w *world, where string, arg any) []lineService {
	t.Helper()
	rows, err := w.pool.Query(t.Context(), "SELECT l.service_starts_at, l.service_ends_at, l.service_ended_at FROM "+booksTable(w, "invoice_lines")+" l JOIN "+
		booksTable(w, "invoices")+" i ON i.merchant_id=l.merchant_id AND i.id=l.invoice_id WHERE l.merchant_id=$1 AND l.service_starts_at IS NOT NULL AND "+where+
		" ORDER BY l.created_at, l.position", w.alpha.MerchantID().UUID(), arg)
	require.NoError(t, err)
	out, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (lineService, error) {
		var s lineService
		err := row.Scan(&s.Starts, &s.Ends, &s.Ended)
		s.Starts, s.Ends, s.Ended = s.Starts.UTC(), s.Ends.UTC(), utcPtr(s.Ended)
		return s, err
	})
	require.NoError(t, err)
	return out
}

// serviceOf is one line's service; nil while it sells none.
func serviceOf(t *testing.T, w *world, line uuid.UUID) *lineService {
	t.Helper()
	out := lineServicesWhere(t, w, "l.id=$2", line)
	if len(out) == 0 {
		return nil
	}
	return &out[0]
}

// invoiceServices is the services an invoice's lines sell.
func invoiceServices(t *testing.T, w *world, invoice uuid.UUID) []lineService {
	t.Helper()
	return lineServicesWhere(t, w, "l.invoice_id=$2", invoice)
}

// subscriptionServices is the services a subscription's lines sell, its own
// or on its invoices.
func subscriptionServices(t *testing.T, w *world, sub uuid.UUID) []lineService {
	t.Helper()
	return lineServicesWhere(t, w, "(l.subscription_id=$2 OR i.subscription_id=$2)", sub)
}

// recordServices records a completed invoice's lines' services, as its
// fulfilment does, for an invoice no writer completed.
func recordServices(t *testing.T, w *world, invoice uuid.UUID) {
	t.Helper()
	require.NoError(t, booksTx(t, w, func(ctx context.Context, q *gen.Queries) error {
		return servicelog.Record(ctx, q, w.alpha.MerchantID().UUID(), invoice, nil)
	}))
}

// paidRevenue is what the merchant's bills earned and still defer: their
// money once it was applied.
func paidRevenue(t *testing.T, client *openrails.Client, w *world) int64 {
	t.Helper()
	r := window(w)
	return netRevenueIn(t, client, r, "USD") + held(t, client, "deferred_revenue", "USD", r)
}

func utcPtr(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	u := t.UTC()
	return &u
}

// priceUUID is the row id of a product's one price.
func priceUUID(t *testing.T, w *world, product uuid.UUID) uuid.UUID {
	t.Helper()
	var id uuid.UUID
	require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT id FROM "+booksTable(w, "prices")+" WHERE merchant_id=$1 AND product_id=$2", w.alpha.MerchantID().UUID(), product).Scan(&id))
	return id
}

// railPSP is a PSP of the rail for fixture bills; no charge reaches it.
func railPSP(t *testing.T, w *world, rail string) uuid.UUID {
	t.Helper()
	environment := "test"
	if rail == "solana" {
		environment = "devnet"
	}
	account := uuid.New()
	accountID := account.String()
	if rail == "ccbill" {
		// A CCBill account is its client account number: digits only.
		accountID = new(big.Int).SetBytes(account[:]).String()
	}
	var id uuid.UUID
	require.NoError(t, w.pool.QueryRow(t.Context(), "INSERT INTO "+booksTable(w, "psps")+" (merchant_id, key, rail, environment, account_id) VALUES ($1, $2, $3, $4, $5) RETURNING id",
		w.alpha.MerchantID().UUID(), "books-"+rail, rail, environment, accountID).Scan(&id))
	return id
}

// fixtureSubscription is a subscription a provider bills, as its import would
// leave it: canceled and ended at ended when ended is set.
func fixtureSubscription(t *testing.T, w *world, customer, product, price, psp uuid.UUID, rail, policy string, start, end time.Time, ended *time.Time) uuid.UUID {
	t.Helper()
	database, err := producerDB(w.pool, w.schema)
	require.NoError(t, err)
	ctx := merchant.WithID(t.Context(), w.alpha.MerchantID())
	var id uuid.UUID
	require.NoError(t, database.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "INSERT INTO billing.customers (merchant_id, id) VALUES ($1, $2) ON CONFLICT DO NOTHING", w.alpha.MerchantID().UUID(), customer); err != nil {
			return err
		}
		var ref *string
		if policy == "provider" {
			ref = ptr(rail + "-sub-" + psp.String())
		}
		status, subStatus, cancel := "active", (*string)(nil), (*string)(nil)
		if ended != nil {
			status, subStatus, cancel = "ended", ptr("user_cancel"), ptr("user")
		}
		return tx.QueryRow(ctx, "INSERT INTO billing.subscriptions (merchant_id, customer_id, product_id, price_id, status, sub_status, rail, collection_policy, card_subscription, rail_subscription_id, psp_id, started_at, current_period_starts_at, current_period_ends_at, canceled_at, ended_at, cancel_type)"+
			" VALUES ($1, $2, $3, $4, $5, $15, $6, $7, $14, $8, $9, $10, $10, $11, $12, $12, $13) RETURNING id",
			w.alpha.MerchantID().UUID(), customer, product, price, status, rail, policy, ref, psp, start, end, ended, cancel,
			models.CardSubscription(models.Rail(rail), models.CollectionPolicy(policy)), subStatus).Scan(&id)
	}))
	return id
}

// writeAccess sets an access window's columns as a writer with no product
// path does (a destructive run): the statement, then what every
// writer of access records in its transaction.
func writeAccess(t *testing.T, w *world, access uuid.UUID, set string, args ...any) {
	t.Helper()
	mid := w.alpha.MerchantID().UUID()
	require.NoError(t, booksRawTx(t, w, func(ctx context.Context, tx pgx.Tx, q *gen.Queries) error {
		if _, err := tx.Exec(ctx, "UPDATE "+booksTable(w, "product_access")+" SET "+set+" WHERE merchant_id=$1 AND id=$2", append([]any{mid, access}, args...)...); err != nil {
			return err
		}
		return servicelog.EndAccess(ctx, q, mid, []uuid.UUID{access})
	}))
}

// recordBill records a verified provider bill as each rail's observer does.
func recordBill(t *testing.T, w *world, bill observed.Bill, now time.Time) observed.Result {
	t.Helper()
	database, err := producerDB(w.pool, w.schema)
	require.NoError(t, err)
	ctx := merchant.WithID(t.Context(), w.alpha.MerchantID())
	var result observed.Result
	require.NoError(t, database.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		result, err = observed.Record(ctx, database.NewWithPgxTx(tx), bill, now)
		return err
	}))
	return result
}
