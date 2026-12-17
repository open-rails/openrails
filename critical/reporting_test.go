//go:build integration

package critical_test

import (
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/billing/ops"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/modules/dashboard"
	"github.com/open-rails/openrails/internal/stripemock"
	"github.com/stretchr/testify/require"
)

// The metrics measures as one measure per funnel and the health overview
// built on them, over real purchases, refunds, disputes and renewals.
func TestReporting(t *testing.T) {
	t.Run("OR-J53-S01/funnel-measures-agree-with-the-ones-they-replace-and-an-unknown-name-is-refused", consolidatedMeasures)
	t.Run("OR-J53-S02/the-overview-validates-for-every-profile-answers-for-an-empty-merchant-and-switches-currency", healthOverview)
	t.Run("OR-J53-S03/money-never-sums-across-currencies", moneyPerCurrency)
	t.Run("OR-J53-S04/a-sale-at-2330-in-the-accounting-timezone-counts-on-that-local-day", accountingDays)
	t.Run("OR-J53-S05/a-day-chart-across-a-midnight-clock-change-has-one-row-per-local-day", midnightTransition)
	t.Run("OR-J53-S08/a-sort-term-the-query-cannot-order-by-is-refused-on-its-order-param", orderRefusals)
	t.Run("OR-J53-S09/nmis-own-history-is-no-measure-authorizations-are-measured-on-attempts", noNMIHistory)
	t.Run("OR-J53-S42/metrics-rest-on-provider-records-and-name-nothing-an-import-left-unknown", noImportOnlyMetrics)
	t.Run("OR-J53-S45/a-dashboard-save-validates-in-the-merchants-accounting-zone", dashboardAccountingZone)
	t.Run("OR-J53-S46/a-query-whose-rows-pass-its-limit-says-it-was-truncated", truncatedRows)
	t.Run("OR-J53-S49/rebill-number-tracks-each-subscriptions-renewals-in-due-order", rebillNumberRetention)
}

func dashboardAccountingZone(t *testing.T) {
	a := newAuthorityWorld(t, func(w *world) {
		m := cfgMerchant(w.cfg, "alpha")
		m.Accounting = &billing.AccountingSettings{Timezone: "America/Los_Angeles"}
		setCfgMerchant(&w.cfg, "alpha", m)
	})
	q := billing.QueryMetricsParams{Measures: []string{"cash"}, By: []string{"time"}, Grain: "day",
		Range: &billing.MetricsRange{From: "2025-01-01T01:00:00Z", To: "2026-02-04T23:00:00Z"}}
	widget := ops.DashboardWidget{ID: "cash", Title: "Cash", Viz: "line", Grid: ops.DashboardGrid{W: 6, H: 4}, Query: q}
	_, err := invoke[*ops.Dashboard](t.Context(), a.alphaRemote, "SetDashboard", ops.SetDashboardParams{Widgets: []ops.DashboardWidget{widget}})
	var refusal *billing.StatusError
	require.ErrorAs(t, err, &refusal)
	require.Equal(t, http.StatusBadRequest, refusal.Status)
	require.Equal(t, billing.CodeDashboardInvalid, refusal.Code)
	listed, ok := refusal.Metadata["errors"].([]any)
	require.True(t, ok, "%v", refusal.Metadata)
	require.Len(t, listed, 1)
	field, ok := listed[0].(map[string]any)
	require.True(t, ok)
	require.Equal(t, "range_too_many_buckets", field["code"])
	require.Equal(t, "widgets[0].query.range", field["param"])
	_, err = invoke[*billing.MetricsResult](t.Context(), a.alphaRemote, "QueryMetrics", q)
	require.Equal(t, "range_too_many_buckets", metricRefusals(t, err)["range"]["code"])
}

// NMI's own transaction history is no measure: the schema names no
// nmi_history measure or nmi_kind dimension, and a query naming one is
// refused. Authorizations are measured on attempts.
func noNMIHistory(t *testing.T) {
	w := newWorld(t)
	schema, err := invoke[*billing.MetricsSchema](t.Context(), w.alpha, "GetMetricsSchema")
	require.NoError(t, err)
	var measures, dimensions []string
	for _, m := range schema.Measures {
		measures = append(measures, m.Name)
	}
	for _, d := range schema.Dimensions {
		dimensions = append(dimensions, d.Name)
	}
	require.Contains(t, measures, "authorization_rate")
	require.NotContains(t, measures, "nmi_history_authorizations")
	require.NotContains(t, dimensions, "nmi_kind")
	for _, c := range schema.Caveats {
		require.NotContains(t, c, "nmi_history")
	}
	_, err = invoke[*billing.MetricsResult](t.Context(), w.alpha, "QueryMetrics", billing.QueryMetricsParams{Measures: []string{"nmi_history_authorizations"}, Range: &billing.MetricsRange{Last: "90d"}})
	require.Equal(t, "unknown_measure", metricRefusals(t, err)["measures[0]"]["code"])
}

// Metrics read what providers recorded: the schema names no measure,
// dimension or value that stood for what an import did not know (undated
// renewals, unpriced subscriptions and sales, a host's reported outcomes,
// an opening, a renewal a host reported declined), and a query naming one is
// refused.
func noImportOnlyMetrics(t *testing.T) {
	w := newWorld(t)
	schema, err := invoke[*billing.MetricsSchema](t.Context(), w.alpha, "GetMetricsSchema")
	require.NoError(t, err)
	measures, values := []string{}, map[string][]string{}
	for _, m := range schema.Measures {
		measures = append(measures, m.Name)
	}
	for _, d := range schema.Dimensions {
		values[d.Name] = d.Values
	}
	require.Contains(t, measures, "renewals_due")
	for _, gone := range []string{"undated_renewals", "undated_renewal_mrr", "estimated_renewals_due", "unpriced_subscriptions", "unpriced_purchases"} {
		require.NotContains(t, measures, gone)
		_, err = invoke[*billing.MetricsResult](t.Context(), w.alpha, "QueryMetrics", billing.QueryMetricsParams{Measures: []string{gone}, Range: &billing.MetricsRange{Last: "30d"}})
		require.Equal(t, "unknown_measure", metricRefusals(t, err)["measures[0]"]["code"], gone)
	}
	require.NotContains(t, values, "evidence")
	_, err = invoke[*billing.MetricsResult](t.Context(), w.alpha, "QueryMetrics", billing.QueryMetricsParams{Measures: []string{"rebills"}, By: []string{"evidence"}, Range: &billing.MetricsRange{Last: "30d"}})
	require.Equal(t, "unknown_dimension", metricRefusals(t, err)["by[0]"]["code"])
	require.Contains(t, values["movement"], "new")
	require.NotContains(t, values["movement"], "opening")
	require.Contains(t, values["risk_reason"], "past_due")
	require.NotContains(t, values["risk_reason"], "renewal_declined")
	require.NotContains(t, billing.MRRRiskReasons(), billing.MRRRiskReason("renewal_declined"))
	for dim, value := range map[string]string{"movement": "opening", "risk_reason": "renewal_declined"} {
		measure := map[string]string{"movement": "mrr_movements", "risk_reason": "mrr_at_risk"}[dim]
		_, err = invoke[*billing.MetricsResult](t.Context(), w.alpha, "QueryMetrics", billing.QueryMetricsParams{Measures: []string{measure}, Range: &billing.MetricsRange{Last: "30d"},
			Filters: map[string][]string{dim: {value}}})
		require.Equal(t, "invalid_filter_value", metricRefusals(t, err)["filters."+dim]["code"], dim)
	}
}

