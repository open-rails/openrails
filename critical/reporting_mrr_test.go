//go:build integration

package critical_test

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/billing/ops"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/disputerules"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/dashboard"
	"github.com/open-rails/openrails/internal/modules/metrics"
	"github.com/open-rails/openrails/internal/sqlschema"
	"github.com/open-rails/openrails/internal/stripemock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Recurring revenue reporting: the MRR measures over four months of two
// customers, the dispute programs' levels on the overview, and the facts
// that answer every MRR measure.
func TestReportingMRR(t *testing.T) {
	t.Run("OR-J53-S06/recurring-measures-over-four-months-equal-the-movements", recurringMeasures)
	t.Run("OR-J53-S07/the-chargeback-ratio-tile-and-charts-carry-the-dispute-programs-levels", programLevels)
	t.Run("OR-J42-S30/every-mrr-measure-reads-its-facts-in-one-index-only-range-scan-bounded-by-their-instant", mrrOnFacts)
	t.Run("OR-J42-S32/mrr-leaving-a-product-a-currency-and-a-customer-settles", mrrLeaves)
	t.Run("OR-J42-S33/a-refund-that-revokes-access-keeps-the-mrr-and-the-cancel-takes-the-customer-out-once", mrrRefunded)
	t.Run("OR-J42-S51/a-metrics-read-compiles-nothing-even-where-postgresql-would-jit-every-plan", metricsWithoutJIT)
	t.Run("OR-J42-S52/one-batch-answers-each-query-as-it-alone-would-the-pages-currency-applied-and-settled-first", metricsBatch)
	t.Run("OR-J53-S31/a-level-reads-each-day-as-it-ends-its-last-point-its-figure", levelsAsDaysEnd)
}

// Alice subscribes at 10:00 on day 1 and Bob at 09:00 on day 3, two hours
// before the read. MRR, subscribers and members read each day as it ended,
// named by its start, and the day in progress as of the read: nothing on
// day 0, Alice on days 1 and 2, both on day 3, which is each one's figure.
func levelsAsDaysEnd(t *testing.T) {
	day := 24 * time.Hour
	var d0 time.Time
	a, p := newPaymentWorld(t, func(w *world) {
		d0 = w.clock.nextLocalMidnight(time.UTC)
		w.clock.advanceTo(d0.Add(day + 10*time.Hour))
	})
	plan := mrrPlan(t, a.alpha, "levels-monthly", billing.CreatePriceParams{Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(10_000_000), BillingIntervalHours: ptr(720), AccessDurationHours: ptr(720)}})
	buyCard(t, a, p, a.aliceToken, plan, "levels-alice", "4242")
	a.clock.advanceTo(d0.Add(3*day + 9*time.Hour))
	buyCard(t, a, p, a.bobToken, plan, "levels-bob", "4343")
	a.clock.Advance(2 * time.Hour)

	days := &billing.MetricsRange{From: d0.Format(time.DateOnly), To: d0.Add(3 * day).Format(time.DateOnly)}
	for measure, want := range map[string][]int64{"mrr": {0, 10_000_000, 10_000_000, 20_000_000}, "subscribers": {0, 1, 1, 2}, "members": {0, 1, 1, 2}} {
		q := billing.QueryMetricsParams{Measures: []string{measure}, By: []string{"time"}, Grain: "day", Range: days}
		if measure == "mrr" {
			q.Filters = map[string][]string{"currency": {"USD"}}
		}
		rows := metricTable(t, a.alpha, q)
		require.Len(t, rows, 4, measure)
		got := make([]int64, len(rows))
		for i, row := range rows {
			require.Equal(t, d0.Add(time.Duration(i)*day).Format(time.RFC3339), row["time"], "%s: day %d is named by its start", measure, i)
			got[i] = whole(t, row[measure])
		}
		require.Equal(t, want, got, "%s as each day ended, day 3 as of the read", measure)
		q.By, q.Grain = nil, ""
		require.Equal(t, want[3], whole(t, only(t, metricTable(t, a.alpha, q))[measure]), "%s: the last point is the figure", measure)
	}
}

// A page's queries in one batch: the page's settlement comes first (its
// range's currencies, the most cash first, and the one applied); each
// query is answered on its own line as the same query alone answers, the
// page's currency applied where its measures take one; a query asked twice
// is answered twice; an invalid one is refused on its own line.
func metricsBatch(t *testing.T) {
	a, _, _ := purchasedMembership(t)
	month := &billing.MetricsRange{Last: "30d"}
	mrr := billing.QueryMetricsParams{Measures: []string{"mrr"}, Range: month}
	byTime := billing.QueryMetricsParams{Measures: []string{"mrr"}, By: []string{"time"}, Grain: "day", Range: month}
	var lines []billing.MetricsBatchAnswer
	require.NoError(t, queryMetricsBatch(t.Context(), a.alpha, billing.QueryMetricsBatchParams{
		Page: &billing.MetricsPage{Range: *month},
		Queries: []billing.MetricsBatchQuery{
			{ID: "tile", Query: mrr}, {ID: "chart", Query: byTime}, {ID: "again", Query: mrr},
			{ID: "bad", Query: billing.QueryMetricsParams{Measures: []string{"mrrr"}, Range: month}},
		},
	}, func(line billing.MetricsBatchAnswer) error {
		lines = append(lines, line)
		return nil
	}))
	require.Len(t, lines, 5)
	page := lines[0].Page
	require.NotNil(t, page, "the page's settlement comes first")
	require.Nil(t, lines[0].ID)
	require.Equal(t, []catalog.Currency{"USD"}, page.Currencies)
	require.NotNil(t, page.Currency)
	require.Equal(t, catalog.Currency("USD"), *page.Currency)
	answers := map[string]billing.MetricsBatchAnswer{}
	for _, line := range lines[1:] {
		require.Nil(t, line.Page)
		require.NotNil(t, line.ID)
		answers[*line.ID] = line
	}
	require.Len(t, answers, 4)
	alone := func(q billing.QueryMetricsParams) *billing.MetricsResult {
		q.Filters = map[string][]string{"currency": {"USD"}}
		res, err := invoke[*billing.MetricsResult](t.Context(), a.alpha, "QueryMetrics", q)
		require.NoError(t, err)
		return res
	}
	for id, q := range map[string]billing.QueryMetricsParams{"tile": mrr, "chart": byTime, "again": mrr} {
		answer := answers[id]
		require.Nil(t, answer.Error, id)
		require.NotNil(t, answer.Currency, id)
		require.Equal(t, catalog.Currency("USD"), *answer.Currency, id)
		want := alone(q)
		same(t, want.Columns, answer.Result.Columns, id)
		require.Equal(t, fmt.Sprint(want.Rows), fmt.Sprint(answer.Result.Rows), id)
	}
	bad := answers["bad"]
	require.Nil(t, bad.Result)
	require.NotNil(t, bad.Error)
	require.Equal(t, billing.CodeMetricsQueryInvalid, bad.Error.Code)
}

