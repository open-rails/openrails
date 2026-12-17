//go:build integration

package critical_test

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
)

// TestRevenueReport is a merchant keeping its books in New York over a June
// and July, every revenue source read through public figures: what an
// accountant's monthly report shows.
func TestRevenueReport(t *testing.T) {
	t.Run("OR-J53-S15/a-new-york-merchants-june-and-july-from-plans-a-purchase-credits-and-owed-with-no-fees", func(t *testing.T) {
		t.Run("monthly-figures", revenueReport)
		t.Run("one-committed-snapshot", revenueReportSnapshot)
	})
	t.Run("OR-J53-S44/a-month-that-has-not-started-is-refused", revenueReportMonthAhead)
}

func revenueReportMonthAhead(t *testing.T) {
	a := newAuthorityWorld(t)
	now := a.clock.Now().In(time.UTC)
	next := time.Date(now.Year(), now.Month()+1, 1, 0, 0, 0, 0, time.UTC).Format("2006-01")
	for _, month := range []string{next, "2999-12"} {
		status, raw := a.request(t, http.MethodGet, "/v1/revenue-report?month="+month, a.alphaKey.Secret, nil)
		require.Equal(t, http.StatusBadRequest, status, string(raw))
		var refused struct {
			Error billing.ErrorDetails `json:"error"`
		}
		require.NoError(t, json.Unmarshal(raw, &refused))
		require.Equal(t, billing.ErrorTypeInvalidRequest, refused.Error.Type)
		require.Equal(t, billing.CodeInvalidParam, refused.Error.Code)
		require.Equal(t, ptr("month"), refused.Error.Param)
		require.Equal(t, "month has not started", refused.Error.Message)
	}
	status, raw := a.request(t, http.MethodGet, "/v1/revenue-report?month="+now.Format("2006-01"), a.alphaKey.Secret, nil)
	require.Equal(t, http.StatusOK, status, string(raw))
}