// Each order term the query cannot sort by is refused on its own order[i]
// param: one naming both a measure and a dimension, a direction other than
// asc or desc, a measure the query does not ask for and a dimension it does
// not group by.
func orderRefusals(t *testing.T) {
	w := newWorld(t)
	_, err := invoke[*billing.MetricsResult](t.Context(), w.alpha, "QueryMetrics", billing.QueryMetricsParams{Measures: []string{"rebills"}, By: []string{"outcome"},
		Range: &billing.MetricsRange{Last: "30d"}, Order: []billing.MetricsOrder{
			{Measure: "rebills", Dimension: "outcome"}, {Measure: "rebills", Dir: "up"}, {Measure: "attempts"}, {Dimension: "currency"},
		}})
	refusals := metricRefusals(t, err)
	for _, param := range []string{"order[0]", "order[1].dir", "order[2].measure", "order[3].dimension"} {
		require.Contains(t, refusals, param, "%v", refusals)
		require.Equal(t, "invalid_order", refusals[param]["code"])
	}
	require.Len(t, refusals, 4, "%v", refusals)
	require.Equal(t, `each order term needs exactly one of "measure" or "dimension"`, refusals["order[0]"]["message"])
}

// truncatedRows: a series cut at its limit says so over the wire; the same
// series within it does not.
func truncatedRows(t *testing.T) {
	a, p := newPaymentWorld(t)
	sellOnce(t, a, p, "truncated-series", "USD", 10_000_000)
	query := billing.QueryMetricsParams{Measures: []string{"cash"}, By: []string{"time"}, Grain: "day", Range: &billing.MetricsRange{Last: "30d"}}
	whole, err := invoke[*billing.MetricsResult](t.Context(), a.alphaRemote, "QueryMetrics", query)
	require.NoError(t, err)
	require.False(t, whole.Truncated)
	require.Greater(t, len(whole.Rows), 10, "a zero-filled day series")
	query.Limit = ptr(10)
	cut, err := invoke[*billing.MetricsResult](t.Context(), a.alphaRemote, "QueryMetrics", query)
	require.NoError(t, err)
	require.Len(t, cut.Rows, 10)
	require.True(t, cut.Truncated, "the rows past the limit are reported, never dropped silently")
}

// Santiago moves its clocks from midnight to 01:00 each September: that day
// starts at the transition. A sale at 01:30 counts on it, and a day chart
// across it has one row per date, each starting at its first instant.
func midnightTransition(t *testing.T) {
	santiago, err := time.LoadLocation("America/Santiago")
	require.NoError(t, err)
	before, after := time.FixedZone("-04", -4*3600), time.FixedZone("-03", -3*3600)
	var shift time.Time
	a, p := newPaymentWorld(t, func(w *world) {
		shift = w.clock.nextZoneShift(santiago, time.Hour)
		w.clock.advanceTo(shift.Add(30 * time.Minute))
		m := cfgMerchant(w.cfg, "alpha")
		m.Accounting = &billing.AccountingSettings{Timezone: "America/Santiago"}
		setCfgMerchant(&w.cfg, "alpha", m)
	})
	sellOnce(t, a, p, "after-the-change", "USD", 10_000_000)
	y, m, d := shift.In(after).Date()
	require.True(t, shift.Equal(time.Date(y, m, d, 1, 0, 0, 0, after)), "the day starts at 01:00: %s", shift.In(after))
	date := func(offset int) string { return time.Date(y, m, d+offset, 0, 0, 0, 0, time.UTC).Format(time.DateOnly) }
	cash := map[string]int64{}
	var days []string
	for _, row := range metricTable(t, a.alpha, billing.QueryMetricsParams{Measures: []string{"cash"}, By: []string{"time"}, Grain: "day",
		Range: &billing.MetricsRange{From: date(-1), To: date(1)}, Filters: map[string][]string{"currency": {"USD"}}}) {
		day := fmt.Sprint(row["time"])
		days = append(days, day)
		cash[day] = whole(t, row["cash"])
	}
	at := func(day time.Time) string { return day.UTC().Format(time.RFC3339) }
	require.ElementsMatch(t, []string{
		at(time.Date(y, m, d-1, 0, 0, 0, 0, before)), at(shift), at(time.Date(y, m, d+1, 0, 0, 0, 0, after)),
	}, days, "one row per local day, the changed one from its transition")
	require.Equal(t, int64(10_000_000), cash[at(shift)])

	// Measures read from rollups kept per UTC date say so.
	schema, err := invoke[*billing.MetricsSchema](t.Context(), a.alpha, "GetMetricsSchema")
	require.NoError(t, err)
	utc := map[string]bool{}
	for _, m := range schema.Measures {
		utc[m.Name] = m.UTCDays
	}
	require.True(t, utc["vamp_ratio"])
	require.False(t, utc["cash"])
}

