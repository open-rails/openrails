//go:build integration

package critical_test

import (
	"math"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/open-rails/authkit/authtest"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
)

// The overview's tiles follow the page's range and say how it moved from the
// period before: a flow over the range against the same flow before it, a
// level by its change from the business, never what opened in the record;
// and the renewals it expects have a figure from churn while no renewal
// outcome is known.
func TestOverviewRange(t *testing.T) {
	t.Run("OR-J53-S24/the-top-row-follows-the-pages-range-against-the-period-before-and-members-draws-joins-by-day", rangeTiles)
	t.Run("OR-J53-S25/a-levels-comparison-across-an-import-counts-only-real-movements", levelAcrossImport)
	t.Run("OR-J53-S26/a-forecast-without-renewal-outcomes-takes-the-churn-of-the-months-before", forecastFromChurn)
	t.Run("OR-J53-S27/a-provider-run-renewal-no-read-dates-counts-from-its-mrr-and-is-named-undated", undatedRenewals)
	t.Run("OR-J53-S28/the-voluntary-churn-tile-draws-cancel-decisions-each-day-a-resumed-or-undated-one-on-none", voluntaryCancelsByDay)
	t.Run("OR-J53-S29/the-involuntary-churn-tile-draws-the-customers-ended-for-a-failed-payment-each-day", failedPaymentEndsByDay)
}