// A metrics read compiles nothing: on connections where PostgreSQL JIT-
// compiles every plan, the cohort read (whose estimate is the board's
// costliest) runs without it as Execute runs it, while the same statement
// on its own is compiled.
func metricsWithoutJIT(t *testing.T) {
	a, _, _ := purchasedMembership(t)
	cfg := a.pool.Config().Copy()
	for name, value := range map[string]string{"jit": "on", "jit_above_cost": "0", "jit_inline_above_cost": "0", "jit_optimize_above_cost": "0"} {
		cfg.ConnConfig.RuntimeParams[name] = value
	}
	cfg.MaxConns = 2
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	database, err := db.NewWithPGXPool(slog.Default(), pool, a.schema)
	require.NoError(t, err)
	q := billing.QueryMetricsParams{Measures: []string{"cohort_retention"}, By: []string{"cohort", "months_since_start", "basis"},
		Range: &billing.MetricsRange{Last: "12m"}}
	plan, refused := metrics.ValidateIn(&q, a.clock.Now(), time.UTC)
	require.Nil(t, refused)
	jitted := func(explained string) bool {
		var plans []map[string]json.RawMessage
		require.NoError(t, json.Unmarshal([]byte(explained), &plans))
		_, ok := plans[0]["JIT"]
		return ok
	}
	statements, err := metrics.Statements(plan, a.alpha.MerchantID().UUID())
	require.NoError(t, err)
	require.Len(t, statements, 1)
	sql, err := sqlschema.Rewrite(statements[0].SQL, a.schema)
	require.NoError(t, err)
	var alone string
	require.NoError(t, pool.QueryRow(t.Context(), "EXPLAIN (ANALYZE, FORMAT JSON) "+sql, statements[0].Args...).Scan(&alone))
	require.True(t, jitted(alone), "these connections JIT-compile every plan: %s", alone)
	explained, err := metrics.NewService(database).Explain(merchant.WithID(t.Context(), a.alpha.MerchantID()), plan)
	require.NoError(t, err)
	require.Len(t, explained, 1)
	require.False(t, jitted(explained[0]), "a metrics read compiled its plan: %s", explained[0])
}

// distinctCustomers is the merchant's customers with MRR now, each once: the
// customer-level logo changes of the movements dated by now, never below
// none on the way.
func distinctCustomers(t *testing.T, w *world) int64 {
	t.Helper()
	var n, low int64
	rows := mrrDerived(t, w, w.alpha.MerchantID().UUID(), settledBy(t, w), `SELECT COALESCE(sum(d), 0)::bigint, COALESCE(min(running), 0)::bigint FROM (
		SELECT customer_logo_delta AS d, sum(customer_logo_delta) OVER (ORDER BY occurred_at, id) AS running
		FROM mrr_mv WHERE occurred_at <= $2) x`, w.clock.Now())
	defer rows.Close()
	require.True(t, rows.Next())
	require.NoError(t, rows.Scan(&n, &low))
	require.GreaterOrEqual(t, low, int64(0), "never fewer than no customers")
	return n
}

// A full refund that revokes access is not a churn: the membership keeps
// renewing and its MRR stays. The refund finalizes and its replay returns
// it; the cancel that follows takes the customer out once, as one churn.
func mrrRefunded(t *testing.T) {
	a, _, sub := purchasedMembershipWith(t, 7*24)
	armDestructive(t, a, true)
	require.EqualValues(t, 1, distinctCustomers(t, a.world))
	a.clock.Advance(time.Hour)
	paid, err := invoke[*billing.ListPage[billing.Payment]](t.Context(), a.alpha, "ListPayments", billing.PaymentListParams{SubscriptionID: sub.ID})
	require.NoError(t, err)
	require.Len(t, paid.Items, 1)
	params := billing.RefundPaymentParams{Full: true, Reason: "Refund, not a cancel"}
	refund, err := a.alpha.Payments().Refund(t.Context(), paid.Items[0].ID, params, openrails.WithIdempotencyKey("refund-and-stay"))
	require.NoError(t, err)
	require.Equal(t, billing.PaymentSucceeded, refund.Status, "the refund finalizes")
	subscriptionState(t, a, sub.ID, "active")
	replay, err := a.alpha.Payments().Refund(t.Context(), paid.Items[0].ID, params, openrails.WithIdempotencyKey("refund-and-stay"))
	require.NoError(t, err)
	require.Equal(t, refund.ID, replay.ID)
	require.Equal(t, billing.PaymentSucceeded, replay.Status)
	require.EqualValues(t, 1, distinctCustomers(t, a.world), "a refund is not a churn: the membership renews")
	require.Equal(t, []string{mrrKind("USD", "new", weeklyTenMRR)}, mrrKinds(mrrMoves(t, a.world, a.alpha, customerOf(a.alice))))

	// Cancelling is its own action, and its end churns the customer once.
	_, err = a.alpha.Subscriptions().Cancel(t.Context(), sub.ID, billing.CancelSubscriptionParams{Reason: "Merchant ends it", RevokeAccess: true})
	require.NoError(t, err)
	require.EqualValues(t, 0, distinctCustomers(t, a.world), "the customer left once")
	moves := mrrMoves(t, a.world, a.alpha, customerOf(a.alice))
	require.Equal(t, []string{mrrKind("USD", "new", weeklyTenMRR), mrrKind("USD", "churn", -weeklyTenMRR)}, mrrKinds(moves), "one churn")
	require.Equal(t, -1, moves[1].Logo)
	require.Equal(t, [3]int64{0, 0, 0}, mrrTotals(t, a.world, a.alpha, "USD", a.clock.Now()))
}