// A sale at 23:30 in Honolulu, ten hours behind UTC all year, falls on the
// next UTC day; a merchant keeping its books there sees it on its own day.
func accountingDays(t *testing.T) {
	honolulu, err := time.LoadLocation("Pacific/Honolulu")
	require.NoError(t, err)
	var sold time.Time
	a, p := newPaymentWorld(t, func(w *world) {
		sold = w.clock.nextLocalMidnight(honolulu).Add(23*time.Hour + 30*time.Minute)
		w.clock.advanceTo(sold)
		m := cfgMerchant(w.cfg, "alpha")
		m.Accounting = &billing.AccountingSettings{Timezone: "Pacific/Honolulu"}
		setCfgMerchant(&w.cfg, "alpha", m)
	})
	sellOnce(t, a, p, "late-night", "USD", 10_000_000)
	day := time.Date(sold.Year(), sold.Month(), sold.Day(), 0, 0, 0, 0, honolulu)
	q := billing.QueryMetricsParams{Measures: []string{"cash"}, By: []string{"time"}, Grain: "day",
		Range:   &billing.MetricsRange{From: day.Format("2006-01-02"), To: day.AddDate(0, 0, 1).Format("2006-01-02")},
		Filters: map[string][]string{"currency": {"USD"}}}
	result, err := invoke[*billing.MetricsResult](t.Context(), a.alpha, "QueryMetrics", q)
	require.NoError(t, err)
	require.Equal(t, "Pacific/Honolulu", result.Timezone)
	require.True(t, result.Range.From.Equal(day), "the range starts at the local midnight, %s", result.Range.From)
	cash := map[string]int64{}
	for _, row := range metricTable(t, a.alpha, q) {
		cash[fmt.Sprint(row["time"])] = whole(t, row["cash"])
	}
	require.Equal(t, map[string]int64{
		day.UTC().Format(time.RFC3339):                  10_000_000,
		day.AddDate(0, 0, 1).UTC().Format(time.RFC3339): 0,
	}, cash, "the sale counts on its local day")

	// Read both actual hours, from the aggregate and by invoker.
	customer := billing.CustomerID(uuid.MustParse(a.alice.ID))
	usageMeter(t, a.alpha, 200_000)
	_, err = a.alpha.Customers().Credit(t.Context(), []billing.CreateCreditGrantParams{{
		CustomerID: customer, Currency: "USD", Amount: "5", Source: "critical", SourceID: "hourly-usage",
	}})
	require.NoError(t, err)
	midday := usageInput(customer, "midday-work", 1)
	midday.Timestamp = day.Add(12*time.Hour + 15*time.Minute)
	late := usageInput(customer, "late-night-work", 1)
	late.Timestamp = sold
	require.Empty(t, createEvents(t, a.alpha, midday, late).Refused)
	a.clock.Advance(time.Minute)
	query := billing.QueryMetricsParams{Measures: []string{"usage_units", "usage_charged"}, By: []string{"time"}, Grain: "hour",
		Range:   &billing.MetricsRange{From: day.Format(time.RFC3339), To: day.AddDate(0, 0, 1).Format(time.RFC3339)},
		Filters: map[string][]string{"currency": {"USD"}}}
	checkHours := func(t *testing.T, q billing.QueryMetricsParams) {
		t.Helper()
		nonzero := map[string][2]int64{}
		for _, row := range metricTable(t, a.alpha, q) {
			units, charged := whole(t, row["usage_units"]), whole(t, row["usage_charged"])
			if units != 0 || charged != 0 {
				nonzero[fmt.Sprint(row["time"])] = [2]int64{units, charged}
			}
		}
		require.Equal(t, map[string][2]int64{
			day.Add(12 * time.Hour).UTC().Format(time.RFC3339): {1, 200_000},
			day.Add(23 * time.Hour).UTC().Format(time.RFC3339): {1, 200_000},
		}, nonzero)
	}
	t.Run("hourly-history", func(t *testing.T) { checkHours(t, query) })
	t.Run("hourly-by-invoker", func(t *testing.T) {
		invoker := query
		invoker.Filters = map[string][]string{"currency": {"USD"}, "invoker": {customer.String()}}
		checkHours(t, invoker)
	})
	t.Run("hourly-after-rollup", func(t *testing.T) {
		ageUsage(t, a.world, "id IN ('midday-work', 'late-night-work')", 2*time.Minute)
		rollUp(t, a.world)
		require.EqualValues(t, 2, rolledSums(t, a.world).Requests)
		checkHours(t, query)
	})
	query.Grain = "day"
	usage := only(t, metricTable(t, a.alpha, query))
	require.EqualValues(t, 2, whole(t, usage["usage_units"]))
	require.EqualValues(t, 400_000, whole(t, usage["usage_charged"]))
}

