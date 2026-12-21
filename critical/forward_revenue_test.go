//go:build integration

package critical_test

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/open-rails/authkit/authtest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/billing/ops"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/stripemock"
)

// Forward revenue: committed MRR as known at each instant, and the renewals
// expected in the next 30 days with the rates they assume.
func TestForwardRevenue(t *testing.T) {
	t.Run("OR-J53-S13/committed-mrr-is-mrr-less-the-cancels-and-downgrades-scheduled-as-known-at-each-instant", committedMRR)
	t.Run("OR-J53-S14/expected-renewal-revenue-is-the-renewals-due-less-scheduled-cancels-at-the-cancel-and-rebill-rates-of-the-three-months-before", expectedRenewals)
	t.Run("OR-J53-S47/the-cleanup-keeps-a-pending-change-past-the-change-logs-25-months-and-committed-mrr-still-counts-it", pendingChangeKept)
}

// Alice holds High at $10 a month. Its downgrade to Low at $4 was scheduled
// 800 days ago and is still pending, beside a routine change as old (both
// written raw, the change with the subscription's pending columns, as the
// retention scenarios do): the cleanup deletes the routine change and keeps
// the pending one, so committed MRR still takes the $6 the downgrade loses
// off.
func pendingChangeKept(t *testing.T) {
	a, p := newPaymentWorld(t)
	monthly := func(key string, amount int64) billing.PriceID {
		return mrrPlan(t, a.alpha, key, billing.CreatePriceParams{Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(amount), BillingIntervalHours: ptr(720), AccessDurationHours: ptr(720)}})
	}
	high, low := monthly("kept-high", 10_000_000), monthly("kept-low", 4_000_000)
	h := buyMRRPlan(t, a, p, high, 10_000_000, "kept-alice-high")
	mid, id, changes := a.alpha.MerchantID().UUID(), h.ID.UUID(), booksTable(a.world, "subscription_changes")
	_, err := a.pool.Exec(t.Context(), "WITH s AS (UPDATE "+booksTable(a.world, "subscriptions")+" s SET pending_from_price_id = s.price_id, pending_price_id = p.id,"+
		" pending_effective_at = s.current_period_ends_at, pending_at = now() - interval '800 days' FROM "+booksTable(a.world, "prices")+" p"+
		" WHERE p.merchant_id = s.merchant_id AND p.public_id = $3 AND s.merchant_id = $1 AND s.id = $2 RETURNING s.*)"+
		" INSERT INTO "+changes+" (merchant_id, subscription_id, kind, occurred_at, decision, from_price_id, to_price_id, to_due_at)"+
		" SELECT merchant_id, id, 'pending_change', pending_at, 'scheduled', pending_from_price_id, pending_price_id, pending_effective_at FROM s", mid, id, string(low))
	require.NoError(t, err)
	_, err = a.pool.Exec(t.Context(), "INSERT INTO "+changes+" (merchant_id, subscription_id, kind, occurred_at)"+
		" VALUES ($1, $2, 'card_selection', now() - interval '800 days')", mid, id)
	require.NoError(t, err)

	runRegistered(t, quietFleet(t, a.world), "openrails.cleanup_expired_data", 1)
	old := func(kind string) (n int) {
		require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+changes+" WHERE merchant_id = $1 AND subscription_id = $2 AND kind = $3"+
			" AND occurred_at < now() - interval '761 days'", mid, id, kind).Scan(&n))
		return n
	}
	require.Equal(t, 1, old("pending_change"), "a pending change is permanent")
	require.Equal(t, 1, old("card_selection"), "subscription_changes rows are permanent (never pruned)")

	// An hour on: the purchase's MRR lies before the range's end.
	a.clock.Advance(time.Hour)
	now := a.clock.Now()
	row := only(t, metricTable(t, a.alpha, billing.QueryMetricsParams{Measures: []string{"mrr", "cmrr"}, Filters: map[string][]string{"currency": {"USD"}},
		Range: &billing.MetricsRange{From: now.Add(-time.Hour).Format(time.RFC3339), To: now.Format(time.RFC3339)}}))
	require.EqualValues(t, 10_000_000, whole(t, row["mrr"]))
	require.EqualValues(t, 4_000_000, whole(t, row["cmrr"]), "the downgrade scheduled 800 days ago still takes $6 off")
}

