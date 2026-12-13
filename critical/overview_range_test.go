//go:build integration

package critical_test

import (
	"net/http"
	"testing"
	"time"

	"github.com/open-rails/authkit/authtest"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/billing/ops"
	"github.com/open-rails/openrails/catalog"
)

// The overview's tiles follow the page's range and say how it moved from the
// period before: a flow over the range against the same flow before it, a
// level by its change; its churn tiles draw each day's cancel decisions and
// failed-payment ends.
func TestOverviewRange(t *testing.T) {
	t.Run("OR-J53-S24/the-top-row-follows-the-pages-range-against-the-period-before-and-members-draws-joins-by-day", rangeTiles)
	t.Run("OR-J53-S28/the-voluntary-churn-tile-draws-cancel-decisions-each-day-a-resumed-one-on-none", voluntaryCancelsByDay)
	t.Run("OR-J53-S29/the-involuntary-churn-tile-draws-the-customers-ended-for-a-failed-payment-each-day", failedPaymentEndsByDay)
}

// chartByDay is a tile's chart each day of the last 30, as the console draws
// it: the days with a count.
func chartByDay(t *testing.T, client *openrails.Client, w ops.DashboardWidget) map[string]int64 {
	t.Helper()
	require.NotNil(t, w.Chart, w.ID)
	q := billing.QueryMetricsParams{Measures: w.Chart.Measures, Filters: w.Chart.Filters, By: []string{"time"}, Grain: "day", Range: &billing.MetricsRange{Last: "30d"}}
	out := map[string]int64{}
	for _, row := range metricTable(t, client, q) {
		if n := whole(t, row[w.Chart.Measures[0]]); n != 0 {
			out[row["time"].(string)] = n
		}
	}
	return out
}

// dayOf is the UTC day t falls on, as a time bucket names it.
func dayOf(at time.Time) string { return at.UTC().Truncate(24 * time.Hour).Format(time.RFC3339) }

// Alice cancels twenty days ago; Bob cancels and takes it back an hour
// later; the merchant cancels Carol's eight days ago. Of a host's book,
// Ann's cancel was decided twenty-five days ago and Ben's no one dated: it is
// dated by his end, fifteen days ago. The voluntary churn tile draws each
// day's cancel decisions, by when they were made: Alice's, Carol's, Ann's and
// Ben's on their days, Bob's on none; the book's are unknown until NMI is
// read.
func voluntaryCancelsByDay(t *testing.T) {
	day := 24 * time.Hour
	a, p := newPaymentWorld(t)
	plan := mrrPlan(t, a.alpha, "cancels-monthly", billing.CreatePriceParams{Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(10_000_000), BillingIntervalHours: ptr(720), AccessDurationHours: ptr(720)}})
	carolToken := signIn(t, a.auth, authtest.NewUser(t, a.auth)).AccessToken
	alice := buyCard(t, a, p, a.aliceToken, plan, "cancels-alice", "4242")
	bob := buyCard(t, a, p, a.bobToken, plan, "cancels-bob", "4343")
	carol := buyCard(t, a, p, carolToken, plan, "cancels-carol", "4444")
	a.clock.Advance(2 * day)
	customerCancel(t, a, alice.ID)
	aliceDay := a.clock.Now()
	status, raw := a.request(t, http.MethodPost, "/v1/me/subscriptions/"+bob.ID.String()+"/cancel", a.bobToken, map[string]any{})
	require.Equal(t, http.StatusOK, status, string(raw))
	a.clock.Advance(time.Hour)
	_, err := invoke[*billing.Subscription](t.Context(), a.alpha, "ResumeSubscription", bob.ID)
	require.NoError(t, err)
	a.clock.Advance(12 * day)
	_, err = a.alpha.Subscriptions().Cancel(t.Context(), carol.ID, billing.CancelSubscriptionParams{Reason: "The merchant ends it"})
	require.NoError(t, err)
	carolDay := a.clock.Now()
	a.clock.Advance(8*day - 2*time.Hour)

	board, err := invoke[*ops.Dashboard](t.Context(), a.alpha, "GetDashboard")
	require.NoError(t, err)
	tile := widget(t, board.Widgets, "kpi-voluntary-churn")
	require.NotNil(t, tile.Chart, "the tile draws its cancellations each day")
	require.Equal(t, "Cancellations each day", tile.Chart.Label)
	require.Equal(t, map[string]int64{dayOf(aliceDay): 1, dayOf(carolDay): 1}, chartByDay(t, a.alpha, tile),
		"each cancel on the day it was decided; Bob took his back")

	// A host's book: Ann's cancel was decided twenty-five days ago, Ben's no
	// one dated.
	c := newClaimWorld(t)
	decided, benEnd := c.now.Add(-25*day), c.now.Add(-15*day)
	book := billing.DeclaredBilling{}
	for _, m := range []struct {
		end time.Time
		at  *time.Time
	}{{c.now.Add(-10 * day), &decided}, {benEnd, nil}} {
		member := c.schedule(t, c.now.Add(-60*day), m.end)
		for at := member.start; at.Before(m.end); at = at.Add(7 * day) {
			c.p.core.AddScheduleSale(member.schedule, at)
		}
		c.p.core.DeleteSchedule(member.schedule)
		book.Customers = append(book.Customers, billing.DeclaredCustomer{Customer: member.customer})
		book.Subscriptions = append(book.Subscriptions, c.subscription(member, "legacy-"+member.schedule, &billing.DeclaredEnd{At: m.end, CanceledAt: m.at, EndReason: billing.EndReasonUser}))
	}
	res := c.post(t, book)
	require.Len(t, res.Imported, 2, "%v", res.Reasons)
	board, err = invoke[*ops.Dashboard](t.Context(), c.a.alpha, "GetDashboard")
	require.NoError(t, err)
	tile = widget(t, board.Widgets, "kpi-voluntary-churn")
	// Until NMI is read, the book's PSP is known through no instant: each
	// day's cancellations are unknown, never none.
	q := billing.QueryMetricsParams{Measures: tile.Chart.Measures, Filters: tile.Chart.Filters, By: []string{"time"}, Grain: "day", Range: &billing.MetricsRange{Last: "30d"}}
	unread := metricTable(t, c.a.alpha, q)
	require.NotEmpty(t, unread)
	for _, row := range unread {
		require.Nil(t, row[tile.Chart.Measures[0]], "on %v", row["time"])
	}
	readNMI(t, c)
	require.Equal(t, map[string]int64{dayOf(decided): 1, dayOf(benEnd): 1}, chartByDay(t, c.a.alpha, tile),
		"Ann's cancel on the day the book dated it, Ben's on his end")
}