// Alice buys a $10 daily membership and four $100 invoices: one refunded $30,
// one charged back and the dispute won, one declined then paid by another
// card, one declined and left. Nothing renews the membership, so its renewal
// is missed.
func consolidatedMeasures(t *testing.T) {
	m := newMixedSale(t)
	a, p := m.a, m.p
	sub := buyMembership(t, a, a.alpha, p, 24)
	refunded := m.buy(t, "j53-refunded")
	refund, err := a.alpha.Payments().Refund(t.Context(), refunded, billing.RefundPaymentParams{Amount: "30", Reason: "Part back"}, openrails.WithIdempotencyKey("j53-refund"))
	require.NoError(t, err)
	require.Equal(t, billing.PaymentSucceeded, refund.Status)
	disputed := m.buy(t, "j53-disputed")
	charge, intent := m.charge(t, disputed)
	dispute := stripemock.Object{"id": "dp_j53", "object": "dispute", "amount": 10_000, "currency": "usd", "charge": charge, "payment_intent": intent, "status": "needs_response", "reason": "fraudulent", "created": a.clock.Now().Unix()}
	m.notice(t, "evt_j53_dispute", "charge.dispute.created", dispute)
	dispute["status"] = "won"
	m.notice(t, "evt_j53_dispute_won", "charge.dispute.closed", dispute)
	read, err := a.alpha.Payments().Get(t.Context(), disputed)
	require.NoError(t, err)
	require.Len(t, read.Refunds, 2, "the chargeback and the won dispute are recorded")
	recovered := m.decline(t, "j53-recovered")
	pay := billing.PayParams{Payment: billing.PaymentParams{Token: p.core.NewPaymentMethod(stripemock.Card{Brand: "visa", Last4: "4242"})}, ExpectedTotal: "100", Reusable: ptr(true)}
	status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions/"+recovered.String()+"/pay", a.aliceToken, pay, map[string]string{"Idempotency-Key": "j53-recovered-pay"})
	require.Contains(t, []int{http.StatusOK, http.StatusCreated}, status, string(raw))
	require.Equal(t, billing.InvoicePaid, paidCheckoutInvoice(t, a, raw).Status)
	m.decline(t, "j53-failed")

	from := a.clock.Now().Add(-time.Hour)
	due := *sub.CurrentPeriodEndsAt
	// As of two hours past due the renewal is missed and still in dunning;
	// sixteen days past, its dunning window has closed it uncollected.
	inDunning, closed := due.Add(2*time.Hour), due.Add(16*24*time.Hour)
	query := func(measures []string, to time.Time, by ...string) []map[string]any {
		return metricTable(t, a.alpha, billing.QueryMetricsParams{Measures: measures, By: by, Filters: map[string][]string{"currency": {"USD"}},
			Range: &billing.MetricsRange{From: from.Format(time.RFC3339), To: to.Format(time.RFC3339)}})
	}

	// cash is net_revenue in total, and by kind gross_revenue, refunds and
	// chargebacks (net of the won dispute), signed.
	require.Equal(t, int64(280_000_000), whole(t, only(t, query([]string{"cash"}, closed))["cash"]))
	require.Equal(t, map[string]int64{"payment": 310_000_000, "refund": -30_000_000, "chargeback": -100_000_000, "dispute_reversal": 100_000_000},
		split(t, query([]string{"cash"}, closed, "cash_kind"), "cash_kind", "cash"))
	// payments by kind are payment_count, refund_count and chargeback_count.
	require.Equal(t, map[string]int64{"sale": 4, "refund": 1, "chargeback": 1, "dispute_reversal": 1},
		split(t, query([]string{"payments"}, closed, "payment_kind"), "payment_kind", "payments"))
	rates := only(t, query([]string{"refund_rate", "chargeback_rate"}, closed))
	require.InDelta(t, 0.25, fraction(t, rates["refund_rate"]), 1e-12)
	require.InDelta(t, 0.25, fraction(t, rates["chargeback_rate"]), 1e-12)

	// attempts by outcome are approved_attempts and failed_attempts: what
	// the attempt list reads.
	listed, err := invoke[*billing.ListPage[billing.PaymentAttempt]](t.Context(), a.alpha, "ListPaymentAttempts", billing.PaymentAttemptListParams{PageRequest: billing.PageRequest{Limit: 100}, CustomerID: m.customer})
	require.NoError(t, err)
	require.Empty(t, listed.Next)
	answered := map[string]int64{}
	for _, attempt := range listed.Items {
		answered[string(attempt.Outcome)]++
	}
	require.Equal(t, int64(2), int64(len(listed.Items))-answered["approved"])
	attempts := query([]string{"attempts"}, closed, "outcome")
	require.Equal(t, answered, split(t, attempts, "outcome", "attempts"))
	rates = only(t, query([]string{"authorization_rate"}, closed))
	require.InDelta(t, float64(answered["approved"])/float64(answered["approved"]+answered["declined"]), fraction(t, rates["authorization_rate"]), 1e-12)

	// rebills is rebills_due; by outcome and first_outcome it is
	// rebills_open, rebills_missed and rebill_first_failures.
	require.Equal(t, map[string]int64{"open": 1}, split(t, query([]string{"rebills"}, inDunning, "outcome"), "outcome", "rebills"))
	require.Equal(t, map[string]int64{"missed": 1}, split(t, query([]string{"rebills"}, inDunning, "first_outcome"), "first_outcome", "rebills"))
	open := only(t, query([]string{"rebills", "rebill_rate", "first_try_rebill_approval_rate"}, inDunning))
	require.InDelta(t, 0.0, fraction(t, open["rebill_rate"]), 1e-12, "an open uncollected renewal counts in the denominator without right-censoring")
	require.Nil(t, open["first_try_rebill_approval_rate"], "a missed renewal had no first attempt")
	require.Equal(t, map[string]int64{"lost": 1}, split(t, query([]string{"rebills"}, closed, "outcome"), "outcome", "rebills"))
	lost := only(t, query([]string{"rebill_rate", "dunning_recovery_rate"}, closed))
	require.InDelta(t, 0.0, fraction(t, lost["rebill_rate"]), 1e-12)
	require.InDelta(t, 0.0, fraction(t, lost["dunning_recovery_rate"]), 1e-12)

	// A measure or dimension the registry does not serve is refused.
	_, err = invoke[*billing.MetricsResult](t.Context(), a.alpha, "QueryMetrics", billing.QueryMetricsParams{Measures: []string{"net_revenue"},
		Filters: map[string][]string{"attempt_kind": {"renewal"}}, Range: &billing.MetricsRange{Last: "30d"}})
	refusals := metricRefusals(t, err)
	require.Equal(t, "unknown_measure", refusals["measures[0]"]["code"])
	require.Equal(t, "unknown_filter_dimension", refusals["filters.attempt_kind"]["code"])
}

// decline posts a checkout the issuer declines; the 402 names the checkout
// session it left open.
func (m *mixedSale) decline(t *testing.T, key string) billing.CheckoutSessionID {
	t.Helper()
	input := billing.CreateMyCheckoutSessionParams{Lines: m.lines, ExpectedTotal: ptr(catalog.Decimal("100")), Reusable: ptr(true),
		Payment: &billing.PaymentParams{Token: m.p.core.NewPaymentMethod(stripemock.Card{Brand: "visa", Last4: "0002", Decline: "insufficient_funds"})}}
	status, raw := m.a.request(t, http.MethodPost, "/v1/me/checkout-sessions", m.a.aliceToken, input, map[string]string{"Idempotency-Key": key})
	require.Equal(t, http.StatusPaymentRequired, status, string(raw))
	var refused struct {
		Error billing.ErrorDetails `json:"error"`
	}
	require.NoError(t, json.Unmarshal(raw, &refused))
	require.NotNil(t, refused.Error.CheckoutSession, string(raw))
	require.Equal(t, billing.CheckoutSessionOpen, refused.Error.CheckoutSession.Status)
	return refused.Error.CheckoutSession.ID
}