// An annual calendar plan ($120) and a lifetime purchase ($30, $5 of it
// refunded on 20 June) bought on 10 June at 10:00 in New York; $3 of usage
// owed; a 5-credit gift drawn after paid credit; an 11-credit pack ($10, 30
// days) with one credit spent that lapses on 11 July and is charged back on
// 20 July, its credits taken from a second pack ($10 for 10, bought 1 July)
// and the gift; a monthly plan ($10) bought on 5 July. Stripe takes its fees
// on every charge and the dispute; no figure counts them.
func revenueReport(t *testing.T) {
	york, err := time.LoadLocation("America/New_York")
	require.NoError(t, err)
	start := nextYearly(time.Date(2026, time.June, 10, 14, 0, 0, 0, time.UTC), 1)
	y := start.Year()
	s := newCreditShop(t, atClock(start), inZone("America/New_York"))
	a, w := s.a, s.a.world

	buy(t, a, s.p, "s15-annual", []billing.LineParams{{PriceID: calendarPrice(t, a, "s15-annual", amount("120 USD"), 12)}}, 120_000_000)
	lifetime := buy(t, a, s.p, "s15-lifetime", []billing.LineParams{{PriceID: oneOffPrice(t, a, "s15-lifetime", amount("30 USD"), nil)}}, 30_000_000)

	// Dollar usage on the customer's credit line, billed at once: owed, as
	// it holds no dollar credit. A gift after New York's day ends (04:00
	// UTC) is drawn after paid credit.
	_, err = a.alpha.Customers().Update(t.Context(), s.customer, billing.UpdateCustomerParams{Reason: "credit line", CreditLimits: []billing.CreditLimit{{Currency: "USD", Amount: decUSD(100_000_000)}}})
	require.NoError(t, err)
	s.owe(t, 3_000_000, "s15-owed")
	fleet := quietFleet(t, w)
	a.clock.advanceTo(time.Date(y, time.June, 11, 4, 1, 0, 0, time.UTC))
	require.False(t, runPass(t, fleet))
	_, err = a.alpha.Customers().Credit(t.Context(), []billing.CreateCreditGrantParams{{CustomerID: s.customer, Currency: walletUnit, Amount: decCredits(5_000_000), Source: "critical", SourceID: "s15-gift", Priority: ptr(3)}})
	require.NoError(t, err)
	walletBalance(t, a.alpha, s.customer, 5_000_000, 0, 5_000_000)
	require.EqualValues(t, 3_000_000, owed(t, a.alpha, s.customer))

	// The short pack: one credit spent at $10/11.
	packA, _ := s.buy(t, s.pack(t, "s15-pack-a", 11_000_000, amount("10 USD"), 30), 10_000_000, "s15-pack-a")
	s.spend(t, 1_000_000, "s15-spend")

	refundAt := time.Date(y, time.June, 20, 16, 0, 0, 0, time.UTC)
	a.clock.advanceTo(refundAt)
	refund, err := a.alpha.Payments().Refund(t.Context(), *lifetime.Payment.PaymentID, billing.RefundPaymentParams{Amount: decUSD(5_000_000), Reason: "Partial refund"}, openrails.WithIdempotencyKey("s15-lifetime-refund"))
	require.NoError(t, err)
	require.Equal(t, billing.PaymentSucceeded, refund.Status)

	// New York's 1 July: June's share of the annual plan posts.
	passAt(t, a, fleet, time.Date(y, time.July, 1, 5, 0, 0, 0, time.UTC))
	s.buy(t, s.pack(t, "s15-pack-b", 10_000_000, amount("10 USD"), 365), 10_000_000, "s15-pack-b")
	a.clock.advanceTo(time.Date(y, time.July, 5, 14, 0, 0, 0, time.UTC))
	monthly := buy(t, a, s.p, "s15-monthly", []billing.LineParams{{PriceID: calendarPrice(t, a, "s15-monthly", amount("10 USD"), 1)}}, 10_000_000)

	// The short pack lapses with ten credits, then its payment is charged
	// back: it holds none, so nothing is withdrawn, and the second pack and
	// the gift keep theirs.
	a.clock.advanceTo(time.Date(y, time.July, 12, 0, 0, 0, 0, time.UTC))
	expireLapsed(t, s)
	a.clock.advanceTo(time.Date(y, time.July, 20, 12, 0, 0, 0, time.UTC))
	// Stripe holds the dispute, with its $15 fee.
	disputed, _ := (&mixedSale{a: a, p: s.p}).charge(t, packA)
	s.p.core.ChargeDispute("dp_s15_pack", disputed, "needs_response", "fraudulent")
	_, reversal := s.chargeback(t, packA, "dp_s15_pack", 1000)
	require.Zero(t, creditAdjustmentUnits(t, w, reversal))
	walletBalance(t, a.alpha, s.customer, 15_000_000, 0, 15_000_000)

	// At New York's 1 August itself July's shares post: nothing has earned
	// past the month the report closes.
	passAt(t, a, fleet, time.Date(y, time.August, 1, 4, 0, 0, 0, time.UTC))

	// By month in New York, the plans and the purchase. The annual plan is a
	// twelfth a month, linear within its own months from 10 June 14:00 UTC:
	// June 494 of 8640 hours, July to 1262 of 8928. The monthly plan's July
	// is 638 of its 744 hours.
	plans := func(months map[string]int64) map[string]int64 {
		out := map[string]int64{}
		for k, v := range months {
			switch k[8:] {
			case "subscription_revenue", "one_time_revenue", "refunds":
				out[k] = v
			}
		}
		return out
	}
	require.Equal(t, map[string]int64{
		isoMonth(y, time.June) + "|subscription_revenue": 6_861_111, isoMonth(y, time.June) + "|one_time_revenue": 30_000_000, isoMonth(y, time.June) + "|refunds": -5_000_000,
		isoMonth(y, time.July) + "|subscription_revenue": 18_676_522,
	}, plans(revenueByMonth(t, a.alpha, york, isoDay(y, time.June, 1), isoDay(y, time.July, 31), "USD")))
	require.EqualValues(t, 113_138_889, heldAsDayEnds(t, a.alpha, "deferred_revenue", "USD", isoDay(y, time.June, 30)), "the annual plan's other eleven and a third months")
	require.EqualValues(t, 104_462_367, heldAsDayEnds(t, a.alpha, "deferred_revenue", "USD", isoDay(y, time.July, 31)), "the annual plan's 103.037635 and the monthly plan's 1.424732")

	// Credit and usage money, read over the whole run. The owed $3 accrued; the credit spent is
	// $0.909090; the pack's ten lapsed credits are breakage; the chargeback
	// found the pack consumed, so its $10 is contra.
	run := window(w)
	revenue := revenueIn(t, a.alpha, run, "USD")
	require.EqualValues(t, 3_909_090, revenue["usage_revenue"])
	require.EqualValues(t, 9_090_910, revenue["breakage_revenue"])
	require.EqualValues(t, -10_000_000, revenue["chargebacks"])
	// Net: the plans' $25.537633 and the purchase's $25 and the credit and
	// usage figures above.
	require.EqualValues(t, 53_537_633, netRevenueIn(t, a.alpha, run, "USD"))
	require.EqualValues(t, 20_000_000, creditsSoldIn(t, a.alpha, run, "USD"))
	require.EqualValues(t, 10_000_000, held(t, a.alpha, "deferred_revenue_credit", "USD", run), "the second pack, unspent")
	require.EqualValues(t, 15_000_000, held(t, a.alpha, "customer_units", walletUnit, run), "the second pack's ten credits and the gift's five")
	require.EqualValues(t, 3_000_000, held(t, a.alpha, "usage_receivable", "USD", run), "the $3 is still owed")
	// The gift repaid nothing: one credit spent, from the short pack.
	require.Equal(t, map[billing.CreditTransactionType]int64{billing.CreditTransactionDeposit: 26_000_000, billing.CreditTransactionSpend: -1_000_000,
		billing.CreditTransactionExpire: -10_000_000}, balanceMoves(t, a.alpha, s.customer, walletUnit))

	// The accountant's reports: each month's plans and purchase, deferred
	// revenue as it opens and closes, per product.
	june, julyReport := reportFigures(t, a, isoMonth(y, time.June)), reportFigures(t, a, isoMonth(y, time.July))
	require.Equal(t, map[billing.RevenueFigure]int64{
		billing.RevenueFigureSubscriptionRevenue: 6_861_111, billing.RevenueFigureOneTimeRevenue: 30_000_000, billing.RevenueFigureRefunds: -5_000_000,
		billing.RevenueFigureDeferredRevenueClosing: 113_138_889,
	}, planFigures(june))
	require.Equal(t, map[billing.RevenueFigure]int64{
		billing.RevenueFigureSubscriptionRevenue: 18_676_522, billing.RevenueFigureDeferredRevenueOpening: 113_138_889,
		billing.RevenueFigureDeferredRevenueClosing: 104_462_367,
	}, planFigures(julyReport))
	for _, figures := range []map[billing.RevenueFigure]int64{june, julyReport} {
		require.NotContains(t, figures, billing.RevenueFigure("processor_fees"), "Stripe's fees are no figure of the report")
	}
	_, err = invoke[*billing.RevenueReport](t.Context(), a.alpha, "GetRevenueReport", billing.GetRevenueReportParams{Month: "2026-7"})
	require.Error(t, err, "a month is YYYY-MM")

	// The debt posting uses the database clock. It belongs to the
	// accounting month that includes its posting, and carries into the next.
	var posted time.Time
	require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT min(posted_at) FROM "+booksTable(w, "usage_line_postings")+" WHERE merchant_id = $1",
		a.alpha.MerchantID().UUID()).Scan(&posted))
	posted = posted.In(york)
	nextMonth := time.Date(posted.Year(), posted.Month()+1, 1, 0, 0, 0, 0, york)
	debtMonth := reportFigures(t, a, posted.Format("2006-01"))
	carryMonth := reportFigures(t, a, nextMonth.Format("2006-01"))
	assert.Zero(t, debtMonth[billing.RevenueFigureUsageOwedOpening])
	assert.EqualValues(t, 3_000_000, debtMonth[billing.RevenueFigureUsageOwedClosing], "debt in the posting month's closing figure")
	assert.EqualValues(t, 3_000_000, carryMonth[billing.RevenueFigureUsageOwedOpening], "debt carried into the next month's opening figure")

	// August's activity (the monthly plan refunded in part, a new purchase)
	// changes neither month.
	a.clock.advanceTo(time.Date(y, time.August, 3, 15, 0, 0, 0, time.UTC))
	_, err = a.alpha.Payments().Refund(t.Context(), *monthly.Payment.PaymentID, billing.RefundPaymentParams{Amount: decUSD(2_000_000), Reason: "Partial refund"}, openrails.WithIdempotencyKey("s15-monthly-refund"))
	require.NoError(t, err)
	buy(t, a, s.p, "s15-august", []billing.LineParams{{PriceID: oneOffPrice(t, a, "s15-august", amount("7 USD"), nil)}}, 7_000_000)
	passAt(t, a, fleet, time.Date(y, time.August, 6, 5, 0, 0, 0, time.UTC))
	require.Equal(t, june, reportFigures(t, a, isoMonth(y, time.June)), "June reads the same")
	require.Equal(t, julyReport, reportFigures(t, a, isoMonth(y, time.July)), "July reads the same")

	// Settling the dollar invoice in August keeps its opening debt while
	// clearing the closing figure.
	for _, invoice := range usageInvoices(t, a.alpha, s.customer) {
		if invoice.Currency == "USD" && invoice.Usage != nil {
			remit(t, a, invoice.ID, 3_000_000, "s15-settle-owed")
		}
	}
	require.Zero(t, owed(t, a.alpha, s.customer))
	august := reportFigures(t, a, isoMonth(y, time.August))
	assert.EqualValues(t, 3_000_000, august[billing.RevenueFigureUsageOwedOpening])
	assert.Zero(t, august[billing.RevenueFigureUsageOwedClosing])
}