// Of a host's book, Dee's membership ended twelve days ago on a failed
// payment, Cal's twenty days ago on his own cancel and Eve's six days ago
// for no recorded reason; NMI's reads state when each began and the weeks
// each paid. The involuntary churn tile draws Dee alone, on the day her MRR
// went to none.
func failedPaymentEndsByDay(t *testing.T) {
	day := 24 * time.Hour
	c := newClaimWorld(t)
	book := billing.DeclaredBilling{}
	ends := []struct {
		end    time.Time
		reason billing.EndReason
	}{{c.now.Add(-12 * day), billing.EndReasonDunningExhausted}, {c.now.Add(-20 * day), billing.EndReasonUser}, {c.now.Add(-6 * day), ""}}
	for _, m := range ends {
		member := c.schedule(t, c.now.Add(-40*day), m.end)
		for at := member.start; at.Before(m.end); at = at.Add(7 * day) {
			c.p.core.AddScheduleSale(member.schedule, at)
		}
		c.p.core.DeleteSchedule(member.schedule)
		book.Customers = append(book.Customers, billing.DeclaredCustomer{Customer: member.customer})
		book.Subscriptions = append(book.Subscriptions, c.subscription(member, "legacy-"+member.schedule, &billing.DeclaredEnd{At: m.end, EndReason: m.reason}))
	}
	res := c.post(t, book)
	require.Len(t, res.Imported, 3, "%v", res.Reasons)
	readNMI(t, c)

	board, err := invoke[*ops.Dashboard](t.Context(), c.a.alpha, "GetDashboard")
	require.NoError(t, err)
	tile := widget(t, board.Widgets, "kpi-involuntary-churn")
	require.NotNil(t, tile.Chart, "the tile draws its failed-payment ends each day")
	require.Equal(t, "Ended for failed payment each day", tile.Chart.Label)
	require.Equal(t, map[string]int64{dayOf(ends[0].end): 1}, chartByDay(t, c.a.alpha, tile),
		"Dee on the day her MRR ended; a cancel or an end of no recorded reason is not a failed payment")
}

// forecastMeasures are the overview forecast's: the figure, the amounts it
// is reached from and the rates it assumes.
var forecastMeasures = []string{"expected_renewal_revenue", "renewals_due", "scheduled_renewal_loss", "expected_renewal_loss",
	"expected_cancel_rate", "expected_rebill_rate", "expected_involuntary_rate"}