// Alpha sells a membership by card; beta has nothing yet.
func healthOverview(t *testing.T) {
	a, p := newPaymentWorld(t)
	buyMembership(t, a, a.alpha, p, 24)
	sellOnce(t, a, p, "euro", "EUR", 50_000_000)

	board, err := invoke[*ops.Dashboard](t.Context(), a.alpha, "GetDashboard")
	require.NoError(t, err)
	require.True(t, board.IsDefault)
	require.Equal(t, &ops.DashboardProfile{Subscriptions: true, CardPayments: true, Checkouts: true}, board.Profile)
	sections := map[string]bool{}
	for _, w := range board.Widgets {
		if w.Viz == dashboard.Heading {
			sections[w.Title] = true
		}
	}
	require.Equal(t, map[string]bool{"Forecast": true, "Overview": true, "Members and revenue": true, "Retention": true, "Payment health": true, "Checkout and customers": true}, sections,
		"no credits or usage section without credits or usage")
	require.Equal(t, dashboard.Heading, board.Widgets[0].Viz)
	require.Equal(t, "section-overview", board.Widgets[0].ID, "a subscription business leads with its Overview section")
	require.Equal(t, "section-forecast", widget(t, board.Widgets, "section-forecast").ID, "a subscription business includes its Forecast section")
	mrrWidget := widget(t, board.Widgets, "kpi-mrr")
	require.Equal(t, "kpi", mrrWidget.Viz)
	require.Equal(t, "mrr", mrrWidget.Query.Measures[0], "a subscription business leads its historical overview with MRR")
	var expectedRenewals *ops.DashboardWidget
	for i := range board.Widgets {
		if board.Widgets[i].ID == "kpi-expected-renewals" {
			expectedRenewals = &board.Widgets[i]
			break
		}
	}
	require.NotNil(t, expectedRenewals, "a subscription business includes expected renewal revenue in its Forecast section")
	require.Equal(t, dashboard.Forecast, expectedRenewals.Viz)
	require.Equal(t, "expected_renewal_revenue", expectedRenewals.Query.Measures[0])

	// The currency switch lists each currency with cash, apart, and filters
	// every widget to one: no widget's money ever adds the other currency.
	window := &billing.MetricsRange{Last: "30d"}
	require.Equal(t, map[string]int64{"USD": amount("10 USD"), "EUR": amount("50 EUR")},
		split(t, metricTable(t, a.alpha, billing.QueryMetricsParams{Measures: []string{"cash"}, By: []string{"currency"}, Range: window}), "currency", "cash"))
	for currency, cash := range map[string]int64{"USD": amount("10 USD"), "EUR": amount("50 EUR")} {
		for id, rows := range overviewAnswers(t, a.alpha, board.Widgets, currency) {
			var sum int64
			for _, row := range rows {
				require.NotContains(t, row, "currency", "%s under %s keeps no other currency", id, currency)
				if value, ok := row["cash"]; ok {
					sum += whole(t, value)
				}
			}
			if slices.Contains(cashWidgets, id) {
				require.Equal(t, cash, sum, "%s under %s", id, currency)
			}
		}
	}

	// An empty merchant's overview is its core historical preview tiles above
	// its Forecast preview section, and every one of them answers.
	empty, err := invoke[*ops.Dashboard](t.Context(), a.beta, "GetDashboard")
	require.NoError(t, err)
	require.True(t, empty.IsDefault)
	require.Equal(t, &ops.DashboardProfile{}, empty.Profile)
	require.Len(t, empty.Widgets, 8)
	for _, w := range empty.Widgets {
		require.Contains(t, []string{"kpi", dashboard.Heading, dashboard.Forecast}, w.Viz, w.ID)
	}
	overviewAnswers(t, a.beta, empty.Widgets, "")

	// Every profile's overview is a layout the merchant may save.
	all := ops.DashboardProfile{Subscriptions: true, CardPayments: true, Usage: true, Credits: true, Checkouts: true}
	for bits := range 32 {
		profile := ops.DashboardProfile{Subscriptions: bits&1 != 0, CardPayments: bits&2 != 0, Usage: bits&4 != 0, Credits: bits&8 != 0, Checkouts: bits&16 != 0}
		for _, basis := range []billing.AccountingBasis{billing.AccountingCash, billing.AccountingAccrual} {
			saved, err := invoke[*ops.Dashboard](t.Context(), a.beta, "SetDashboard", ops.SetDashboardParams{Widgets: dashboard.DefaultWidgets(profile, basis)})
			require.NoError(t, err, "%+v %s", profile, basis)
			require.False(t, saved.IsDefault)
		}
	}
	saved, err := invoke[*ops.Dashboard](t.Context(), a.beta, "GetDashboard")
	require.NoError(t, err)
	require.Nil(t, saved.Profile)
	require.Len(t, saved.Widgets, len(dashboard.DefaultWidgets(all, billing.AccountingAccrual)))
	overviewAnswers(t, a.beta, saved.Widgets, "")

	// Nothing saves a removed measure.
	stale := ops.DashboardWidget{ID: "net", Title: "Net revenue", Viz: "stat", Grid: ops.DashboardGrid{W: 3, H: 2},
		Query: billing.QueryMetricsParams{Measures: []string{"net_revenue"}, Range: &billing.MetricsRange{Last: "30d"}}}
	_, err = invoke[*ops.Dashboard](t.Context(), a.beta, "SetDashboard", ops.SetDashboardParams{Widgets: []ops.DashboardWidget{stale}})
	var refusal *billing.StatusError
	require.ErrorAs(t, err, &refusal)
	require.Equal(t, billing.CodeDashboardInvalid, refusal.Code)
}

// cashWidgets are the overview's widgets over cash alone.
var cashWidgets = []string{"kpi-cash", "cash-by-kind", "cash-by-psp"}

// overviewAnswers runs every widget as the console draws it: under the
// page's currency where all its measures take one, a kpi with its sparkline
// by time. It returns each widget's rows.
func overviewAnswers(t *testing.T, client *openrails.Client, widgets []ops.DashboardWidget, currency string) map[string][]map[string]any {
	t.Helper()
	schema, err := invoke[*billing.MetricsSchema](t.Context(), client, "GetMetricsSchema")
	require.NoError(t, err)
	dims := map[string][]string{}
	for _, m := range schema.Measures {
		dims[m.Name] = m.Dims
	}
	out := map[string][]map[string]any{}
	for _, w := range widgets {
		if dashboard.Queryless(w.Viz) {
			require.Empty(t, w.Query.Measures, w.ID)
			continue
		}
		q := w.Query
		switched := currency != ""
		for _, measure := range q.Measures {
			switched = switched && slices.Contains(dims[measure], "currency")
		}
		if switched {
			q.Filters = maps.Clone(q.Filters)
			if q.Filters == nil {
				q.Filters = map[string][]string{}
			}
			q.Filters["currency"] = []string{currency}
		}
		out[w.ID] = metricTable(t, client, q)
		if w.Viz == "kpi" {
			spark := q
			spark.By, spark.Grain, spark.Compare = append([]string{"time"}, q.By...), "auto", ""
			metricTable(t, client, spark)
		}
		if w.Chart != nil {
			chart := billing.QueryMetricsParams{Measures: w.Chart.Measures, By: append([]string{"time"}, w.Chart.By...), Grain: "auto",
				Filters: maps.Clone(w.Chart.Filters), Range: q.Range}
			takes := currency != ""
			for _, measure := range chart.Measures {
				takes = takes && slices.Contains(dims[measure], "currency")
			}
			if takes {
				if chart.Filters == nil {
					chart.Filters = map[string][]string{}
				}
				chart.Filters["currency"] = []string{currency}
			}
			out[w.ID+":chart"] = metricTable(t, client, chart)
		}
	}
	return out
}