// MRR leaving a product, a currency and a customer settles, each fall moving
// the products' MRR and the distinct customers down: Alice's euro plan ends
// at once while her dollar day plan stays, so she stays a customer; Bob's
// only plan ends at once; then Alice cancels the day plan and its end churns
// her, with no job. None is left.
func mrrLeaves(t *testing.T) {
	a, p := newPaymentWorld(t)
	daily := mrrPlan(t, a.alpha, "s32-daily", billing.CreatePriceParams{Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(10_000_000), BillingIntervalHours: ptr(24), AccessDurationHours: ptr(24)}})
	yearly := func(key string, currency catalog.Currency) billing.PriceID {
		return mrrPlan(t, a.alpha, key, billing.CreatePriceParams{Currency: currency, Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decIn(120_000_000, currency), BillingIntervalHours: ptr(8760), AccessDurationHours: ptr(8760)}})
	}
	euro, year := yearly("s32-euro", "EUR"), yearly("s32-year", "USD")
	day := buyAs(t, a, p, a.aliceToken, daily, 10_000_000, "s32-day")
	eur := buyAs(t, a, p, a.aliceToken, euro, 120_000_000, "s32-eur")
	bob := buyAs(t, a, p, a.bobToken, year, 120_000_000, "s32-bob")
	mid := a.alpha.MerchantID().UUID()
	customers := func() int64 { return distinctCustomers(t, a.world) }
	products := func() map[string]int64 {
		t.Helper()
		listed, err := pgx.CollectRows(mrrDerived(t, a.world, mid, settledBy(t, a.world),
			"SELECT currency || ' ' || sum(delta)::text || ' ' || sum(subscriber_delta)::text FROM mrr_ln WHERE occurred_at <= $2 GROUP BY currency, product_id",
			a.clock.Now()), pgx.RowTo[string])
		require.NoError(t, err)
		out := map[string]int64{}
		for _, row := range listed {
			out[row]++
		}
		return out
	}
	require.EqualValues(t, 2, customers())
	require.Equal(t, map[string]int64{"USD " + strconv.Itoa(dailyTenMRR) + " 1": 1, "EUR 10000000 1": 1, "USD 10000000 1": 1}, products())

	a.clock.Advance(time.Hour)
	_, err := a.alpha.Subscriptions().Cancel(t.Context(), eur.ID, billing.CancelSubscriptionParams{Reason: "Merchant ends the euro plan", RevokeAccess: true})
	require.NoError(t, err, "a product's MRR falls")
	require.EqualValues(t, 2, customers(), "Alice keeps MRR in dollars")
	_, err = a.alpha.Subscriptions().Cancel(t.Context(), bob.ID, billing.CancelSubscriptionParams{Reason: "Merchant ends Bob's only plan", RevokeAccess: true})
	require.NoError(t, err, "a customer's last MRR leaves")
	require.EqualValues(t, 1, customers())

	customerCancel(t, a, day.ID)
	require.EqualValues(t, 1, customers(), "Alice adds her MRR until the end")
	a.clock.advanceTo(*day.CurrentPeriodEndsAt)
	require.EqualValues(t, 0, customers(), "the period's end churns Alice")
	require.Equal(t, map[string]int64{"USD 0 0": 2, "EUR 0 0": 1}, products())
	require.EqualValues(t, 0, whole(t, only(t, metricTable(t, a.alpha, billing.QueryMetricsParams{Measures: []string{"subscribers"},
		Range: &billing.MetricsRange{From: a.clock.Now().AddDate(0, 0, -1).Format(time.DateOnly), To: a.clock.Now().Format(time.DateOnly)}}))["subscribers"]))
}