// chartByDay is a tile's chart each day of the last 30, as the console draws
// it: the days with a count.
func chartByDay(t *testing.T, client *openrails.Client, w billing.DashboardWidget) map[string]int64 {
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
// later; the merchant cancels Carol's eight days ago. Of a legacy book,
// Ann's cancel was decided twenty-five days ago and Ben's no one dated. The
// voluntary churn tile draws each day's cancel decisions, by when they were
// made: Alice's, Carol's and Ann's on their days, Bob's and Ben's on none.
func voluntaryCancelsByDay(t *testing.T) {
	day := 24 * time.Hour
	a, p := newPaymentWorld(t, func(w *world) { w.clock.Advance(-22 * day) })
	plan := mrrPlan(t, a.alpha, "cancels-monthly", billing.CreatePriceParams{UnitAmount: 10_000_000, Currency: "USD", BillingIntervalHours: ptr(720), AccessDurationHours: ptr(720)})
	carolToken := signIn(t, a.auth, authtest.NewUser(t, a.auth)).AccessToken
	alice := buyCard(t, a, p, a.aliceToken, plan, "cancels-alice", "4242")
	bob := buyCard(t, a, p, a.bobToken, plan, "cancels-bob", "4343")
	carol := buyCard(t, a, p, carolToken, plan, "cancels-carol", "4444")
	a.clock.Advance(2 * day)
	customerCancel(t, a, alice.ID)
	aliceDay := a.clock.Now()
	status, raw := a.request(t, http.MethodPost, "/v1/me/subscriptions/"+bob.ID.String()+"/cancel", a.bobToken, map[string]any{"reason": "stops renewing"})
	require.Equal(t, http.StatusOK, status, string(raw))
	a.clock.Advance(time.Hour)
	_, err := a.alpha.ResumeSubscription(t.Context(), bob.ID)
	require.NoError(t, err)
	a.clock.Advance(12 * day)
	_, err = a.alpha.CancelSubscription(t.Context(), carol.ID, billing.CancelSubscriptionParams{Reason: "The merchant ends it"})
	require.NoError(t, err)
	carolDay := a.clock.Now()
	a.clock.Advance(8*day - 2*time.Hour)

	board, err := a.alpha.GetDashboard(t.Context())
	require.NoError(t, err)
	tile := widget(t, board.Widgets, "kpi-voluntary-churn")
	require.NotNil(t, tile.Chart, "the tile draws its cancellations each day")
	require.Equal(t, "Cancellations each day", tile.Chart.Label)
	require.Equal(t, map[string]int64{dayOf(aliceDay): 1, dayOf(carolDay): 1}, chartByDay(t, a.alpha, tile),
		"each cancel on the day it was decided; Bob took his back")

	iw := bootImportWorld(t, "ccbill")
	price := ccbillMemberPrice(t, iw.alpha)
	now := iw.clock.Now().UTC().Truncate(time.Second)
	decided := now.Add(-25 * day)
	book := billing.DeclaredBilling{AsOf: now, DefaultPSP: billing.PSPRef{Key: "ccbill"}}
	for _, m := range []struct {
		ref string
		end time.Time
		at  *time.Time
	}{{"01", now.Add(-10 * day), &decided}, {"02", now.Add(-15 * day), nil}} {
		customer := billing.CustomerID(uuid.New())
		sub, sale := legacyCCBillMember(customer, price, "9100000000000013"+m.ref, "0810000000000013"+m.ref, m.end)
		sub.AcceptedSchedule, sub.End = nil, &billing.DeclaredEnd{At: m.end, Reason: billing.EndUserCanceled, CanceledAt: m.at}
		book.Customers = append(book.Customers, billing.DeclaredCustomer{Customer: customer})
		book.Subscriptions, book.Transactions = append(book.Subscriptions, sub), append(book.Transactions, sale)
	}
	res, err := iw.alpha.ImportBilling(t.Context(), book)
	require.NoError(t, err)
	require.Len(t, res.Imported, 2, "%v", res.Reasons)
	board, err = iw.alpha.GetDashboard(t.Context())
	require.NoError(t, err)
	require.Equal(t, map[string]int64{dayOf(decided): 1}, chartByDay(t, iw.alpha, widget(t, board.Widgets, "kpi-voluntary-churn")),
		"Ann's cancel on the day legacy recorded it; Ben's no one dated is on no day")
}

// Of a legacy book, Dee's membership ended twelve days ago on a failed
// payment, Cal's twenty days ago on his own cancel and Eve's six days ago
// for no recorded reason. The involuntary churn tile draws Dee alone, on
// the day her MRR went to none.
func failedPaymentEndsByDay(t *testing.T) {
	day := 24 * time.Hour
	iw := bootImportWorld(t, "ccbill")
	price := ccbillMemberPrice(t, iw.alpha)
	now := iw.clock.Now().UTC().Truncate(time.Second)
	book := billing.DeclaredBilling{AsOf: now, DefaultPSP: billing.PSPRef{Key: "ccbill"}}
	ends := []struct {
		ref    string
		end    time.Time
		reason billing.EndReason
	}{{"01", now.Add(-12 * day), billing.EndPaymentFailed}, {"02", now.Add(-20 * day), billing.EndUserCanceled}, {"03", now.Add(-6 * day), billing.EndUnknown}}
	for _, m := range ends {
		customer := billing.CustomerID(uuid.New())
		sub, sale := legacyCCBillMember(customer, price, "9100000000000014"+m.ref, "0810000000000014"+m.ref, m.end)
		sub.AcceptedSchedule, sub.End = nil, &billing.DeclaredEnd{At: m.end, Reason: m.reason}
		book.Customers = append(book.Customers, billing.DeclaredCustomer{Customer: customer})
		book.Subscriptions, book.Transactions = append(book.Subscriptions, sub), append(book.Transactions, sale)
	}
	res, err := iw.alpha.ImportBilling(t.Context(), book)
	require.NoError(t, err)
	require.Len(t, res.Imported, 3, "%v", res.Reasons)

	board, err := iw.alpha.GetDashboard(t.Context())
	require.NoError(t, err)
	tile := widget(t, board.Widgets, "kpi-involuntary-churn")
	require.NotNil(t, tile.Chart, "the tile draws its failed-payment ends each day")
	require.Equal(t, "Ended for failed payment each day", tile.Chart.Label)
	require.Equal(t, map[string]int64{dayOf(ends[0].end): 1}, chartByDay(t, iw.alpha, tile),
		"Dee on the day her MRR ended; a cancel or an end of no recorded reason is not a failed payment")
}

// Four legacy CCBill members: Ann's current cycle is a sale the book holds,
// so her renewal in 5 days is dated; Ben's paid-through in 10 days, Cal's 400
// days ahead and Dee's 10 days ago are the book's claims. The forecast counts
// Ann's renewal and, for the three, their MRR over the window, naming them
// undated by the PSP whose read would date them.
func undatedRenewals(t *testing.T) {
	day := 24 * time.Hour
	iw := bootImportWorld(t, "ccbill")
	price := ccbillMemberPrice(t, iw.alpha)
	now := iw.clock.Now().UTC().Truncate(time.Second)
	started := now.Add(-200 * day)
	book := billing.DeclaredBilling{AsOf: now, DefaultPSP: billing.PSPRef{Key: "ccbill"}}
	member := func(ref string, paid time.Time, sold bool) billing.CustomerID {
		customer := billing.CustomerID(uuid.New())
		sub, sale := legacyCCBillMember(customer, price, "9100000000000012"+ref, "0810000000000012"+ref, paid)
		sub.StartedAt = started
		book.Customers = append(book.Customers, billing.DeclaredCustomer{Customer: customer})
		book.Subscriptions = append(book.Subscriptions, sub)
		if sold {
			book.Transactions = append(book.Transactions, sale)
		}
		return customer
	}
	// Ann's current cycle is a sale the book holds; Ben's paid-through in
	// 10 days, Cal's 400 days ahead and Dee's 10 days ago are its claims.
	ann := member("01", now.Add(5*day), true)
	member("02", now.Add(10*day), false)
	member("03", now.Add(400*day), false)
	member("04", now.Add(-10*day), false)
	res, err := iw.alpha.ImportBilling(t.Context(), book)
	require.NoError(t, err)
	require.Len(t, res.Imported, 4, "%v", res.Reasons)
	require.Equal(t, billing.SubscriptionActive, onlySubscription(t, iw.alpha, ann).Status)

	usd := map[string][]string{"currency": {"USD"}}
	ahead := &billing.MetricsRange{Next: "30d"}
	result, err := iw.alpha.QueryMetrics(t.Context(), billing.QueryMetricsParams{Measures: append(forecastMeasures, "undated_renewals", "undated_renewal_mrr", "estimated_renewals_due"),
		Range: ahead, Filters: usd})
	require.NoError(t, err)
	require.Len(t, result.Rows, 1)
	row := map[string]any{}
	for i, c := range result.Columns {
		row[c.Name] = result.Rows[0][i]
	}
	require.EqualValues(t, 10_000_000, whole(t, row["renewals_due"]), "Ann's renewal alone has a date")
	require.EqualValues(t, 3, whole(t, row["undated_renewals"]), "Ben's, Cal's and Dee's wait for CCBill's schedule: never a guessed date")
	require.EqualValues(t, 3*ccbillMemberMRR, whole(t, row["undated_renewal_mrr"]))
	// Over the rest of the 30 days their MRR is what they are due: an
	// expectation from their price, no date invented.
	months := result.Range.To.Sub(iw.clock.Now()).Seconds() / 2629800
	require.InDelta(t, 3*ccbillMemberMRR*months, float64(whole(t, row["estimated_renewals_due"])), 200)
	require.InDelta(t, 10_000_000+3*ccbillMemberMRR*months, float64(whole(t, row["expected_renewal_revenue"])), 200,
		"nobody left in the months before: Ann's renewal in full and the three's MRR for the window")
	require.InDelta(t, 0, float64(whole(t, row["expected_renewal_loss"])), 1)
	byPSP := metricTable(t, iw.alpha, billing.QueryMetricsParams{Measures: []string{"undated_renewals"}, By: []string{"psp"}, Range: ahead, Filters: usd})
	require.Len(t, byPSP, 1)
	require.Equal(t, "psp_"+onlySubscription(t, iw.alpha, ann).PSPID.UUID().String(), byPSP[0]["psp"], "the PSP whose read dates them")
}

// calendarMonths is how many UTC calendar months [from, to) covers, each
// month counting the share of its days: a rate's months, as the engine
// reads them.
func calendarMonths(from, to time.Time) float64 {
	n := 0.0
	for cur := time.Date(from.Year(), from.Month(), 1, 0, 0, 0, 0, time.UTC); cur.Before(to); cur = cur.AddDate(0, 1, 0) {
		next := cur.AddDate(0, 1, 0)
		lo, hi := cur, next
		if from.After(lo) {
			lo = from
		}
		if to.Before(hi) {
			hi = to
		}
		if hi.After(lo) {
			n += hi.Sub(lo).Hours() / next.Sub(cur).Hours()
		}
	}
	return n
}

// forecastMeasures are the overview forecast's: the figure, the amounts it
// is reached from and the rates it assumes.
var forecastMeasures = []string{"expected_renewal_revenue", "renewals_due", "scheduled_renewal_loss", "expected_renewal_loss",
	"expected_cancel_rate", "expected_rebill_rate", "expected_involuntary_rate"}

// compared is a query's one row and its comparison row, empty when the
// window before holds nothing.
func compared(t *testing.T, client *openrails.Client, q billing.QueryMetricsParams) (now, before map[string]any) {
	t.Helper()
	result, err := client.QueryMetrics(t.Context(), q)
	require.NoError(t, err, "%+v", q)
	require.Len(t, result.Rows, 1, "%+v", q)
	require.LessOrEqual(t, len(result.CompareRows), 1, "%+v", q)
	now, before = map[string]any{}, map[string]any{}
	for i, c := range result.Columns {
		now[c.Name] = result.Rows[0][i]
		if len(result.CompareRows) == 1 {
			before[c.Name] = result.CompareRows[0][i]
		}
	}
	return now, before
}

// widget is the overview's widget id.
func widget(t *testing.T, widgets []billing.DashboardWidget, id string) billing.DashboardWidget {
	t.Helper()
	for _, w := range widgets {
		if w.ID == id {
			return w
		}
	}
	require.Failf(t, "no widget", "%s", id)
	return billing.DashboardWidget{}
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
	a, p := newPaymentWorld(t, func(w *world) { w.clock.Advance(-50*day + 2*time.Hour) })
	monthly := billing.CreatePriceParams{UnitAmount: 10_000_000, Currency: "USD", BillingIntervalHours: ptr(720), AccessDurationHours: ptr(720)}
	plan, other := mrrPlan(t, a.alpha, "range-monthly", monthly), mrrPlan(t, a.alpha, "range-other", monthly)
	carolToken := signIn(t, a.auth, authtest.NewUser(t, a.auth)).AccessToken
	carol := buyCard(t, a, p, carolToken, plan, "range-carol", "4444")
	status, raw := a.request(t, http.MethodPost, "/v1/me/subscriptions/"+carol.ID.String()+"/cancel", carolToken, map[string]any{"reason": "stops renewing"})
	require.Equal(t, http.StatusOK, status, string(raw))
	a.clock.Advance(30*day + time.Hour)
	alice := buyCard(t, a, p, a.aliceToken, plan, "range-alice", "4242")
	a.clock.Advance(10 * day)
	back := buyCard(t, a, p, carolToken, other, "range-carol-back", "4646")
	a.clock.Advance(7 * day)
	bob := buyCard(t, a, p, a.bobToken, plan, "range-bob", "4343")
	a.clock.Advance(3*day - 3*time.Hour)

	board, err := a.alpha.GetDashboard(t.Context())
	require.NoError(t, err)
	titles := map[string]string{"kpi-mrr": "MRR", "kpi-members": "Members", "kpi-new-customers": "New customers", "kpi-reactivated-customers": "Reactivated customers",
		"kpi-voluntary-churn": "Voluntary churn", "kpi-involuntary-churn": "Involuntary churn", "kpi-nrr": "Net revenue retention", "kpi-at-risk": "At-risk MRR",
		"kpi-members-at-risk": "Members at risk"}
	for id, title := range titles {
		w := widget(t, board.Widgets, id)
		require.Equal(t, title, w.Title, "a title names no window: the page's range is the tile's")
		require.False(t, w.FixedRange, id)
		require.Equal(t, &billing.MetricsRange{Last: "30d"}, w.Query.Range, id)
		require.Equal(t, "previous_period", w.Query.Compare, id)
	}
	forecast := widget(t, board.Widgets, "kpi-expected-renewals")
	require.Equal(t, "Expected renewal revenue", forecast.Title)
	require.False(t, forecast.FixedRange, "the forecast looks as far ahead as the page's range")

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
	require.EqualValues(t, 2, whole(t, now["subscriber_movements"]), "Alice and Bob")
	require.EqualValues(t, 1, whole(t, before["subscriber_movements"]), "Carol's first start, the 30 days before")
	now, before = over("kpi-reactivated-customers", month)
	require.EqualValues(t, 1, whole(t, now["subscriber_movements"]), "Carol came back")
	require.Zero(t, whole(t, before["subscriber_movements"]), "nobody came back before")
	now, _ = over("kpi-new-customers", week)
	require.EqualValues(t, 1, whole(t, now["subscriber_movements"]), "Bob alone in 7 days")
	now, _ = over("kpi-reactivated-customers", week)
	require.Zero(t, whole(t, now["subscriber_movements"]))
	now, _ = over("kpi-voluntary-churn", month)
	require.Positive(t, fraction(t, now["subscriber_churn_rate"]), "Carol's cancel ended her MRR in the 30 days")
	now, _ = over("kpi-voluntary-churn", week)
	require.Zero(t, fraction(t, now["subscriber_churn_rate"]), "nobody left in 7 days")
	now, before = over("kpi-mrr", month)
	require.EqualValues(t, 30_000_000, whole(t, now["mrr"]))
	require.EqualValues(t, 10_000_000, whole(t, before["mrr"]), "less its change: Alice, Bob and Carol's return, less Carol's churn")
	now, before = over("kpi-members", month)
	require.EqualValues(t, 3, whole(t, now["members"]))
	require.EqualValues(t, 1, whole(t, before["members"]), "Carol held access as the 30 days began")

	// Members draws who joined and came back each day of the range.
	gained := widget(t, board.Widgets, "customers-gained-by-day")
	require.Equal(t, "day", gained.Query.Grain)
	members := -1
	for i, w := range board.Widgets {
		if w.ID == "section-members" {
			members = i
		}
		if w.ID == "customers-gained-by-day" {
			require.True(t, members >= 0 && i > members, "in the Members section")
		}
	}
	byDay := map[string]map[string]int64{}
	for _, row := range metricTable(t, a.alpha, gained.Query) {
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
	require.EqualValues(t, 2, whole(t, only(t, answers["kpi-new-customers"])["subscriber_movements"]))
}

// Two members whose starts a legacy book did not record open on the
// import's day, a third began three days ago. Over the week, MRR and Members
// compare with the level less the one real start, so they rose by a half,
// not from nothing; the overview's tiles read the same.
func levelAcrossImport(t *testing.T) {
	c := newClaimWorld(t)
	began := c.now.Add(-3 * claimDay)
	m := c.schedule(t, c.now.Add(-40*claimDay), c.now.Add(2*claimDay))
	n := c.schedule(t, c.now.Add(-40*claimDay), c.now.Add(4*claimDay))
	o := c.schedule(t, began, began.Add(7*claimDay))
	book := c.startlessBook(t, m, "opens-1", c.now.Add(2*claimDay), nil)
	for _, other := range []map[string]any{c.startlessBook(t, n, "opens-2", c.now.Add(4*claimDay), nil), c.startlessBook(t, o, "began", began.Add(7*claimDay), nil)} {
		book["customers"] = append(book["customers"].([]any), other["customers"].([]any)...)
		book["payment_methods"] = append(book["payment_methods"].([]any), other["payment_methods"].([]any)...)
		book["subscriptions"] = append(book["subscriptions"].([]any), other["subscriptions"].([]any)...)
	}
	subs := book["subscriptions"].([]any)
	subs[len(subs)-1].(map[string]any)["started_at"] = began
	res := c.importJSONBook(t, book)
	require.Empty(t, res.Blocked, "%v", res.Reasons)
	level, _ := subscriptionMRRRow(t, c.a, onlySubscription(t, c.a.alpha, o.customer).ID)
	require.Positive(t, level)

	week := &billing.MetricsRange{From: c.now.Add(-7 * claimDay).Format(time.RFC3339), To: c.now.Add(time.Hour).Format(time.RFC3339)}
	now, before := compared(t, c.a.alpha, billing.QueryMetricsParams{Measures: []string{"mrr"}, Range: week, Filters: usdOnly, Compare: "previous_period"})
	require.EqualValues(t, 3*level, whole(t, now["mrr"]))
	require.EqualValues(t, 2*level, whole(t, before["mrr"]), "the level less its one real start: the openings are no growth")
	now, before = compared(t, c.a.alpha, billing.QueryMetricsParams{Measures: []string{"members"}, Range: week, Compare: "previous_period"})
	require.EqualValues(t, 3, whole(t, now["members"]))
	require.EqualValues(t, 2, whole(t, before["members"]), "one join: access opening at the import's evidence is none")
	now, before = compared(t, c.a.alpha, billing.QueryMetricsParams{Measures: []string{"members"}, Range: week, Compare: "previous_period",
		Filters: map[string][]string{"member_state": {"unknown"}}})
	require.Equal(t, whole(t, now["members"])-1, whole(t, before["members"]), "by state the one start entered, the openings entered none")
	// By product, its change takes the product's: the level less its real start.
	result, err := c.a.alpha.QueryMetrics(t.Context(), billing.QueryMetricsParams{Measures: []string{"mrr"}, By: []string{"product_id"}, Range: week, Filters: usdOnly, Compare: "previous_period"})
	require.NoError(t, err)
	require.Len(t, result.CompareRows, 1)
	require.EqualValues(t, 2*level, whole(t, result.CompareRows[0][len(result.Columns)-1]), "by product too: the openings are no growth")

	board, err := c.a.alpha.GetDashboard(t.Context())
	require.NoError(t, err)
	for id, measure := range map[string]string{"kpi-mrr": "mrr", "kpi-members": "members"} {
		q := widget(t, board.Widgets, id).Query
		q.Range = week
		if measure == "mrr" {
			q.Filters = usdOnly
		}
		now, before := compared(t, c.a.alpha, q)
		require.Equal(t, 1.5, float64(whole(t, now[measure]))/float64(whole(t, before[measure])), "%s rose by a half", id)
	}
}

// Six legacy CCBill members since 200 days ago, no renewal outcome known:
// Ann and Ben renew in 5 and 12 days, Fay's cancel ends her in 8. Cal
// canceled 50 days ago and ended 40 ago, Dee's payment failed 30 days ago,
// Eve canceled 100 days ago and ended 60 ago. In the three months before the
// next 30 days the base is five (Eve's cancel was decided before them: its
// renewal was taken off as scheduled), one canceled and one was lost to a
// failed payment. The forecast is what is due, less Fay's scheduled end, less
// those rates applied to Ann's and Ben's renewals.
func forecastFromChurn(t *testing.T) {
	day := 24 * time.Hour
	iw := bootImportWorld(t, "ccbill")
	price := ccbillMemberPrice(t, iw.alpha)
	now := iw.clock.Now().UTC().Truncate(time.Second)
	started := now.Add(-200 * day)
	book := billing.DeclaredBilling{AsOf: now, DefaultPSP: billing.PSPRef{Key: "ccbill"}}
	member := func(ref string, paid time.Time, end *billing.DeclaredEnd) {
		customer := billing.CustomerID(uuid.New())
		sub, sale := legacyCCBillMember(customer, price, "9100000000000011"+ref, "0810000000000011"+ref, paid)
		// A live member's current cycle is a sale the book holds: its
		// renewal is dated.
		sub.StartedAt, sub.End = started, end
		if end != nil {
			sub.AcceptedSchedule, sale.OccurredAt = nil, started
		}
		book.Customers = append(book.Customers, billing.DeclaredCustomer{Customer: customer})
		book.Subscriptions, book.Transactions = append(book.Subscriptions, sub), append(book.Transactions, sale)
	}
	at := func(d time.Duration) *time.Time { v := now.Add(d); return &v }
	member("01", now.Add(5*day), nil)
	member("02", now.Add(12*day), nil)
	member("03", now.Add(8*day), &billing.DeclaredEnd{At: now.Add(8 * day), Reason: billing.EndUserCanceled, CanceledAt: at(-2 * day)})
	member("04", now.Add(-40*day), &billing.DeclaredEnd{At: now.Add(-40 * day), Reason: billing.EndUserCanceled, CanceledAt: at(-50 * day)})
	member("05", now.Add(-30*day), &billing.DeclaredEnd{At: now.Add(-30 * day), Reason: billing.EndPaymentFailed})
	member("06", now.Add(-60*day), &billing.DeclaredEnd{At: now.Add(-60 * day), Reason: billing.EndUserCanceled, CanceledAt: at(-100 * day)})
	res, err := iw.alpha.ImportBilling(t.Context(), book)
	require.NoError(t, err)
	require.Len(t, res.Imported, 6, "%v", res.Reasons)

	usd := map[string][]string{"currency": {"USD"}}
	query := billing.QueryMetricsParams{Measures: forecastMeasures, Range: &billing.MetricsRange{Next: "30d"}, Filters: usd}
	result, err := iw.alpha.QueryMetrics(t.Context(), query)
	require.NoError(t, err)
	require.Len(t, result.Rows, 1)
	row := map[string]any{}
	var period *billing.MetricsResultRange
	for i, c := range result.Columns {
		row[c.Name] = result.Rows[0][i]
		if c.Name == "expected_cancel_rate" {
			period = c.Period
		}
	}
	require.NotNil(t, period)
	require.Nil(t, row["expected_rebill_rate"], "no renewal outcome is known")
	// A share of the base over the three months before, read monthly over
	// the calendar months they cover (a day's share of its own month).
	rate := -math.Expm1(math.Log1p(-1.0/5) / calendarMonths(period.From, period.To))
	require.InDelta(t, rate, fraction(t, row["expected_cancel_rate"]), 1e-12, "Cal of the five; Eve's cancel was scheduled as the months began")
	require.InDelta(t, rate, fraction(t, row["expected_involuntary_rate"]), 1e-12, "Dee of the five")
	require.EqualValues(t, 30_000_000, whole(t, row["renewals_due"]), "Ann's, Ben's and Fay's renewals at their price")
	require.EqualValues(t, 10_000_000, whole(t, row["scheduled_renewal_loss"]), "Fay's end is scheduled")
	month := 2629800.0
	expected := 0.0
	for _, due := range []time.Duration{5 * day, 12 * day} {
		expected += 10_000_000 * math.Pow(1-rate, due.Seconds()/month) * (1 - rate)
	}
	require.InDelta(t, expected, float64(whole(t, row["expected_renewal_revenue"])), 2, "each renewal kept at the cancel rate to it, paid at one less the involuntary rate")
	require.Equal(t, 20_000_000-whole(t, row["expected_renewal_revenue"]), whole(t, row["expected_renewal_loss"]))

	board, err := iw.alpha.GetDashboard(t.Context())
	require.NoError(t, err)
	answers := overviewAnswers(t, iw.alpha, board.Widgets, "USD")
	require.Equal(t, row["expected_renewal_revenue"], only(t, answers["kpi-expected-renewals"])["expected_renewal_revenue"], "the overview's forecast reads the same")
}