// A discounted dollar pack pays an entire usage posting. Pause the report
// between the credit movement and invoice posting reads.
func revenueReportSnapshot(t *testing.T) {
	pause := &statementPause{name: "select i.currency, p.amount,", paused: make(chan struct{}), release: make(chan struct{})}
	s := newCreditShop(t, func(w *world) {
		config := w.pool.Config()
		config.ConnConfig.Tracer = pause
		pool, err := pgxpool.NewWithConfig(t.Context(), config)
		require.NoError(t, err)
		t.Cleanup(pool.Close)
		w.deps.Postgres = pool
	})
	a := s.a
	product, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{
		Key: "snapshot-credit", DisplayName: "Snapshot credit", Ownership: catalog.OwnershipConsumable,
		CreditGrant: &catalog.CreditGrantSpec{Currency: "USD", Amount: ptr(decUSD(10_000_000))},
	})
	require.NoError(t, err)
	price, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{
		ProductID: product.ID, Key: "snapshot-credit", Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(5_000_000)},
	})
	require.NoError(t, err)
	s.buy(t, price.ID, 5_000_000, "snapshot-credit")
	a.clock.Advance(time.Second)
	params := billing.GetRevenueReportParams{Month: a.clock.Now().UTC().Format("2006-01")}
	readReport := func() *billing.RevenueReport {
		t.Helper()
		report, err := invoke[*billing.RevenueReport](t.Context(), a.alpha, "GetRevenueReport", params)
		require.NoError(t, err)
		return report
	}
	usageRevenue := func(report *billing.RevenueReport) int64 {
		t.Helper()
		var sum int64
		for _, line := range report.Lines {
			if line.Currency == "USD" && (line.Figure == billing.RevenueFigureUsageRevenue || line.Figure == billing.RevenueFigureRevenueAdjustments) {
				sum += parseUSD(t, line.Amount)
			}
		}
		return sum
	}
	before := readReport()
	require.Zero(t, usageRevenue(before))

	id := uuid.NewString()
	pause.request.Store(&id)
	type response struct {
		status int
		raw    []byte
		err    error
	}
	done := make(chan response, 1)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	defer close(pause.release)
	go func() {
		status, raw, err := a.doWith(ctx, a.server.Client(), http.MethodGet, "/v1/revenue-report?month="+params.Month,
			a.alphaKey.Secret, nil, map[string]string{"X-Request-Id": id})
		done <- response{status, raw, err}
	}()
	select {
	case <-pause.paused:
	case reply := <-done:
		t.Fatalf("report returned before the usage posting read: %d %s %v", reply.status, reply.raw, reply.err)
	case <-ctx.Done():
		t.Fatal("report never reached the usage posting read")
	}
	s.owe(t, 10_000_000, "snapshot-usage")
	a.clock.Advance(time.Second)
	after := readReport()
	require.EqualValues(t, 5_000_000, usageRevenue(after), "discounted credit has five dollars of economic value")
	pause.release <- struct{}{}
	reply := <-done
	require.NoError(t, reply.err)
	require.Equal(t, http.StatusOK, reply.status, string(reply.raw))
	var overlapping billing.RevenueReport
	require.NoError(t, json.Unmarshal(reply.raw, &overlapping))
	require.Contains(t, []int64{usageRevenue(before), usageRevenue(after)}, usageRevenue(&overlapping), "the report reads one complete committed view")
}