// sellOnce is alice buying one consumable in currency, paid by card.
func sellOnce(t *testing.T, a *authorityWorld, p *providerLedger, key string, currency catalog.Currency, amount int64) {
	t.Helper()
	product, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: key, DisplayName: key, Ownership: catalog.OwnershipConsumable, Entitlements: []string{key + ":owned"}})
	require.NoError(t, err)
	dec := decIn(amount, currency)
	price, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: product.ID, Key: key, Currency: currency, Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: dec}})
	require.NoError(t, err)
	input := billing.CreateMyCheckoutSessionParams{Lines: []billing.LineParams{{PriceID: price.ID}}, ExpectedTotal: ptr(dec), Reusable: ptr(true),
		Payment: &billing.PaymentParams{Token: p.core.NewPaymentMethod(stripemock.Card{Brand: "visa", Last4: "4242"})}}
	status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, input, map[string]string{"Idempotency-Key": key})
	require.Equal(t, http.StatusCreated, status, string(raw))
	invoice := paidCheckoutInvoice(t, a, raw)
	require.Equal(t, billing.InvoicePaid, invoice.Status)
}

// A USD membership and a EUR sale, and credit held in two of the merchant's
// units.
func moneyPerCurrency(t *testing.T) {
	a, p := newPaymentWorld(t, func(w *world) {
		alpha := cfgMerchant(w.cfg, "alpha")
		alpha.PricingUnits = append(alpha.PricingUnits, goldUnit)
		setCfgMerchant(&w.cfg, "alpha", alpha)
	})
	sub := buyMembership(t, a, a.alpha, p, 24)
	sellOnce(t, a, p, "euro", "EUR", 50_000_000)
	_, err := a.alpha.Customers().Credit(t.Context(), []billing.CreateCreditGrantParams{
		{CustomerID: sub.CustomerID, Currency: walletUnit, Amount: decCredits(2_000_000), Source: "critical", SourceID: "credits"},
		{CustomerID: sub.CustomerID, Currency: "GOLD", Amount: "3000000", Source: "critical", SourceID: "gold"},
	})
	require.NoError(t, err)
	window := &billing.MetricsRange{From: a.clock.Now().Add(-time.Hour).Format(time.RFC3339), To: a.clock.Now().Add(time.Hour).Format(time.RFC3339)}

	// Without one currency named, every money measure is split by currency.
	schema, err := invoke[*billing.MetricsSchema](t.Context(), a.alpha, "GetMetricsSchema")
	require.NoError(t, err)
	var money []string
	for _, m := range schema.Measures {
		if m.Money {
			money = append(money, m.Name)
			var per []string
			if m.Per != "" {
				per = []string{m.Per}
			}
			result, err := invoke[*billing.MetricsResult](t.Context(), a.alpha, "QueryMetrics", billing.QueryMetricsParams{Measures: []string{m.Name}, By: per, Range: window})
			require.NoError(t, err, m.Name)
			require.Contains(t, result.Columns, billing.MetricsColumn{Name: "currency", Kind: "dimension"}, m.Name)
		}
	}
	require.Subset(t, money, []string{"cash", "mrr", "credits_sold", "usage_charged", "recognized_revenue", "balance"})
	perCurrency := map[string]int64{"USD": amount("10 USD"), "EUR": amount("50 EUR")}
	require.Equal(t, perCurrency, split(t, metricTable(t, a.alpha, billing.QueryMetricsParams{Measures: []string{"cash"}, Range: window}), "currency", "cash"))
	require.Equal(t, perCurrency, split(t, metricTable(t, a.alpha, billing.QueryMetricsParams{Measures: []string{"cash"}, Range: window,
		Filters: map[string][]string{"currency": {"usd", "EUR"}}}), "currency", "cash"), "two currencies named stay apart")
	require.Equal(t, map[string]int64{walletUnit: 2_000_000, "GOLD": 3_000_000},
		split(t, metricTable(t, a.alpha, billing.QueryMetricsParams{Measures: []string{"balance"}, Range: window,
			Filters: map[string][]string{"account": {"customer_units"}}}), "currency", "balance"))
	mrr := split(t, metricTable(t, a.alpha, billing.QueryMetricsParams{Measures: []string{"mrr"}, Range: window}), "currency", "mrr")
	require.Equal(t, []string{"USD"}, slices.Collect(maps.Keys(mrr)))
	// Grouped by PSP or time, each row is one currency's.
	for _, by := range [][]string{{"psp"}, {"time", "cash_kind"}} {
		rows := metricTable(t, a.alpha, billing.QueryMetricsParams{Measures: []string{"cash"}, By: by, Grain: "auto", Range: window})
		require.Equal(t, perCurrency, split(t, rows, "currency", "cash"), "%v", by)
	}
	// One currency named answers it alone.
	euro := only(t, metricTable(t, a.alpha, billing.QueryMetricsParams{Measures: []string{"cash"}, Range: window, Filters: map[string][]string{"currency": {"EUR"}}}))
	require.NotContains(t, euro, "currency")
	require.Equal(t, int64(50_000_000), whole(t, euro["cash"]))
	// Money beside a measure with no currency is refused, never summed.
	_, err = invoke[*billing.MetricsResult](t.Context(), a.alpha, "QueryMetrics", billing.QueryMetricsParams{Measures: []string{"cash", "customers_at_depletion_risk"}, Range: window})
	require.Contains(t, metricRefusals(t, err), "measures")
}

// metricTable runs q and keys each row's cells by column name. Money cells are
// verified to arrive as major-unit decimal strings and parsed at their row's
// currency scale into metricMoney so callers can assert exact native totals.
func metricTable(t *testing.T, client *openrails.Client, q billing.QueryMetricsParams) []map[string]any {
	t.Helper()
	result, err := invoke[*billing.MetricsResult](t.Context(), client, "QueryMetrics", q)
	require.NoError(t, err, "%+v", q)
	scales := map[string]int{}
	scaleFor := func(cur string) int {
		if s, ok := scales[cur]; ok {
			return s
		}
		s := decScale(t, client, cur)
		scales[cur] = s
		return s
	}
	rows := make([]map[string]any, 0, len(result.Rows))
	for _, row := range result.Rows {
		cells := map[string]any{}
		for i, column := range result.Columns {
			if column.Unit != "money" {
				cells[column.Name] = row[i]
			}
		}
		cur := ""
		if c, ok := cells["currency"].(string); ok {
			cur = c
		} else if f := q.Filters["currency"]; len(f) == 1 {
			cur = f[0]
		}
		for i, column := range result.Columns {
			if column.Unit != "money" {
				continue
			}
			if row[i] == nil {
				cells[column.Name] = nil
				continue
			}
			raw, ok := row[i].(string)
			require.True(t, ok, "money cell %s must be a decimal string, got %T (%v)", column.Name, row[i], row[i])
			native, err := catalog.Decimal(raw).ParseInt64(scaleFor(cur))
			require.NoError(t, err, "money cell %s (%s) = %q", column.Name, cur, raw)
			cells[column.Name] = metricMoney{raw: raw, native: native}
		}
		rows = append(rows, cells)
	}
	return rows
}