// Alice and Bob over four calendar months, M0 to M3, from the next month:
//   - M0: Alice's yearly membership and Bob's yearly plan are new.
//   - M1: Alice adds a plan in EUR; Bob adds a larger plan and the merchant
//     ends his first (expansion, contraction).
//   - M2: Alice charges back her membership: churn by chargeback in USD, but
//     she keeps MRR in EUR.
//   - M3: the merchant ends Bob's plan (churn of the opening base); Bob comes
//     back, is ended again (churn outside the base) and comes back again,
//     cancels at period end and is resumed.
func recurringMeasures(t *testing.T) {
	var start time.Time
	month := func(n int) time.Time { return start.AddDate(0, n, 0) }
	on := func(n int) time.Time { return month(n).Add(4*24*time.Hour + 12*time.Hour) }
	days := func(n int) int { return month(n+1).AddDate(0, 0, -1).Day() }
	bucket := func(n int) string { return month(n).Format(time.RFC3339) }
	a, p, membership := purchasedMembershipWith(t, 8760, func(w *world) {
		start = w.clock.nextMonthStart(time.UTC)
		w.clock.advanceTo(on(0))
	})
	effects := p.effects(t)
	paid, err := invoke[*billing.ListPage[billing.Payment]](t.Context(), a.alpha, "ListPayments", billing.PaymentListParams{SubscriptionID: membership.ID})
	require.NoError(t, err)
	require.Len(t, paid.Items, 1)
	disputed := &disputedMembership{a: a, p: p, sub: membership, payment: paid.Items[0].ID, charge: effects[0].ID, intent: effects[0].Operation}
	alice := parseUSD(t, mrrOf(t, a.alpha, membership.ID).Amount)
	yearly := func(key string, amount int64, currency catalog.Currency) billing.PriceID {
		return mrrPlan(t, a.alpha, key, billing.CreatePriceParams{Currency: currency, Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decIn(amount, currency), BillingIntervalHours: ptr(8760), AccessDurationHours: ptr(8760)}})
	}
	year, large, euro := yearly("mrr-year", 120_000_000, "USD"), yearly("mrr-year-large", 240_000_000, "USD"), yearly("mrr-year-eur", 120_000_000, "EUR")
	merchantEnds := func(id billing.SubscriptionID) {
		t.Helper()
		_, err := a.alpha.Subscriptions().Cancel(t.Context(), id, billing.CancelSubscriptionParams{Reason: "Merchant ends the plan", RevokeAccess: true})
		require.NoError(t, err)
	}
	at := func(when time.Time) { a.clock.advanceTo(when) }

	first := buyAs(t, a, p, a.bobToken, year, 120_000_000, "bob-year")
	at(on(1))
	buyAs(t, a, p, a.aliceToken, euro, 120_000_000, "alice-year-eur")
	second := buyAs(t, a, p, a.bobToken, large, 240_000_000, "bob-year-large")
	a.clock.Advance(time.Hour)
	merchantEnds(first.ID)
	at(on(2))
	startFleet(t, a.world)
	disputed.notice(t, "evt_mrr_chargeback", "charge.dispute.created", disputed.dispute("dp_mrr", "needs_response", "chargeback", "fraudulent"))
	require.Equal(t, billing.EndReasonChargeback, *subscriptionState(t, a, membership.ID, "ended").EndReason)
	ended := month(3).Add(19*24*time.Hour + 12*time.Hour)
	at(ended)
	merchantEnds(second.ID)
	at(ended.Add(24 * time.Hour))
	again := buyAs(t, a, p, a.bobToken, year, 120_000_000, "bob-year-again")
	at(ended.Add(48 * time.Hour))
	merchantEnds(again.ID)
	at(ended.Add(72 * time.Hour))
	back := buyAs(t, a, p, a.bobToken, year, 120_000_000, "bob-year-back")

	require.Equal(t, []string{mrrKind("USD", "new", alice), mrrKind("EUR", "new", 10_000_000), mrrKind("USD", "churn", -alice)},
		mrrKinds(mrrMoves(t, a.world, a.alpha, customerOf(a.alice))))
	require.Equal(t, []string{mrrKind("USD", "new", 10_000_000), mrrKind("USD", "expansion", 20_000_000), mrrKind("USD", "contraction", -10_000_000),
		mrrKind("USD", "churn", -20_000_000), mrrKind("USD", "reactivation", 10_000_000), mrrKind("USD", "churn", -10_000_000),
		mrrKind("USD", "reactivation", 10_000_000)}, mrrKinds(mrrMoves(t, a.world, a.alpha, customerOf(a.bob))))

	usd := map[string][]string{"currency": {"USD"}}
	months := &billing.MetricsRange{From: month(0).Format(time.DateOnly), To: month(4).AddDate(0, 0, -1).Format(time.DateOnly)}

	// Adding EUR in M1 and losing USD in M2 leave Alice in the subscriber
	// population. The daily report and the selected currency union agree.
	for _, filters := range []map[string][]string{
		nil,
		{"currency": {"USD", "EUR"}},
		{"currency": {"USD", "EUR"}, "product_id": {membership.ProductID.String(), productOf(t, a, year), productOf(t, a, large), productOf(t, a, euro)}},
	} {
		query := billing.QueryMetricsParams{
			Measures: []string{"entries", "subscribers", "subscribers_gained", "subscribers_lost", "subscriber_net_change"},
			By:       []string{"time"}, Grain: "month", Range: months, Filters: filters,
		}
		rows := metricTable(t, a.alpha, query)
		require.Len(t, rows, 4)
		for i, row := range rows[:3] {
			assert.EqualValues(t, 2, whole(t, row["subscribers"]), "M%d level, filters %v", i, filters)
			gains := int64(0)
			if i == 0 {
				gains = 2
			}
			assert.EqualValues(t, gains, whole(t, row["subscribers_gained"]), "M%d gained, filters %v", i, filters)
			assert.EqualValues(t, gains, whole(t, row["entries"]), "M%d first-time subscribers, filters %v", i, filters)
			assert.EqualValues(t, 0, whole(t, row["subscribers_lost"]), "M%d lost, filters %v", i, filters)
			assert.EqualValues(t, gains, whole(t, row["subscriber_net_change"]), "M%d net, filters %v", i, filters)
		}
		churn := only(t, metricTable(t, a.alpha, billing.QueryMetricsParams{
			Measures: []string{"subscriber_churn_rate"}, Filters: filters,
			Range: &billing.MetricsRange{From: month(2).Format(time.DateOnly), To: month(3).AddDate(0, 0, -1).Format(time.DateOnly)},
		}))
		assert.Zero(t, fraction(t, churn["subscriber_churn_rate"]), "Alice still pays, filters %v", filters)
		want, err := invoke[*billing.MetricsResult](t.Context(), a.alpha, "QueryMetrics", query)
		require.NoError(t, err)
		var answers []billing.MetricsBatchAnswer
		require.NoError(t, queryMetricsBatch(t.Context(), a.alpha, billing.QueryMetricsBatchParams{
			Queries: []billing.MetricsBatchQuery{{ID: "subscribers", Query: query}},
		}, func(answer billing.MetricsBatchAnswer) error {
			if answer.ID != nil {
				answers = append(answers, answer)
			}
			return nil
		}))
		require.Len(t, answers, 1)
		require.Nil(t, answers[0].Error)
		same(t, want, answers[0].Result, "the batch and single queries agree")
	}

	// Movements by month are the movements recorded, from the flows.
	amounts, logos := map[string]int64{}, map[string]int64{}
	for _, row := range metricTable(t, a.alpha, billing.QueryMetricsParams{Measures: []string{"mrr_movements", "subscriber_movements"},
		By: []string{"time", "movement"}, Grain: "month", Range: months, Filters: usd}) {
		key := fmt.Sprint(row["time"], " ", row["movement"])
		if n := whole(t, row["mrr_movements"]); n != 0 {
			amounts[key] = n
		}
		if n := whole(t, row["subscriber_movements"]); n != 0 {
			logos[key] = n
		}
	}
	recorded := map[string]int64{}
	for _, m := range append(mrrMoves(t, a.world, a.alpha, customerOf(a.alice)), mrrMoves(t, a.world, a.alpha, customerOf(a.bob))...) {
		if m.Currency == "USD" {
			recorded[time.Date(m.OccurredAt.Year(), m.OccurredAt.Month(), 1, 0, 0, 0, 0, time.UTC).Format(time.RFC3339)+" "+m.Kind] += m.Delta
		}
	}
	require.Equal(t, recorded, amounts)
	require.Equal(t, map[string]int64{bucket(0) + " new": alice + 10_000_000, bucket(1) + " expansion": 20_000_000, bucket(1) + " contraction": -10_000_000,
		bucket(2) + " churn": -alice, bucket(3) + " churn": -30_000_000, bucket(3) + " reactivation": 20_000_000}, amounts)
	require.Equal(t, map[string]int64{bucket(0) + " new": 2, bucket(2) + " churn": -1, bucket(3) + " churn": -2, bucket(3) + " reactivation": 2}, logos)

	// The Reports page's daily query is one row a day, so a year fits the
	// 1,000-row limit (by time and movement it would not), and sums to the
	// movements above: gained new and reactivation, lost churn.
	lastDay := ended.Add(72 * time.Hour)
	daily := metricTable(t, a.alpha, billing.QueryMetricsParams{
		Measures: []string{"subscribers_gained", "subscribers_lost", "subscriber_net_change"},
		By:       []string{"time"},
		Grain:    "day",
		Range:    &billing.MetricsRange{From: lastDay.AddDate(0, 0, -364).Format(time.DateOnly), To: lastDay.Format(time.DateOnly)},
		Filters:  usd,
	})
	require.Len(t, daily, 365)
	last := daily[len(daily)-1]
	require.Equal(t, lastDay.Truncate(24*time.Hour).Format(time.RFC3339), last["time"])
	require.EqualValues(t, 1, whole(t, last["subscribers_gained"]))
	require.EqualValues(t, 0, whole(t, last["subscribers_lost"]))
	require.EqualValues(t, 1, whole(t, last["subscriber_net_change"]))
	sums := map[string]int64{}
	for _, row := range daily {
		for _, m := range []string{"subscribers_gained", "subscribers_lost", "subscriber_net_change"} {
			sums[m] += whole(t, row[m])
		}
	}
	require.Equal(t, map[string]int64{"subscribers_gained": 4, "subscribers_lost": 3, "subscriber_net_change": 1}, sums)

	// Each month's MRR, customers, ARPA and LTV as it ended (M3, in
	// progress, as of the read), and its customer-centric churn and retention
	// of the base it began with. In M1 Bob expanded $10->$30 and contracted to
	// $20 (>= starting $10), so GRR retains 100% of his starting base. In M3
	// Bob churned and reactivated to $10, so he is retained at 50% NRR/GRR
	// with zero opening-base churn; LTV divides ARPA by the monthly churn of
	// the trailing three months (M1's base of Alice and Bob lost only Alice).
	type monthly struct {
		mrr, subscribers int64
		arpa, ltv        any
		churn, nrr, grr  any
	}
	half := func(n int64) int64 { return (n + 1) / 2 }
	ratio := func(n, d int64) float64 { return float64(n) / float64(d) }
	read := map[string]monthly{}
	for _, row := range metricTable(t, a.alpha, billing.QueryMetricsParams{Measures: []string{"mrr", "subscribers", "arpa", "ltv", "subscriber_churn_rate", "nrr", "grr"},
		By: []string{"time"}, Grain: "month", Range: months, Filters: usd}) {
		s := monthly{mrr: whole(t, row["mrr"]), subscribers: whole(t, row["subscribers"])}
		if row["arpa"] != nil {
			s.arpa = whole(t, row["arpa"])
		}
		if row["ltv"] != nil {
			s.ltv = whole(t, row["ltv"])
		}
		for _, r := range []struct {
			to   *any
			name string
		}{{&s.churn, "subscriber_churn_rate"}, {&s.nrr, "nrr"}, {&s.grr, "grr"}} {
			if row[r.name] != nil {
				*r.to = fraction(t, row[r.name])
			}
		}
		read[fmt.Sprint(row["time"])] = s
	}
	require.Equal(t, map[string]monthly{
		bucket(0): {mrr: alice + 10_000_000, subscribers: 2, arpa: half(alice + 10_000_000)},
		bucket(1): {mrr: alice + 20_000_000, subscribers: 2, arpa: half(alice + 20_000_000), churn: 0.0,
			nrr: ratio(alice+20_000_000, alice+10_000_000), grr: 1.0},
		bucket(2): {mrr: 20_000_000, subscribers: 1, arpa: int64(20_000_000), churn: 0.5,
			nrr: ratio(20_000_000, alice+20_000_000), grr: ratio(20_000_000, alice+20_000_000)},
		bucket(3): {mrr: 10_000_000, subscribers: 1, arpa: int64(10_000_000),
			ltv: int64(math.Round(10_000_000 / (1 - math.Pow(0.5, 1.0/3.0)))), churn: 0.0, nrr: 0.5, grr: 0.5},
	}, read, "M0 begins with no MRR: no rate")

	// Churn split by its cause: in M3 Bob reactivated within the month, so
	// zero opening-base customers ended M3 on voluntary churn.
	byType := map[string]float64{}
	for _, row := range metricTable(t, a.alpha, billing.QueryMetricsParams{Measures: []string{"subscriber_churn_rate"}, By: []string{"time", "churn_type"},
		Grain: "month", Range: months, Filters: usd}) {
		if when := fmt.Sprint(row["time"]); when == bucket(2) || when == bucket(3) {
			byType[when+" "+fmt.Sprint(row["churn_type"])] = fraction(t, row["subscriber_churn_rate"])
		}
	}
	require.Equal(t, map[string]float64{bucket(2) + " chargeback": 0.5, bucket(2) + " voluntary": 0, bucket(2) + " involuntary": 0, bucket(2) + " unknown": 0,
		bucket(3) + " chargeback": 0, bucket(3) + " voluntary": 0, bucket(3) + " involuntary": 0, bucket(3) + " unknown": 0}, byType)

	// Churn is the period's own, read monthly at any grain: the day Alice
	// charged back lost half its base, a monthly rate of 1 - 0.5^(days in
	// M2); 90 days from M0's 6th lost half of theirs over their calendar
	// months.
	for _, row := range metricTable(t, a.alpha, billing.QueryMetricsParams{Measures: []string{"subscriber_churn_rate"}, By: []string{"time"}, Grain: "day",
		Range: &billing.MetricsRange{From: month(2).Format(time.DateOnly), To: month(3).AddDate(0, 0, -1).Format(time.DateOnly)}, Filters: usd}) {
		if fmt.Sprint(row["time"]) == on(2).Truncate(24*time.Hour).Format(time.RFC3339) {
			require.InDelta(t, 1-math.Pow(0.5, float64(days(2))), fraction(t, row["subscriber_churn_rate"]), 1e-12)
		}
	}
	from := month(0).AddDate(0, 0, 5)
	quarter := only(t, metricTable(t, a.alpha, billing.QueryMetricsParams{Measures: []string{"subscriber_churn_rate"},
		Range: &billing.MetricsRange{From: from.Format(time.DateOnly), To: from.AddDate(0, 0, 89).Format(time.DateOnly)}, Filters: usd}))
	spanned := float64(days(0)-5)/float64(days(0)) + 2 + float64(90-(days(0)-5)-days(1)-days(2))/float64(days(3))
	require.InDelta(t, 1-math.Pow(0.5, 1/spanned), fraction(t, quarter["subscriber_churn_rate"]), 1e-12)

	// LTV over a range is ARPA at its end over the monthly churn of the
	// three months ending there, whatever the range: ending M3's 10th, the
	// window from M0's 10th lost Alice of its two.
	tenth := month(3).AddDate(0, 0, 9)
	for _, from := range []time.Time{month(3), tenth.AddDate(0, 0, -1)} {
		lifetime := only(t, metricTable(t, a.alpha, billing.QueryMetricsParams{Measures: []string{"arpa", "ltv", "subscriber_churn_rate"},
			Range: &billing.MetricsRange{From: from.Format(time.DateOnly), To: tenth.AddDate(0, 0, -1).Format(time.DateOnly)}, Filters: usd}))
		window := float64(days(0)-9)/float64(days(0)) + 2 + 9/float64(days(3))
		require.EqualValues(t, 20_000_000, whole(t, lifetime["arpa"]))
		// Money: whole micros, the exact quotient rounded half away from zero.
		require.Equal(t, int64(math.Round(20_000_000/(1-math.Pow(0.5, 1/window)))), whole(t, lifetime["ltv"]), "from %s", from)
		require.Zero(t, fraction(t, lifetime["subscriber_churn_rate"]), "no churn in the range itself")
	}

	// One USD cohort, M0, of the two customers it acquired, at the end of
	// each month since: Bob's return counts in it again.
	cohort := map[string]float64{}
	for _, row := range metricTable(t, a.alpha, billing.QueryMetricsParams{Measures: []string{"cohort_retention"}, By: []string{"cohort", "months_since_start", "basis"},
		Range: months, Filters: usd}) {
		cohort[fmt.Sprint(row["basis"], " ", row["cohort"], " +", row["months_since_start"])] = fraction(t, row["cohort_retention"])
	}
	label := month(0).Format("2006-01")
	require.Equal(t, map[string]float64{
		"subscribers " + label + " +0": 1, "subscribers " + label + " +1": 1, "subscribers " + label + " +2": 0.5, "subscribers " + label + " +3": 0.5,
		"mrr " + label + " +0": 1, "mrr " + label + " +1": ratio(alice+20_000_000, alice+10_000_000), "mrr " + label + " +2": ratio(20_000_000, alice+10_000_000),
		"mrr " + label + " +3": ratio(10_000_000, alice+10_000_000),
	}, cohort)

	// MRR by product: as M2 began, Alice's membership and Bob's larger plan;
	// at the range's end, Bob's plan alone.
	byProduct := func(to time.Time) map[string]int64 {
		return split(t, metricTable(t, a.alpha, billing.QueryMetricsParams{Measures: []string{"mrr"}, By: []string{"product_id"},
			Range: &billing.MetricsRange{From: month(0).Format(time.DateOnly), To: to.AddDate(0, 0, -1).Format(time.DateOnly)}, Filters: usd}), "product_id", "mrr")
	}
	require.Equal(t, map[string]int64{membership.ProductID.String(): alice, productOf(t, a, large): 20_000_000}, byProduct(month(2)))
	require.Equal(t, map[string]int64{productOf(t, a, year): 10_000_000}, byProduct(month(4)))

	// Without a currency each customer counts once: as M2 began Alice had
	// MRR in USD and EUR.
	for _, c := range []struct {
		to       time.Time
		distinct int64
		split    map[string]int64
	}{
		{month(2), 2, map[string]int64{"USD": 2, "EUR": 1}},
		{month(3), 2, map[string]int64{"USD": 1, "EUR": 1}},
	} {
		window := &billing.MetricsRange{From: month(0).Format(time.DateOnly), To: c.to.AddDate(0, 0, -1).Format(time.DateOnly)}
		require.EqualValues(t, c.distinct, whole(t, only(t, metricTable(t, a.alpha, billing.QueryMetricsParams{Measures: []string{"subscribers"}, Range: window}))["subscribers"]))
		require.Equal(t, c.split, split(t, metricTable(t, a.alpha, billing.QueryMetricsParams{Measures: []string{"subscribers"}, By: []string{"currency"}, Range: window}), "currency", "subscribers"))
	}

	// Bob's cancel at period end schedules its churn; the resume takes it back.
	status, raw := a.request(t, http.MethodPost, "/v1/me/subscriptions/"+back.ID.String()+"/cancel", a.bobToken, map[string]any{})
	require.Equal(t, http.StatusOK, status, string(raw))
	ahead := &billing.MetricsRange{From: a.clock.Now().Format(time.RFC3339), To: back.CurrentPeriodEndsAt.Add(time.Second).Format(time.RFC3339)}
	scheduled := func() map[string]int64 {
		return split(t, metricTable(t, a.alpha, billing.QueryMetricsParams{Measures: []string{"scheduled_mrr"}, By: []string{"movement"}, Range: ahead, Filters: usd}),
			"movement", "scheduled_mrr")
	}
	require.Equal(t, map[string]int64{"churn": -10_000_000}, scheduled())
	_, err = invoke[*billing.Subscription](t.Context(), a.alpha, "ResumeSubscription", back.ID)
	require.NoError(t, err)
	require.Equal(t, map[string]int64{"churn": -10_000_000}, scheduled(), "the same read is served from the cache until it expires")
	a.clock.Advance(metrics.CacheTTL)
	require.Empty(t, scheduled(), "a resume takes the scheduled churn back")

	// Each cancel decision counts in the month it was made, by its type and
	// whether a resume took it back.
	cancels := map[string]int64{}
	for _, row := range metricTable(t, a.alpha, billing.QueryMetricsParams{Measures: []string{"cancellations"}, By: []string{"time", "end_reason", "reversed"},
		Grain: "month", Range: months}) {
		if n := whole(t, row["cancellations"]); n != 0 {
			cancels[fmt.Sprint(row["time"], " ", row["end_reason"], " ", row["reversed"])] = n
		}
	}
	require.Equal(t, map[string]int64{bucket(1) + " merchant false": 1, bucket(2) + " chargeback false": 1, bucket(3) + " merchant false": 2,
		bucket(3) + " user true": 1}, cancels)

	// The overview reads the same: MRR now, and every widget answers;
	// subscribers stays a measure, the overview's Members tile replacing it.
	board, err := invoke[*ops.Dashboard](t.Context(), a.alpha, "GetDashboard")
	require.NoError(t, err)
	answers := overviewAnswers(t, a.alpha, board.Widgets, "USD")
	require.NotEmpty(t, answers["kpi-expected-renewals"])
	require.EqualValues(t, 10_000_000, whole(t, only(t, answers["kpi-mrr"])["mrr"]))
	committed := only(t, metricTable(t, a.alpha, billing.QueryMetricsParams{Measures: []string{"cmrr"}, Range: &billing.MetricsRange{Last: "1d"},
		Filters: map[string][]string{"currency": {"USD"}}}))
	require.EqualValues(t, 10_000_000, whole(t, committed["cmrr"]), "Bob's resume took back his cancel")
	require.EqualValues(t, 1, whole(t, only(t, metricTable(t, a.alpha, billing.QueryMetricsParams{Measures: []string{"subscribers"}, Range: &billing.MetricsRange{Last: "30d"},
		Filters: map[string][]string{"currency": {"USD"}}}))["subscribers"]))
	require.NotContains(t, answers, "kpi-subscribers")
	require.NotContains(t, answers, "kpi-members")
	for _, prodID := range []string{membership.ProductID.String(), productOf(t, a, year), productOf(t, a, large), productOf(t, a, euro)} {
		require.NotEmpty(t, answers["kpi-members:"+prodID], prodID)
	}
	require.EqualValues(t, 1, whole(t, only(t, answers["kpi-members:"+productOf(t, a, year)])["members"]), "Bob on mrr-year")
	require.EqualValues(t, 1, whole(t, only(t, answers["kpi-members:"+productOf(t, a, euro)])["members"]), "Alice on mrr-year-eur")
	require.NotEmpty(t, answers["cohort-retention"])
}