// Alice holds plans A and High, Bob plan B, $10 a month each. An hour apart:
// Alice cancels A at its period's end, Bob cancels B, the merchant schedules
// High down to $4 at its renewal, Bob resumes B. MRR stays $30 throughout;
// committed MRR read at each instant is what was committed then: Bob's
// cancel counts while it stood, though he took it back later.
func committedMRR(t *testing.T) {
	a, p := newPaymentWorld(t)
	monthly := func(key string, amount int64) billing.PriceID {
		return mrrPlan(t, a.alpha, key, billing.CreatePriceParams{Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(amount), BillingIntervalHours: ptr(720), AccessDurationHours: ptr(720)}})
	}
	planA, planB, high := monthly("cmrr-a", 10_000_000), monthly("cmrr-b", 10_000_000), monthly("cmrr-high", 10_000_000)
	a1 := buyAs(t, a, p, a.aliceToken, planA, 10_000_000, "cmrr-alice-a")
	h := buyAs(t, a, p, a.aliceToken, high, 10_000_000, "cmrr-alice-high")
	b := buyAs(t, a, p, a.bobToken, planB, 10_000_000, "cmrr-bob-b")
	_, err := invoke[*billing.Product](t.Context(), a.alpha, "UpdateProduct", h.ProductID, billing.UpdateProductParams{TierGroup: catalog.Value("cmrr-level"), TierRank: catalog.Value(2)})
	require.NoError(t, err)
	lower, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: "cmrr-low", DisplayName: "Low", TierGroup: ptr("cmrr-level"), TierRank: 1, Entitlements: []string{"cmrr-low:paid"}})
	require.NoError(t, err)
	low, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: lower.ID, Key: "cmrr-low", Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(4_000_000), BillingIntervalHours: ptr(720), AccessDurationHours: ptr(720)}})
	require.NoError(t, err)

	var instants []time.Time
	mark := func() {
		a.clock.Advance(30 * time.Minute)
		instants = append(instants, a.clock.Now())
		a.clock.Advance(30 * time.Minute)
	}
	mark()
	customerCancel(t, a, a1.ID)
	mark()
	status, raw := a.request(t, http.MethodPost, "/v1/me/subscriptions/"+b.ID.String()+"/cancel", a.bobToken, map[string]any{})
	require.Equal(t, http.StatusOK, status, string(raw))
	mark()
	changed, err := invoke[*billing.SubscriptionChange](t.Context(), a.alpha, "ChangeSubscription", "cmrr-downgrade", h.ID, billing.ChangeSubscriptionParams{PriceID: &low.ID, Reason: "Customer asked for the smaller plan"})
	require.NoError(t, err)
	require.Equal(t, "period_end", changed.Effective)
	mark()
	_, err = invoke[*billing.Subscription](t.Context(), a.alpha, "ResumeSubscription", b.ID)
	require.NoError(t, err)
	mark()

	at := func(when time.Time) map[string]any {
		return only(t, metricTable(t, a.alpha, billing.QueryMetricsParams{Measures: []string{"mrr", "cmrr"}, Filters: map[string][]string{"currency": {"USD"}},
			Range: &billing.MetricsRange{From: when.Add(-time.Hour).Format(time.RFC3339), To: when.Format(time.RFC3339)}}))
	}
	var mrr, cmrr []int64
	for _, when := range instants {
		row := at(when)
		mrr, cmrr = append(mrr, whole(t, row["mrr"])), append(cmrr, whole(t, row["cmrr"]))
	}
	require.Equal(t, []int64{30_000_000, 30_000_000, 30_000_000, 30_000_000, 30_000_000}, mrr, "nothing has ended")
	require.Equal(t, []int64{30_000_000, 20_000_000, 10_000_000, 4_000_000, 14_000_000}, cmrr,
		"A's cancel, then B's, then High's $6 downgrade; B's resume takes its cancel back from then on only")

	// By currency, the committed MRR of each.
	byCurrency := split(t, metricTable(t, a.alpha, billing.QueryMetricsParams{Measures: []string{"cmrr"}, By: []string{"currency"},
		Range: &billing.MetricsRange{From: instants[3].Format(time.RFC3339), To: instants[4].Format(time.RFC3339)}}), "currency", "cmrr")
	require.Equal(t, map[string]int64{"USD": amount("14 USD")}, byCurrency)
}