// compared is a query's one row and its comparison row, empty when the
// window before holds nothing.
func compared(t *testing.T, client *openrails.Client, q billing.QueryMetricsParams) (now, before map[string]any) {
	t.Helper()
	result, err := invoke[*billing.MetricsResult](t.Context(), client, "QueryMetrics", q)
	require.NoError(t, err, "%+v", q)
	require.Len(t, result.Rows, 1, "%+v", q)
	require.LessOrEqual(t, len(result.CompareRows), 1, "%+v", q)
	decode := func(row []any) map[string]any {
		cells := map[string]any{}
		for i, c := range result.Columns {
			if c.Unit != "money" {
				cells[c.Name] = row[i]
			}
		}
		cur := ""
		if c, ok := cells["currency"].(string); ok {
			cur = c
		} else if f := q.Filters["currency"]; len(f) == 1 {
			cur = f[0]
		}
		for i, c := range result.Columns {
			if c.Unit != "money" {
				continue
			}
			if row[i] == nil {
				cells[c.Name] = nil
				continue
			}
			raw, ok := row[i].(string)
			require.True(t, ok, "money cell %s must be a decimal string, got %T (%v)", c.Name, row[i], row[i])
			native, err := catalog.Decimal(raw).ParseInt64(decScale(t, client, cur))
			require.NoError(t, err, "money cell %s (%s) = %q", c.Name, cur, raw)
			cells[c.Name] = metricMoney{raw: raw, native: native}
		}
		return cells
	}
	now, before = decode(result.Rows[0]), map[string]any{}
	if len(result.CompareRows) == 1 {
		before = decode(result.CompareRows[0])
	}
	return now, before
}

// widget is the overview's widget id.
func widget(t *testing.T, widgets []ops.DashboardWidget, id string) ops.DashboardWidget {
	t.Helper()
	for _, w := range widgets {
		if w.ID == id {
			return w
		}
	}
	require.Failf(t, "no widget", "%s", id)
	return ops.DashboardWidget{}
}