// A card merchant's overview reads the dispute programs' levels where the
// monitor keeps them: its chargeback ratio tile is Visa's VAMP ratio, which
// names its program, and Payment health draws each program's ratio against
// the levels in force each month: VAMP's excessive level fell from 2.2% to
// 1.5% on 1 April 2026. One chargeback of one Visa sale is a ratio past every
// level, yet under VAMP's minimum count no level is reached: the tile reads
// the monitor's level, not the ratio's.
func programLevels(t *testing.T) {
	m := newDisputedMembership(t)
	a := m.a
	startFleet(t, a.world)
	m.notice(t, "evt_levels_chargeback", "charge.dispute.created", m.dispute("dp_levels", "needs_response", "chargeback", "fraudulent"))
	waitDisputeJobs(t, a)

	board, err := invoke[*ops.Dashboard](t.Context(), a.alpha, "GetDashboard")
	require.NoError(t, err)
	shown := map[string]ops.DashboardWidget{}
	for _, w := range board.Widgets {
		shown[w.ID] = w
	}
	require.Equal(t, []string{"vamp_ratio"}, shown["kpi-chargeback-ratio"].Query.Measures, "kpi-chargeback-ratio")
	require.Equal(t, "kpi", shown["kpi-chargeback-ratio"].Viz)
	require.NotContains(t, shown, "dispute-programs", "dispute programs table lives on /payments/health, not default overview")
	require.Nil(t, dashboard.ValidateWidgets([]dashboard.Widget{{ID: "dispute-programs", Title: "Dispute programs", Viz: dashboard.Programs, Grid: dashboard.Grid{W: 12, H: 6}}}, time.UTC))
	for _, measure := range []string{"vamp_ratio", "ecm_ratio"} {
		rows := metricTable(t, a.alpha, billing.QueryMetricsParams{
			Measures: []string{measure}, By: []string{"time"}, Grain: "month", Range: &billing.MetricsRange{Last: "30d"},
		})
		require.NotEmpty(t, rows, measure)
	}

	schema, err := invoke[*billing.MetricsSchema](t.Context(), a.alpha, "GetMetricsSchema")
	require.NoError(t, err)
	measures := map[string]billing.MetricsMeasure{}
	for _, measure := range schema.Measures {
		measures[measure.Name] = measure
	}
	require.Equal(t, billing.ProgramVisaVAMP, measures["vamp_ratio"].Program)
	require.Equal(t, billing.ProgramMastercardECP, measures["ecm_ratio"].Program)
	same(t, disputerules.ProgramLines(billing.ProgramMastercardECP), measures["ecm_ratio"].Thresholds)
	inForce := func(month time.Time) map[float64]string {
		out := map[float64]string{}
		for _, l := range measures["vamp_ratio"].Thresholds {
			if (l.From == nil || !month.Before(*l.From)) && (l.Until == nil || month.Before(*l.Until)) {
				out[l.Value] = l.Label
			}
		}
		return out
	}
	require.Equal(t, map[float64]string{0.005: "warning", 0.022: "excessive"}, inForce(time.Date(2026, time.March, 1, 0, 0, 0, 0, time.UTC)))
	require.Equal(t, map[float64]string{0.005: "warning", 0.015: "excessive"}, inForce(time.Date(2026, time.April, 1, 0, 0, 0, 0, time.UTC)))

	day := a.clock.Now()
	window := &billing.MetricsRange{From: day.AddDate(0, 0, -1).Format(time.DateOnly), To: day.Format(time.DateOnly)}
	ratio := fraction(t, only(t, metricTable(t, a.alpha, billing.QueryMetricsParams{Measures: []string{"vamp_ratio"}, Range: window}))["vamp_ratio"])
	require.InDelta(t, 1, ratio, 1e-12, "one chargeback of one Visa sale")
	vamp := standing(t, a, billing.ProgramVisaVAMP, day)
	require.Equal(t, catalog.Decimal("1"), vamp.Count)
	require.Equal(t, billing.DisputeLevelNone, vamp.Level, "under VAMP's minimum count no level is reached")
	overviewAnswers(t, a.alpha, board.Widgets, "")
}