// reportFigures is a month's revenue report in USD, each figure summed over
// its products.
func reportFigures(t *testing.T, a *authorityWorld, month string) map[billing.RevenueFigure]int64 {
	t.Helper()
	report, err := invoke[*billing.RevenueReport](t.Context(), a.alpha, "GetRevenueReport", billing.GetRevenueReportParams{Month: month})
	require.NoError(t, err)
	require.Equal(t, month, report.Month)
	require.Equal(t, "America/New_York", report.Timezone)
	out := map[billing.RevenueFigure]int64{}
	for _, line := range report.Lines {
		if line.Currency == "USD" {
			out[line.Figure] += parseUSD(t, line.Amount)
		}
	}
	return out
}

// planFigures is a report's figures of the plans and the purchase: what the
// world clock dates (credit and usage money is dated by the database's).
func planFigures(figures map[billing.RevenueFigure]int64) map[billing.RevenueFigure]int64 {
	out := map[billing.RevenueFigure]int64{}
	for _, f := range []billing.RevenueFigure{billing.RevenueFigureSubscriptionRevenue, billing.RevenueFigureOneTimeRevenue, billing.RevenueFigureRefunds,
		billing.RevenueFigureDeferredRevenueOpening, billing.RevenueFigureDeferredRevenueClosing} {
		if v := figures[f]; v != 0 {
			out[f] = v
		}
	}
	return out
}