// only is a result's one row.
func only(t *testing.T, rows []map[string]any) map[string]any {
	t.Helper()
	require.Len(t, rows, 1)
	return rows[0]
}

// split totals measure per value of dim; a value with nothing is absent.
func split(t *testing.T, rows []map[string]any, dim, measure string) map[string]int64 {
	t.Helper()
	out := map[string]int64{}
	for _, row := range rows {
		if n := whole(t, row[measure]); n != 0 {
			out[fmt.Sprint(row[dim])] += n
		}
	}
	return out
}

// whole reads a count or a metricMoney cell exactly.
func whole(t *testing.T, cell any) int64 {
	t.Helper()
	switch v := cell.(type) {
	case metricMoney:
		return v.native
	case int64:
		return v
	case json.Number:
		n, err := v.Int64()
		require.NoError(t, err)
		return n
	case float64:
		require.Equal(t, math.Trunc(v), v, "a whole cell")
		return int64(v)
	}
	t.Fatalf("not a count or a metricMoney cell: %#v", cell)
	return 0
}

// fraction reads a ratio; nil (nothing to divide by) fails.
func fraction(t *testing.T, cell any) float64 {
	t.Helper()
	switch v := cell.(type) {
	case float64:
		return v
	case json.Number:
		f, err := v.Float64()
		require.NoError(t, err)
		return f
	}
	t.Fatalf("not a ratio: %#v", cell)
	return 0
}

// metricRefusals are a refused query's field errors, by param.
func metricRefusals(t *testing.T, err error) map[string]map[string]any {
	t.Helper()
	var refusal *billing.StatusError
	require.ErrorAs(t, err, &refusal)
	require.Equal(t, http.StatusBadRequest, refusal.Status)
	require.Equal(t, billing.CodeMetricsQueryInvalid, refusal.Code)
	listed, ok := refusal.Metadata["errors"].([]any)
	require.True(t, ok, "%v", refusal.Metadata)
	out := map[string]map[string]any{}
	for _, item := range listed {
		fe, ok := item.(map[string]any)
		require.True(t, ok)
		out[fmt.Sprint(fe["param"])] = fe
	}
	return out
}