// Every MRR measure, by itself, by each dimension it declares, by two, and
// filtered by currency and by product, over time and not, in UTC and in New
// York, reads as the indexes allow: with sequential scans off no relation is
// scanned whole and every scan's index condition names the merchant; each
// statement reading the MRR log reads it once, by an index-only scan of the
// merchant's facts run once: no read repeats per edge.
func mrrOnFacts(t *testing.T) {
	a, _, sub := purchasedMembership(t)
	york, err := time.LoadLocation("America/New_York")
	require.NoError(t, err)
	// The projection tables' visibility is known, as on any table vacuumed once.
	_, err = a.pool.Exec(t.Context(), "VACUUM (ANALYZE) "+booksTable(a.world, "mrr_movements")+", "+booksTable(a.world, "mrr_movement_lines")+", "+booksTable(a.world, "subscription_changes"))
	require.NoError(t, err)
	byTime := map[string]string{"payment_attempts": "attempted_at"}
	// What MRR is read from: the 2 projection tables (mrr_movements and
	// mrr_movement_lines), subscription_changes (cancel episodes & risk), and
	// the state at-risk MRR, scheduled changes and price migrations' moves are
	// read from now; checkouts and card testing read the attempts in their
	// window, each with the first line of the invoice or checkout session it
	// tried to pay.
	// psps: a test PSP's subscription is no MRR once its merchant has a live one.
	// psp_reads: open 'unverified' reads drive unconfirmed/at-risk MRR via PK index lookup.
	// provider_schedules, payments: an expired card that still bills is no risk (mrr_at_risk).
	readable := []string{"mrr_movements", "mrr_movement_lines", "psps", "psp_reads", "subscriptions", "subscription_items", "customers", "receivables", "payment_methods", "subscription_changes", "price_migrations",
		"prices", "products", "actions", "payment_attempts", "invoice_lines", "checkout_session_lines", "provider_schedules", "payments"}
	names := []string{"mrr", "cmrr", "subscribers", "arpa", "ltv", "mrr_movements", "subscriber_movements", "scheduled_mrr", "cancellations",
		"subscriber_churn_rate", "expected_cancel_rate", "nrr", "grr", "cohort_retention", "mrr_at_risk",
		"net_new_mrr", "net_new_mrr_at_risk",
		"subscribers_lost", "net_expansion_mrr",
		"plan_moves", "plan_move_rate", "entries", "entry_arpa",
		"failed_first_payments", "buyers", "checkout_loss_rate", "card_testers"}
	window := &billing.MetricsRange{From: a.clock.Now().AddDate(0, -3, 0).Format(time.DateOnly), To: a.clock.Now().Format(time.DateOnly)}
	past := &billing.MetricsRange{From: a.clock.Now().AddDate(0, -3, 0).Format(time.DateOnly), To: a.clock.Now().AddDate(0, 0, -1).Format(time.DateOnly)}
	planned := 0
	for _, zone := range []*time.Location{time.UTC, york} {
		for _, name := range names {
			i := slices.IndexFunc(metrics.Measures, func(m metrics.Measure) bool { return m.Name == name && !m.Internal })
			require.GreaterOrEqual(t, i, 0, name)
			measure := metrics.Measures[i]
			type variant struct {
				by      []string
				filters map[string][]string
			}
			variants := []variant{{}}
			for _, d := range measure.Dims {
				variants = append(variants, variant{by: []string{d}})
			}
			if slices.Contains(measure.Dims, "currency") {
				variants = append(variants, variant{filters: map[string][]string{"currency": {"USD"}}})
			}
			if slices.Contains(measure.Dims, "product_id") {
				variants = append(variants, variant{filters: map[string][]string{"product_id": {sub.ProductID.String()}}})
			}
			if len(measure.Dims) > 1 {
				variants = append(variants, variant{by: measure.Dims[:2]})
			}
			// A measure read per a dimension is grouped by it too.
			for i, v := range variants {
				if measure.Per != "" && !slices.Contains(v.by, measure.Per) {
					variants[i].by = append([]string{measure.Per}, v.by...)
				}
			}
			for _, v := range variants {
				for _, timed := range []bool{false, true} {
					for _, rng := range []*billing.MetricsRange{window, past} {
						q := billing.QueryMetricsParams{Measures: []string{name}, By: v.by, Filters: v.filters, Range: rng}
						if name == "cohort_retention" {
							if timed {
								continue
							}
							q.By = []string{"cohort", "months_since_start"}
							for _, d := range v.by {
								if !slices.Contains(q.By, d) {
									q.By = append(q.By, d)
								}
							}
						}
						if name == "scheduled_mrr" {
							q.Range = &billing.MetricsRange{Next: "12w"}
						}
						if timed {
							q.By, q.Grain = append([]string{"time"}, q.By...), "week"
						}
						plan, refused := metrics.ValidateIn(&q, a.clock.Now(), zone)
						require.Nil(t, refused, "%+v", q)
						statements, err := metrics.Statements(plan, a.alpha.MerchantID().UUID())
						require.NoError(t, err)
						require.NotEmpty(t, statements)
						for _, st := range statements {
							sql, err := sqlschema.Rewrite(st.SQL, a.schema)
							require.NoError(t, err)
							explained := explainWithoutSeqScan(t, a.pool, sql, st.Args, "%s: %s", st.Family, sql)
							var plans []struct {
								Plan planNode `json:"Plan"`
							}
							require.NoError(t, json.Unmarshal([]byte(explained), &plans))
							nodes := plans[0].Plan.all()
							logReads := 0
							for k, node := range nodes {
								if node.Relation == "" {
									continue
								}
								where := fmt.Sprintf("%s by %v in %s, %s", name, q.By, zone, node.Relation)
								require.NotEqual(t, "Seq Scan", node.Type, "%s is scanned whole: %s", where, explained)
								require.Contains(t, readable, node.Relation, "%s is no fact of MRR: %s", where, explained)
								cond := node.IndexCond + node.RecheckCond
								if node.Type == "Bitmap Heap Scan" && k+1 < len(nodes) {
									cond += nodes[k+1].IndexCond
								}
								require.Contains(t, cond, "merchant_id", "%s: %s", where, explained)
								if column, ok := byTime[node.Relation]; ok {
									require.Contains(t, cond, column, "%s: %s", where, explained)
								}
								if node.Relation == "mrr_movements" || node.Relation == "mrr_movement_lines" {
									logReads++
									require.Equal(t, "Index Only Scan", node.Type, "%s reads the heap: %s", where, explained)
								}
							}
							if strings.Contains(st.SQL, "billing.mrr_movements") || strings.Contains(st.SQL, "billing.mrr_movement_lines") {
								require.GreaterOrEqual(t, logReads, 1, "%s by %v in %s reads MRR projection via Index Only Scan: %s", name, q.By, zone, explained)
							}
							planned++
						}
					}
				}
			}
		}
	}
	require.Greater(t, planned, 300)
}