// Alice, Bob, Carol and Erin subscribe at $10 every 30 days two days before
// the three calendar months that end at a month's first day, months ahead.
// Erin cancels at once, before those months: her renewal was taken off as
// scheduled as they began, so her churn counts in no rate. Alice cancels
// three days into them: the one voluntary churn of a base of three, a monthly
// rate of 1 - (2/3)^(1/3). Bob renews three times in those months; Carol's
// card declines at her first renewal and its dunning closes it lost: a
// rebill rate of 3/4; her subscription has not ended, so no churn.
// Dave subscribes five days before the range and cancels at his period's
// end, so his renewal is due but scheduled off. Bob's next renewal falls in
// the 30 days from the range's start.
func expectedRenewals(t *testing.T) {
	now := time.Now().UTC()
	start := time.Date(now.Year(), now.Month()+5, 1, 0, 0, 0, 0, time.UTC)
	window := start.AddDate(0, -3, 0)
	a, p := newPaymentWorld(t, func(w *world) { w.clock.advanceTo(window.Add(-36 * time.Hour)) })
	plan := mrrPlan(t, a.alpha, "forecast-monthly", billing.CreatePriceParams{Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(10_000_000), BillingIntervalHours: ptr(720), AccessDurationHours: ptr(720)}})
	carol, dave, erin := authtest.NewUser(t, a.auth), authtest.NewUser(t, a.auth), authtest.NewUser(t, a.auth)
	carolToken, daveToken, erinToken := signIn(t, a.auth, carol).AccessToken, signIn(t, a.auth, dave).AccessToken, signIn(t, a.auth, erin).AccessToken
	cancel := func(token string, sub *billing.Subscription) {
		t.Helper()
		status, raw := a.request(t, http.MethodPost, "/v1/me/subscriptions/"+sub.ID.String()+"/cancel", token, map[string]any{})
		require.Equal(t, http.StatusOK, status, string(raw))
	}
	alice := buyCard(t, a, p, a.aliceToken, plan, "forecast-alice", "1111")
	bob := buyCard(t, a, p, a.bobToken, plan, "forecast-bob", "2222")
	buyCard(t, a, p, carolToken, plan, "forecast-carol", "3333")
	erins := buyCard(t, a, p, erinToken, plan, "forecast-erin", "5555")
	a.clock.Advance(time.Hour)
	cancel(erinToken, erins)
	a.clock.advanceTo(window.Add(3 * 24 * time.Hour))
	customerCancel(t, a, alice.ID)

	p.core.SetDecline("3333", "insufficient_funds")
	fleet := quietFleet(t, a.world)
	renew := func() {
		t.Helper()
		current, err := a.alpha.Subscriptions().Get(t.Context(), bob.ID)
		require.NoError(t, err)
		due := *current.CurrentPeriodEndsAt
		a.clock.advanceTo(due)
		runRegistered(t, fleet, "openrails.billing_pass", 2)
		eventually(t, func() bool {
			renewed, err := a.alpha.Subscriptions().Get(t.Context(), bob.ID)
			return err == nil && renewed.CurrentPeriodStartsAt != nil && renewed.CurrentPeriodStartsAt.Equal(due)
		}, 20*time.Second, 20*time.Millisecond, "Bob's renewal settles")
	}
	renew()
	renew()
	a.clock.advanceTo(start.AddDate(0, 0, -5))
	daves := buyCard(t, a, p, daveToken, plan, "forecast-dave", "4444")
	cancel(daveToken, daves)
	renew()
	a.clock.advanceTo(start.Add(12 * time.Hour))
	next, err := a.alpha.Subscriptions().Get(t.Context(), bob.ID)
	require.NoError(t, err)
	require.True(t, next.CurrentPeriodEndsAt.After(a.clock.Now()) && next.CurrentPeriodEndsAt.Before(start.AddDate(0, 0, 30)), "Bob renews in the 30 days")

	usd := map[string][]string{"currency": {"USD"}}
	query := billing.QueryMetricsParams{Measures: append([]string{"mrr", "cmrr"}, forecastMeasures...), Range: &billing.MetricsRange{Next: "30d"}, Filters: usd}
	result, err := invoke[*billing.MetricsResult](t.Context(), a.alpha, "QueryMetrics", query)
	require.NoError(t, err)
	require.Len(t, result.Rows, 1)
	cells := only(t, metricTable(t, a.alpha, query))
	periods := map[string]string{}
	// The columns as the wire carries them.
	columnsJSON, err := json.Marshal(result.Columns)
	require.NoError(t, err)
	var columns []struct {
		Name   string `json:"name"`
		Period *struct {
			From time.Time `json:"from"`
			To   time.Time `json:"to"`
		} `json:"period"`
	}
	require.NoError(t, json.Unmarshal(columnsJSON, &columns))
	for _, c := range columns {
		if c.Period != nil {
			periods[c.Name] = c.Period.From.UTC().Format(time.RFC3339) + "/" + c.Period.To.UTC().Format(time.RFC3339)
		}
	}
	rates := window.Format(time.RFC3339) + "/" + start.Format(time.RFC3339)
	require.Equal(t, map[string]string{"expected_renewal_revenue": rates, "expected_renewal_loss": rates, "expected_cancel_rate": rates, "expected_rebill_rate": rates,
		"expected_involuntary_rate": rates}, periods, "the rates name the three months before the range")
	require.EqualValues(t, 20_000_000, whole(t, cells["renewals_due"]), "Bob's renewal and Dave's at their price")
	require.EqualValues(t, 10_000_000, whole(t, cells["scheduled_renewal_loss"]), "Dave's is canceled")
	require.InDelta(t, 0.75, fraction(t, cells["expected_rebill_rate"]), 1e-12)
	cancel1 := -math.Expm1(math.Log1p(-1.0/3) / 3)
	require.InDelta(t, cancel1, fraction(t, cells["expected_cancel_rate"]), 1e-12, "Alice of Alice, Bob and Carol: Erin's cancel was scheduled before")
	require.InDelta(t, 0, fraction(t, cells["expected_involuntary_rate"]), 1e-12, "Carol's renewal was lost, her subscription not yet ended: no churn")
	months := next.CurrentPeriodEndsAt.Sub(a.clock.Now()).Seconds() / 2629800
	expected := 10_000_000 * math.Pow(1-cancel1, months) * 0.75
	require.InDelta(t, expected, float64(whole(t, cells["expected_renewal_revenue"])), 2, "$10 × (2/3)^(months to Bob's renewal / 3) × 3/4: the rebill rate, known, is what fails")
	require.Equal(t, 10_000_000-whole(t, cells["expected_renewal_revenue"]), whole(t, cells["expected_renewal_loss"]))
	held := mrrTotals(t, a.world, a.alpha, "USD", a.clock.Now())[0]
	require.EqualValues(t, held, whole(t, cells["mrr"]))
	require.EqualValues(t, held-10_000_000, whole(t, cells["cmrr"]), "Dave's cancel is committed")

	t.Run("forecast-horizon", func(t *testing.T) {
		forecast := billing.QueryMetricsParams{Measures: []string{"renewals_due"}, Filters: usd, Range: &billing.MetricsRange{Next: "12m"}}
		_, err := invoke[*billing.MetricsResult](t.Context(), a.alphaRemote, "QueryMetrics", forecast)
		require.NoError(t, err)
		forecast.Range = &billing.MetricsRange{Next: "2000y"}
		_, err = invoke[*billing.MetricsResult](t.Context(), a.alphaRemote, "QueryMetrics", forecast)
		failure := requireCode(t, err, billing.CodeMetricsQueryInvalid)
		require.Contains(t, failure.Message, "12 months")
	})
	t.Run("forecast-budget", func(t *testing.T) {
		// Drain workers before taking the lock used to observe forecast reads.
		// Convergence reads subscription_items too.
		require.NoError(t, fleet.Stop(t.Context()))
		lock, err := a.pool.Begin(t.Context())
		require.NoError(t, err)
		defer func() { _ = lock.Rollback(context.WithoutCancel(t.Context())) }()
		_, err = lock.Exec(t.Context(), "LOCK TABLE "+pgx.Identifier{a.schema, "subscription_items"}.Sanitize()+" IN ACCESS EXCLUSIVE MODE")
		require.NoError(t, err)

		forecast := billing.QueryMetricsParams{Measures: []string{"renewals_due"}, Filters: usd, Range: &billing.MetricsRange{Next: "30d"}}
		t.Run("direct", func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 9*time.Second)
			defer cancel()
			_, err := invoke[*billing.MetricsResult](ctx, a.alphaRemote, "QueryMetrics", forecast)
			failure := requireCode(t, err, billing.CodeServiceUnavailable)
			require.Contains(t, failure.Message, "time budget")
		})
		t.Run("batch", func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 9*time.Second)
			defer cancel()
			queries := []billing.MetricsBatchQuery{
				{ID: "cash", Query: billing.QueryMetricsParams{Measures: []string{"cash"}, Range: &billing.MetricsRange{Last: "30d"}, Filters: usd}},
			}
			// More distinct forecasts than batch workers, so later queries
			// must share the first wave's budget.
			for day := 1; day <= 12; day++ {
				query := forecast
				query.Range = &billing.MetricsRange{Next: fmt.Sprintf("%dd", day)}
				queries = append(queries, billing.MetricsBatchQuery{ID: query.Range.Next, Query: query})
			}
			answers := map[string]billing.MetricsBatchAnswer{}
			err := queryMetricsBatch(ctx, a.alphaRemote, billing.QueryMetricsBatchParams{Queries: queries}, func(line billing.MetricsBatchAnswer) error {
				answers[*line.ID] = line
				return nil
			})
			assert.NotNil(t, answers["cash"].Result, "cash reads while the forecasts wait")
			require.NoError(t, err)
			require.Len(t, answers, len(queries))
			for _, query := range queries[1:] {
				answer := answers[query.ID]
				require.Nil(t, answer.Result)
				require.NotNil(t, answer.Error)
				require.Equal(t, billing.CodeServiceUnavailable, answer.Error.Code)
				require.Contains(t, answer.Error.Message, "time budget")
			}
		})
		// A canceled read's wait ends once PostgreSQL handles the cancel, which a loaded runner can take seconds to do.
		eventually(t, func() bool {
			var waiting int
			err := a.pool.QueryRow(t.Context(), "SELECT count(*) FROM pg_locks WHERE relation = $1::regclass AND NOT granted",
				pgx.Identifier{a.schema, "subscription_items"}.Sanitize()).Scan(&waiting)
			return err == nil && waiting == 0
		}, 20*time.Second, 20*time.Millisecond, "forecast reads release their PostgreSQL waits")
		require.NoError(t, lock.Rollback(t.Context()))
		require.EqualValues(t, 20_000_000, whole(t, only(t, metricTable(t, a.alpha, forecast))["renewals_due"]))
	})

	// Overview KPIs lead the dashboard above the Forecast section.
	board, err := invoke[*ops.Dashboard](t.Context(), a.alpha, "GetDashboard")
	require.NoError(t, err)
	require.Equal(t, "section-overview", board.Widgets[0].ID)
	require.Equal(t, "section-forecast", widget(t, board.Widgets, "section-forecast").ID)
	forecast := widget(t, board.Widgets, "kpi-expected-renewals")
	require.Equal(t, "forecast", forecast.Viz)
	require.Equal(t, []string{"kpi-expected-renewals", "kpi-expected-new-sales", "renewals-due", "scheduled-mrr"}, sectionWidgets(board, "Forecast"))
	require.Equal(t, "kpi-mrr", sectionWidgets(board, "Overview")[0])
	answers := overviewAnswers(t, a.alpha, board.Widgets, "USD")
	require.Equal(t, cells["expected_renewal_revenue"], only(t, answers["kpi-expected-renewals"])["expected_renewal_revenue"])
	for _, id := range []string{"kpi-voluntary-churn", "kpi-involuntary-churn"} {
		require.NotEmpty(t, answers[id], id)
	}
	require.EqualValues(t, held, whole(t, only(t, answers["kpi-mrr"])["mrr"]), "MRR leads the historical overview")
}

// buyCard is the customer signed in with token buying price with a new card
// ending last4.
func buyCard(t *testing.T, a *authorityWorld, provider *providerLedger, token string, price billing.PriceID, key, last4 string) *billing.Subscription {
	t.Helper()
	card := provider.core.NewPaymentMethod(stripemock.Card{Brand: "visa", Last4: last4})
	input := billing.CreateMyCheckoutSessionParams{Lines: []billing.LineParams{{PriceID: price}}, ExpectedTotal: ptr(decUSD(10_000_000)), Reusable: ptr(true), Payment: &billing.PaymentParams{Token: card}}
	status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", token, input, map[string]string{"Idempotency-Key": key})
	require.Equal(t, http.StatusCreated, status, string(raw))
	invoice := paidCheckoutInvoice(t, a, raw)
	require.Equal(t, billing.InvoicePaid, invoice.Status, string(raw))
	sub, err := a.alpha.Subscriptions().Get(t.Context(), *invoice.Lines[0].SubscriptionID)
	require.NoError(t, err)
	return sub
}