// Alice renews six times (with a declined-then-recovered 2nd renewal) and
// leaves a 7th unattempted; Bob renews once and loses his 2nd renewal.
// rebill_number numbers each subscription's renewals in due order (1..4, 5+),
// independent of the query window and of retries within a cycle.
func rebillNumberRetention(t *testing.T) {
	day := 24 * time.Hour
	period := 30 * day
	a, p, subA := purchasedMembership(t, 30*24)
	require.NotNil(t, subA.PriceID)

	// Enroll Bob on the same recurring price with a distinct card.
	bobToken := p.core.NewPaymentMethod(stripemock.Card{Brand: "visa", Last4: "4243"})
	bobInput := billing.CreateMyCheckoutSessionParams{
		Lines:         []billing.LineParams{{PriceID: *subA.PriceID}},
		ExpectedTotal: ptr(decUSD(10_000_000)),
		Reusable:      ptr(true),
		Payment:       &billing.PaymentParams{Token: bobToken},
	}
	status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.bobToken, bobInput, map[string]string{"Idempotency-Key": "j53-s49-bob"})
	require.Equal(t, http.StatusCreated, status, string(raw))
	bobInv := paidCheckoutInvoiceOf(t, a.alpha, raw)
	require.Len(t, bobInv.Lines, 1)
	require.NotNil(t, bobInv.Lines[0].SubscriptionID)
	subB, err := a.alpha.Subscriptions().Get(t.Context(), *bobInv.Lines[0].SubscriptionID)
	require.NoError(t, err)

	from := a.clock.Now().Add(-time.Hour)
	due1 := *subA.CurrentPeriodEndsAt
	enableLifecycleMaintenance(t, a)
	fleet := startFleet(t, a.world)

	awaitRenewed := func(subID billing.SubscriptionID, prevDue time.Time, msg string) time.Time {
		t.Helper()
		var nextDue time.Time
		eventually(t, func() bool {
			cur, err := a.alpha.Subscriptions().Get(t.Context(), subID)
			if err != nil || cur.Status != billing.SubscriptionActive || cur.CurrentPeriodStartsAt == nil || cur.CurrentPeriodEndsAt == nil {
				return false
			}
			if !cur.CurrentPeriodStartsAt.Equal(prevDue) {
				return false
			}
			nextDue = *cur.CurrentPeriodEndsAt
			return true
		}, 20*time.Second, 20*time.Millisecond, msg)
		return nextDue
	}

	// Renewal 1: both Alice and Bob succeed on first try.
	a.clock.advanceTo(due1)
	runRegistered(t, fleet, "openrails.billing_pass", 2)
	due2 := awaitRenewed(subA.ID, due1, "alice 1st renewal succeeds")
	bobDue2 := awaitRenewed(subB.ID, *subB.CurrentPeriodEndsAt, "bob 1st renewal succeeds")

	// Renewal 2: both decline on first try; Alice recovers on dunning retry,
	// Bob fails with a non-recoverable decline and closes lost.
	p.core.SetDecline("4242", "insufficient_funds")
	p.core.SetDecline("4243", "insufficient_funds")
	if bobDue2.After(due2) {
		a.clock.advanceTo(bobDue2)
	} else {
		a.clock.advanceTo(due2)
	}
	runRegistered(t, fleet, "openrails.billing_pass", 2)
	retryA := scheduledRenewalRetry(t, a, subA.ID, 1)
	retryB := scheduledRenewalRetry(t, a, subB.ID, 1)

	p.core.SetDecline("4242", "")
	p.core.SetDecline("4243", "stolen_card")
	if retryB.After(retryA) {
		retryA = retryB
	}
	a.clock.advanceTo(retryA)
	runRegistered(t, fleet, "openrails.billing_pass", 2)
	due3 := awaitRenewed(subA.ID, due2, "alice 2nd renewal recovers on retry")
	eventually(t, func() bool {
		curB, err := a.alpha.Subscriptions().Get(t.Context(), subB.ID)
		return err == nil && curB.Status == billing.SubscriptionEnded
	}, 20*time.Second, 20*time.Millisecond, "bob 2nd renewal ends lost after stolen_card decline")

	// Renewals 3, 4, 5 and 6 on Alice succeed on first try.
	due4 := func() time.Time {
		a.clock.advanceTo(due3)
		runRegistered(t, fleet, "openrails.billing_pass", 2)
		return awaitRenewed(subA.ID, due3, "alice 3rd renewal succeeds")
	}()
	due5 := func() time.Time {
		a.clock.advanceTo(due4)
		runRegistered(t, fleet, "openrails.billing_pass", 2)
		return awaitRenewed(subA.ID, due4, "alice 4th renewal succeeds")
	}()
	due6 := func() time.Time {
		a.clock.advanceTo(due5)
		runRegistered(t, fleet, "openrails.billing_pass", 2)
		return awaitRenewed(subA.ID, due5, "alice 5th renewal succeeds")
	}()
	due7 := func() time.Time {
		a.clock.advanceTo(due6)
		runRegistered(t, fleet, "openrails.billing_pass", 2)
		return awaitRenewed(subA.ID, due6, "alice 6th renewal succeeds")
	}()
	require.Equal(t, period, due7.Sub(due6))

	// Schema exposes rebill_number with its closed values on all rebill-family measures.
	schema, err := invoke[*billing.MetricsSchema](t.Context(), a.alpha, "GetMetricsSchema")
	require.NoError(t, err)
	var rebillNumDim *billing.MetricsDimension
	for i := range schema.Dimensions {
		if schema.Dimensions[i].Name == "rebill_number" {
			rebillNumDim = &schema.Dimensions[i]
			break
		}
	}
	require.NotNil(t, rebillNumDim, "schema exposes rebill_number dimension")
	require.Equal(t, []string{"1", "2", "3", "4", "5+"}, rebillNumDim.Values)
	for _, mName := range []string{"rebills", "rebill_rate", "first_try_rebill_approval_rate", "dunning_recovery_rate"} {
		var found bool
		for _, m := range schema.Measures {
			if m.Name == mName {
				found = true
				require.Contains(t, m.Dims, "rebill_number", "measure %s includes rebill_number", mName)
			}
		}
		require.True(t, found, "measure %s present in schema", mName)
	}

	// Full window through due6: counts and rates per rebill_number.
	fullRange := &billing.MetricsRange{From: from.Format(time.RFC3339), To: due6.Add(time.Hour).Format(time.RFC3339)}
	rows := metricTable(t, a.alpha, billing.QueryMetricsParams{
		Measures: []string{"rebills", "rebill_rate", "first_try_rebill_approval_rate"},
		By:       []string{"rebill_number"},
		Range:    fullRange,
	})
	require.Equal(t, map[string]int64{"1": 2, "2": 2, "3": 1, "4": 1, "5+": 2}, split(t, rows, "rebill_number", "rebills"))
	byNum := map[string]map[string]any{}
	for _, row := range rows {
		byNum[fmt.Sprint(row["rebill_number"])] = row
	}
	require.InDelta(t, 1.0, fraction(t, byNum["1"]["rebill_rate"]), 1e-12)
	require.InDelta(t, 0.5, fraction(t, byNum["2"]["rebill_rate"]), 1e-12)
	require.InDelta(t, 1.0, fraction(t, byNum["3"]["rebill_rate"]), 1e-12)
	require.InDelta(t, 1.0, fraction(t, byNum["4"]["rebill_rate"]), 1e-12)
	require.InDelta(t, 1.0, fraction(t, byNum["5+"]["rebill_rate"]), 1e-12)
	require.InDelta(t, 1.0, fraction(t, byNum["1"]["first_try_rebill_approval_rate"]), 1e-12)
	require.InDelta(t, 0.0, fraction(t, byNum["2"]["first_try_rebill_approval_rate"]), 1e-12)
	require.InDelta(t, 1.0, fraction(t, byNum["3"]["first_try_rebill_approval_rate"]), 1e-12)

	// Filtering by rebill_number=2 gives exact dunning_recovery_rate (Alice recovered, Bob lost).
	rec2 := only(t, metricTable(t, a.alpha, billing.QueryMetricsParams{
		Measures: []string{"rebills", "rebill_rate", "dunning_recovery_rate"},
		Filters:  map[string][]string{"rebill_number": {"2"}},
		Range:    fullRange,
	}))
	require.Equal(t, int64(2), whole(t, rec2["rebills"]))
	require.InDelta(t, 0.5, fraction(t, rec2["rebill_rate"]), 1e-12)
	require.InDelta(t, 0.5, fraction(t, rec2["dunning_recovery_rate"]), 1e-12)

	// Sub-window starting at due3 keeps true ordinals (3, 4, 5+) rather than renumbering from 1.
	lateRange := &billing.MetricsRange{From: due3.Add(-time.Hour).Format(time.RFC3339), To: due6.Add(time.Hour).Format(time.RFC3339)}
	lateRows := metricTable(t, a.alpha, billing.QueryMetricsParams{
		Measures: []string{"rebills"},
		By:       []string{"rebill_number"},
		Range:    lateRange,
	})
	require.Equal(t, map[string]int64{"3": 1, "4": 1, "5+": 2}, split(t, lateRows, "rebill_number", "rebills"))

	// Unattempted engine renewal at due7 (past 1h deadline without running billing_pass)
	// still gets its true rebill_number ("5+").
	missedRange := &billing.MetricsRange{From: due7.Add(-time.Hour).Format(time.RFC3339), To: due7.Add(2 * time.Hour).Format(time.RFC3339)}
	missedRows := metricTable(t, a.alpha, billing.QueryMetricsParams{
		Measures: []string{"rebills"},
		By:       []string{"rebill_number"},
		Filters:  map[string][]string{"first_outcome": {"missed"}},
		Range:    missedRange,
	})
	require.Equal(t, map[string]int64{"5+": 1}, split(t, missedRows, "rebill_number", "rebills"))

	// Out-of-vocabulary rebill_number filter is refused.
	_, err = invoke[*billing.MetricsResult](t.Context(), a.alpha, "QueryMetrics", billing.QueryMetricsParams{
		Measures: []string{"rebill_rate"},
		Filters:  map[string][]string{"rebill_number": {"0"}},
		Range:    fullRange,
	})
	require.Equal(t, "invalid_filter_value", metricRefusals(t, err)["filters.rebill_number"]["code"])
}