// explainWithoutSeqScan is the JSON plan of sql, run, with sequential and
// bitmap scans off. Its transaction always ends, so a failed plan leaves no
// connection held for the world's teardown to wait on.
func explainWithoutSeqScan(t *testing.T, pool *pgxpool.Pool, sql string, args []any, msg ...any) string {
	t.Helper()
	tx, err := pool.Begin(t.Context())
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(context.Background()) }()
	for _, set := range []string{"SET LOCAL enable_seqscan = off", "SET LOCAL enable_bitmapscan = off", "SET LOCAL statement_timeout = '30s'", "SET LOCAL lock_timeout = '10s'"} {
		_, err = tx.Exec(t.Context(), set)
		require.NoError(t, err)
	}
	var explained string
	require.NoError(t, tx.QueryRow(t.Context(), "EXPLAIN (ANALYZE, FORMAT JSON) "+sql, args...).Scan(&explained), msg...)
	return explained
}

// planNode is a node of an EXPLAIN (FORMAT JSON) plan.
type planNode struct {
	Type        string     `json:"Node Type"`
	Relation    string     `json:"Relation Name"`
	IndexCond   string     `json:"Index Cond"`
	RecheckCond string     `json:"Recheck Cond"`
	Filter      string     `json:"Filter"`
	Loops       float64    `json:"Actual Loops"`
	Plans       []planNode `json:"Plans"`
}