// Carol subscribed fifty days ago and canceled at her period's end, twenty
// days ago, when Alice subscribed; Carol came back ten days ago and Bob three.
// Over the last 30 days the overview counts two new customers and one
// reactivated against Carol's first start before them, over 7 days Bob
// alone. Each top-row tile follows the page's range against the period
// before, its title naming no window; MRR and Members compare by their
// change; and Members draws who joined and who came back each day.
func rangeTiles(t *testing.T) {
	day := 24 * time.Hour
	a, p := newPaymentWorld(t)
	monthly := billing.CreatePriceParams{Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(10_000_000), BillingIntervalHours: ptr(720), AccessDurationHours: ptr(720)}}
	plan, other := mrrPlan(t, a.alpha, "range-monthly", monthly), mrrPlan(t, a.alpha, "range-other", monthly)
	carolToken := signIn(t, a.auth, authtest.NewUser(t, a.auth)).AccessToken
	carol := buyCard(t, a, p, carolToken, plan, "range-carol", "4444")
	status, raw := a.request(t, http.MethodPost, "/v1/me/subscriptions/"+carol.ID.String()+"/cancel", carolToken, map[string]any{})
	require.Equal(t, http.StatusOK, status, string(raw))
	a.clock.Advance(30*day + time.Hour)
	alice := buyCard(t, a, p, a.aliceToken, plan, "range-alice", "4242")
	a.clock.Advance(10 * day)
	back := buyCard(t, a, p, carolToken, other, "range-carol-back", "4646")
	a.clock.Advance(7 * day)
	bob := buyCard(t, a, p, a.bobToken, plan, "range-bob", "4343")
	a.clock.Advance(3*day - 3*time.Hour)

	board, err := invoke[*ops.Dashboard](t.Context(), a.alpha, "GetDashboard")
	require.NoError(t, err)
	monthlyMembers, otherMembers := "kpi-members:"+productOf(t, a, plan), "kpi-members:"+productOf(t, a, other)
	titles := map[string]string{"kpi-mrr": "MRR", monthlyMembers: "Members · range-monthly", otherMembers: "Members · range-other",
		"kpi-new-customers":   "New sales",
		"kpi-voluntary-churn": "Voluntary churn", "kpi-involuntary-churn": "Involuntary churn", "kpi-nrr": "Net revenue retention", "kpi-at-risk": "At-risk MRR"}
	for id, title := range titles {
		w := widget(t, board.Widgets, id)
		require.Equal(t, title, w.Title, "a title names no window: the page's range is the tile's")
		require.False(t, w.FixedRange, id)
		require.Equal(t, &billing.MetricsRange{Last: "30d"}, w.Query.Range, id)
		require.Equal(t, "previous_period", w.Query.Compare, id)
	}
	forecast := widget(t, board.Widgets, "kpi-expected-renewals")
	require.Equal(t, "Expected renewal revenue", forecast.Title)
	require.False(t, forecast.FixedRange, "the forecast follows the forecast section's forward horizon")

	// The page's range applied as the console applies it.
	over := func(id string, r *billing.MetricsRange) (map[string]any, map[string]any) {
		q := widget(t, board.Widgets, id).Query
		q.Range = r
		if id == "kpi-mrr" {
			q.Filters = usdOnly
		}
		return compared(t, a.alpha, q)
	}
	month, week := &billing.MetricsRange{Last: "30d"}, &billing.MetricsRange{Last: "7d"}
	now, before := over("kpi-new-customers", month)
	require.EqualValues(t, 3, whole(t, now["subscriber_movements"]), "Alice and Bob (brand new) plus Carol (returning)")
	require.EqualValues(t, 1, whole(t, before["subscriber_movements"]), "Carol's first start, the 30 days before")
	reactivation := func(r *billing.MetricsRange) (map[string]any, map[string]any) {
		return compared(t, a.alpha, billing.QueryMetricsParams{
			Measures: []string{"subscriber_movements"}, Filters: map[string][]string{"movement": {"reactivation"}}, Range: r, Compare: "previous_period",
		})
	}
	now, before = reactivation(month)
	require.EqualValues(t, 1, whole(t, now["subscriber_movements"]), "Carol came back")
	require.Zero(t, whole(t, before["subscriber_movements"]), "nobody came back before")
	now, _ = over("kpi-new-customers", week)
	require.EqualValues(t, 1, whole(t, now["subscriber_movements"]), "Bob alone in 7 days")
	now, _ = reactivation(week)
	require.Zero(t, whole(t, now["subscriber_movements"]))
	now, _ = over("kpi-voluntary-churn", month)
	require.Zero(t, fraction(t, now["subscriber_churn_rate"]), "Carol reactivated within the 30 days, so customer-centric voluntary churn is zero")
	now, _ = over("kpi-voluntary-churn", week)
	require.Zero(t, fraction(t, now["subscriber_churn_rate"]), "nobody left in 7 days")
	now, before = over("kpi-mrr", month)
	require.EqualValues(t, 30_000_000, whole(t, now["mrr"]))
	require.EqualValues(t, 10_000_000, whole(t, before["mrr"]), "less its change: Alice, Bob and Carol's return, less Carol's churn")
	now, before = over(monthlyMembers, month)
	require.EqualValues(t, 2, whole(t, now["members"]), "Alice and Bob on range-monthly")
	require.EqualValues(t, 1, whole(t, before["members"]), "Carol held range-monthly as the 30 days began")
	now, before = over(otherMembers, month)
	require.EqualValues(t, 1, whole(t, now["members"]), "Carol on range-other")
	require.Zero(t, whole(t, before["members"]), "nobody held range-other as the 30 days began")

	// New and reactivated customers remain queryable by day over the range.
	byDay := map[string]map[string]int64{}
	for _, row := range metricTable(t, a.alpha, billing.QueryMetricsParams{
		Measures: []string{"subscriber_movements"}, By: []string{"time", "movement"}, Grain: "day",
		Filters: map[string][]string{"movement": {"new", "reactivation"}}, Range: month,
	}) {
		if n := whole(t, row["subscriber_movements"]); n != 0 {
			bucket := row["time"].(string)
			if byDay[bucket] == nil {
				byDay[bucket] = map[string]int64{}
			}
			byDay[bucket][row["movement"].(string)] = n
		}
	}
	dayOf := func(s *billing.Subscription) string { return s.StartedAt.UTC().Truncate(day).Format(time.RFC3339) }
	require.Equal(t, map[string]map[string]int64{dayOf(alice): {"new": 1}, dayOf(back): {"reactivation": 1}, dayOf(bob): {"new": 1}}, byDay)
	answers := overviewAnswers(t, a.alpha, board.Widgets, "USD")
	require.EqualValues(t, 3, whole(t, only(t, answers["kpi-new-customers"])["subscriber_movements"]))
}