// all is the node and every node under it, subplans included.
func (n planNode) all() []planNode {
	out := []planNode{n}
	for _, c := range n.Plans {
		out = append(out, c.all()...)
	}
	return out
}

// buyAs is the customer signed in with token buying price with a new card;
// it answers the subscription.
func buyAs(t *testing.T, a *authorityWorld, provider *providerLedger, token string, price billing.PriceID, total int64, key string) *billing.Subscription {
	t.Helper()
	card := provider.core.NewPaymentMethod(stripemock.Card{Brand: "visa", Last4: "4242"})
	input := billing.CreateMyCheckoutSessionParams{Lines: []billing.LineParams{{PriceID: price}}, ExpectedTotal: ptr(decUSD(total)), Reusable: ptr(true), Payment: &billing.PaymentParams{Token: card}}
	status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", token, input, map[string]string{"Idempotency-Key": key})
	require.Equal(t, http.StatusCreated, status, string(raw))
	invoice := paidCheckoutInvoice(t, a, raw)
	require.Equal(t, billing.InvoicePaid, invoice.Status, string(raw))
	require.NotNil(t, invoice.Lines[0].SubscriptionID)
	sub, err := a.alpha.Subscriptions().Get(t.Context(), *invoice.Lines[0].SubscriptionID)
	require.NoError(t, err)
	return sub
}

// productOf is the prefixed id of price's product.
func productOf(t *testing.T, a *authorityWorld, price billing.PriceID) string {
	t.Helper()
	read, err := invoke[*billing.Price](t.Context(), a.alpha, "GetPrice", price)
	require.NoError(t, err)
	return read.ProductID.String()
}
