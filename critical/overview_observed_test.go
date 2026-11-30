//go:build integration

package critical_test

import (
	"fmt"
	"maps"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/authkit/authtest"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/modules/dashboard"
)

// The overview shows what OpenRails observed: a renewal its provider collects
// that nothing recorded is unobserved, never lost, and a forecast without
// observed renewals assumes the churn of the months before; imported
// scheduled cancels are committed; at-risk
// MRR is dunning and card expiry, each subscription once, beside the MRR
// nobody has confirmed; and the members are counted in one state each.
func TestOverviewObserved(t *testing.T) {
	t.Run("OR-J53-S17/a-provider-renewal-nothing-recorded-is-unobserved-never-lost-and-in-no-rate", unobservedRenewals)
	t.Run("OR-J53-S18/a-forecast-whose-only-renewal-history-is-unobserved-assumes-the-involuntary-churn-for-failed-payments", unknownForecast)
	t.Run("OR-J53-S19/imported-cancels-at-period-end-are-committed-until-their-end", importedCommitted)
	t.Run("OR-J53-S20/the-overviews-at-risk-mrr-is-dunning-and-card-expiry-each-subscription-once", atRiskOnce)
	t.Run("OR-J53-S21/unconfirmed-mrr-is-what-no-provider-has-confirmed-and-no-risk", unconfirmedMRR)
	t.Run("OR-J53-S22/members-are-everyone-holding-access-each-in-one-state-each-day", membersByState)
	t.Run("OR-J53-S23/a-start-an-import-did-not-record-is-no-new-customer-and-no-first-month", unknownStartNoNewCustomer)
}

// overviewRisk are the reasons the overview's at-risk tile counts.
var overviewRisk = []string{"past_due", "needs_payment_method", "renewal_declined", "delinquent", "card_expiring"}

// legacyRenewals imports one CCBill member subscribed 200 days ago, paid
// through five days ahead with the sale that opened its cycle, and records
// its renewals due at dues as an earlier release left them: a cycle with no
// attempt and no miss, its provider never read for it.
func legacyRenewals(t *testing.T, dues ...time.Duration) (*importWorld, billing.Subscription, time.Time) {
	t.Helper()
	iw := bootImportWorld(t, "ccbill")
	price := ccbillMemberPrice(t, iw.alpha)
	now := iw.clock.Now().UTC().Truncate(time.Second)
	customer := billing.CustomerID(uuid.New())
	paid := now.Add(5 * 24 * time.Hour)
	sub, sale := legacyCCBillMember(customer, price, "910000000000000701", "0810000000000000701", paid)
	sub.StartedAt = now.Add(-200 * 24 * time.Hour)
	importLegacyCCBill(t, iw.alpha, now)(sub, sale)
	member := onlySubscription(t, iw.alpha, customer)
	table := pgx.Identifier{iw.schema, "rebill_cycles"}.Sanitize()
	for _, due := range dues {
		_, err := iw.pool.Exec(t.Context(), "INSERT INTO "+table+" (merchant_id, subscription_id, customer_id, psp_id, rail, owner, due_at, amount, currency) VALUES ($1, $2, $3, $4, 'ccbill', 'provider', $5, 10000000, 'USD')",
			iw.alpha.MerchantID().UUID(), member.ID.UUID(), customer.UUID(), member.PSPID.UUID(), now.Add(-due))
		require.NoError(t, err)
	}
	return iw, member, now
}

// Two renewals came due 20 and 50 days ago and nothing recorded how they
// ended: both are unobserved, the renewals list says so, and no rate counts
// them, as it would a failure.
func unobservedRenewals(t *testing.T) {
	day := 24 * time.Hour
	iw, member, now := legacyRenewals(t, 20*day, 50*day)
	window := &billing.MetricsRange{From: now.Add(-60 * day).Format(time.RFC3339), To: now.Format(time.RFC3339)}
	require.Equal(t, map[string]int64{"unobserved": 2}, split(t, metricTable(t, iw.alpha, billing.QueryMetricsParams{Measures: []string{"rebills"}, By: []string{"outcome"}, Range: window}), "outcome", "rebills"))
	rates := only(t, metricTable(t, iw.alpha, billing.QueryMetricsParams{Measures: []string{"rebill_rate", "first_try_rebill_approval_rate", "dunning_recovery_rate"}, Range: window}))
	for _, rate := range []string{"rebill_rate", "first_try_rebill_approval_rate", "dunning_recovery_rate"} {
		require.Nil(t, rates[rate], "%s has no observed renewal to count", rate)
	}

	page, err := iw.alpha.ListRenewals(t.Context(), billing.RenewalListParams{SubscriptionID: member.ID})
	require.NoError(t, err)
	require.Len(t, page.Items, 2)
	for _, r := range page.Items {
		require.Equal(t, "unobserved", r.Outcome)
		require.Equal(t, "pending", r.FirstOutcome)
	}
	for outcome, n := range map[string]int{"unobserved": 2, "lost": 0} {
		filtered, err := iw.alpha.ListRenewals(t.Context(), billing.RenewalListParams{Outcome: []string{outcome}})
		require.NoError(t, err)
		require.Len(t, filtered.Items, n, outcome)
	}
}

// The member's only renewal history, in the three months before the next 30
// days, is two unobserved renewals: no rebill rate has a basis, so the
// renewals it expects assume the involuntary churn of those months for
// failed payments, none, and nobody canceled: its renewal is expected in
// full, never unknown nor $0; the overview's forecast reads the same.
func unknownForecast(t *testing.T) {
	day := 24 * time.Hour
	iw, _, _ := legacyRenewals(t, 20*day, 50*day)
	query := billing.QueryMetricsParams{Measures: append([]string{"mrr"}, forecastMeasures...),
		Range: &billing.MetricsRange{Next: "30d"}, Filters: map[string][]string{"currency": {"USD"}}}
	row := only(t, metricTable(t, iw.alpha, query))
	require.EqualValues(t, 10_000_000, whole(t, row["renewals_due"]), "its renewal falls in the 30 days")
	require.EqualValues(t, ccbillMemberMRR, whole(t, row["mrr"]))
	require.InDelta(t, 0, fraction(t, row["expected_cancel_rate"]), 1e-12, "nobody canceled: a known rate")
	require.Nil(t, row["expected_rebill_rate"], "no renewal was observed")
	require.InDelta(t, 0, fraction(t, row["expected_involuntary_rate"]), 1e-12, "nobody was lost to a failed payment: a known rate")
	require.EqualValues(t, 10_000_000, whole(t, row["expected_renewal_revenue"]), "expected in full: known, not unknown")

	board, err := iw.alpha.GetDashboard(t.Context())
	require.NoError(t, err)
	answers := overviewAnswers(t, iw.alpha, board.Widgets, "USD")
	require.EqualValues(t, 10_000_000, whole(t, only(t, answers["kpi-expected-renewals"])["expected_renewal_revenue"]))
}

// Ann's and Ben's imported memberships run to their end ten days ahead,
// canceled: Ann decided five days ago, Ben's decision undated. Cal renews.
// Dan's ended fifty days ago, its decision undated. Committed MRR leaves out
// Ann from her decision and Ben from the import, until they end; Dan's end
// is no decision anyone can date.
func importedCommitted(t *testing.T) {
	day := 24 * time.Hour
	iw := bootImportWorld(t, "ccbill")
	price := ccbillMemberPrice(t, iw.alpha)
	now := iw.clock.Now().UTC().Truncate(time.Second)
	started, end, decided := now.Add(-100*day), now.Add(10*day), now.Add(-5*day)
	ann, ben, cal, dan := billing.CustomerID(uuid.New()), billing.CustomerID(uuid.New()), billing.CustomerID(uuid.New()), billing.CustomerID(uuid.New())
	member := func(customer billing.CustomerID, ref string, paid time.Time, ending *billing.DeclaredEnd) billing.DeclaredSubscription {
		s := billing.DeclaredSubscription{SourceID: "legacy-" + ref, Customer: customer, Price: price, Rail: "ccbill", RailSubscriptionID: ref, StartedAt: started, PaidThrough: &paid, End: ending}
		if ending == nil {
			s.AcceptedSchedule = &billing.DeclaredProviderSchedule{SourceReference: "legacy-" + ref, Amount: 10_000_000, Currency: "USD", IntervalHours: 720, FirstDueAt: paid}
		}
		return s
	}
	lapsed := now.Add(-50 * day)
	res, err := iw.alpha.ImportBilling(t.Context(), billing.DeclaredBilling{AsOf: now, DefaultPSP: billing.PSPRef{Key: "ccbill"},
		Customers: []billing.DeclaredCustomer{{Customer: ann}, {Customer: ben}, {Customer: cal}, {Customer: dan}},
		Subscriptions: []billing.DeclaredSubscription{
			member(ann, "910000000000000801", end, &billing.DeclaredEnd{At: end, Reason: billing.EndUserCanceled, CanceledAt: &decided}),
			member(ben, "910000000000000802", end, &billing.DeclaredEnd{At: end, Reason: billing.EndUserCanceled}),
			member(cal, "910000000000000803", end, nil),
			member(dan, "910000000000000804", lapsed, &billing.DeclaredEnd{At: lapsed, Reason: billing.EndUserCanceled}),
		}})
	require.NoError(t, err)
	require.Len(t, res.Imported, 4, "%v", res.Reasons)
	for _, c := range []billing.CustomerID{ann, ben} {
		sub := onlySubscription(t, iw.alpha, c)
		require.Equal(t, billing.SubscriptionCanceled, sub.Status)
		require.True(t, entitledTo(t, iw.alpha, c, "ccbill:member"), "access runs to its end")
	}

	at := func(when time.Time) map[string]any {
		return only(t, metricTable(t, iw.alpha, billing.QueryMetricsParams{Measures: []string{"mrr", "cmrr"}, Filters: map[string][]string{"currency": {"USD"}},
			Range: &billing.MetricsRange{From: when.Add(-time.Hour).Format(time.RFC3339), To: when.Format(time.RFC3339)}}))
	}
	for _, c := range []struct {
		when      time.Time
		mrr, cmrr int64
		why       string
	}{
		{now.Add(-6 * day), 3, 3, "before Ann's decision nothing was committed to leave"},
		{now.Add(-4 * day), 3, 2, "Ann's cancel is committed from her decision"},
		{now.Add(time.Minute), 3, 1, "Ben's undated cancel is committed from the import"},
	} {
		row := at(c.when)
		require.EqualValues(t, c.mrr*ccbillMemberMRR, whole(t, row["mrr"]), c.why)
		require.EqualValues(t, c.cmrr*ccbillMemberMRR, whole(t, row["cmrr"]), c.why)
	}
	decisions := metricTable(t, iw.alpha, billing.QueryMetricsParams{Measures: []string{"cancellations"},
		Range: &billing.MetricsRange{From: now.Add(-120 * day).Format(time.RFC3339), To: now.Add(time.Hour).Format(time.RFC3339)}})
	require.EqualValues(t, 1, whole(t, only(t, decisions)["cancellations"]), "Ann's decision; Ben's is undated and Dan's has none: neither is counted on the import's day")

	iw.clock.Advance(end.Add(time.Hour).Sub(iw.clock.Now()))
	row := at(iw.clock.Now())
	require.EqualValues(t, ccbillMemberMRR, whole(t, row["mrr"]), "Ann and Ben have ended")
	require.EqualValues(t, ccbillMemberMRR, whole(t, row["cmrr"]), "nothing is left to leave")
}

// Alice's card expires at a month's end before her weekly renewal, and the
// renewal declines: past due with an expiring card. The overview's at-risk
// tile counts her MRR once; by reason it is under each.
func atRiskOnce(t *testing.T) {
	boundary := monthsAgo(1)
	a, p, sub := purchasedMembershipWith(t, 7*24, func(w *world) { w.clock.Advance(boundary.Add(-3 * 24 * time.Hour).Sub(w.clock.Now())) })
	began := a.clock.Now()
	expiry := boundary.Add(-24 * time.Hour)
	status, raw := a.request(t, http.MethodPatch, "/v1/me/payment-methods/"+sub.PaymentMethodID.String(), a.aliceToken,
		billing.UpdatePaymentMethodParams{ExpMonth: ptr(int(expiry.Month())), ExpYear: ptr(expiry.Year())})
	require.Equal(t, http.StatusOK, status, string(raw))
	p.core.SetDecline("4242", "insufficient_funds")
	a.clock.Advance(sub.CurrentPeriodEndsAt.Sub(a.clock.Now()))
	fleet := startFleet(t, a.world)
	runRegistered(t, fleet, "openrails.billing_pass", 2)
	subscriptionState(t, a, sub.ID, "past_due")
	risk := mrrRiskOf(t, a.alpha, sub.ID)
	require.NotNil(t, risk)
	require.ElementsMatch(t, []billing.MRRRiskReason{billing.MRRRiskPastDue, billing.MRRRiskCardExpiring}, risk.Reasons)

	window := riskWindow(began, a.clock.Now().Add(time.Second))
	require.Equal(t, map[string]int64{"USD past_due": weeklyTenMRR, "USD card_expiring": weeklyTenMRR}, atRiskMRR(t, a.alpha, window, "risk_reason"))
	tile := metricTable(t, a.alpha, billing.QueryMetricsParams{Measures: []string{"mrr_at_risk"}, Range: window, Filters: map[string][]string{"risk_reason": overviewRisk}})
	require.EqualValues(t, weeklyTenMRR, whole(t, only(t, tile)["mrr_at_risk"]), "one subscription, counted once")

	board, err := a.alpha.GetDashboard(t.Context())
	require.NoError(t, err)
	for _, w := range board.Widgets {
		if w.ID == "kpi-at-risk" {
			require.ElementsMatch(t, overviewRisk, w.Query.Filters["risk_reason"], "dunning, legacy renewal declines and card expiry; unverified is unconfirmed MRR's")
			// Opened large it draws its MRR apart by reason, each day.
			require.NotNil(t, w.Chart, "the at-risk tile charts its reasons")
			require.Equal(t, []string{"risk_reason"}, w.Chart.By)
			filters := maps.Clone(w.Chart.Filters)
			filters["currency"] = []string{"USD"}
			days := metricTable(t, a.alpha, billing.QueryMetricsParams{Measures: w.Chart.Measures, By: append([]string{"time"}, w.Chart.By...), Grain: "day",
				Filters: filters, Range: window})
			last := map[string]int64{}
			latest := ""
			for _, row := range days {
				if day := fmt.Sprint(row["time"]); day > latest {
					latest, last = day, map[string]int64{}
				}
				if fmt.Sprint(row["time"]) == latest {
					if n := whole(t, row["mrr_at_risk"]); n != 0 {
						last[fmt.Sprint(row["risk_reason"])] = n
					}
				}
			}
			require.Equal(t, map[string]int64{"past_due": weeklyTenMRR, "card_expiring": weeklyTenMRR}, last, "her MRR under each reason on the last day")
			return
		}
	}
	t.Fatal("the overview has no at-risk tile")
}

// Two CCBill members imported paid through five days ahead: Xia's sale opened
// her cycle, Yan's book claims a paid-through no sale covers. Yan's MRR is
// unconfirmed, not at risk; Xia's is neither.
func unconfirmedMRR(t *testing.T) {
	iw := bootImportWorld(t, "ccbill")
	price := ccbillMemberPrice(t, iw.alpha)
	now := iw.clock.Now().UTC().Truncate(time.Second)
	paid := now.Add(5 * 24 * time.Hour)
	xia, yan := billing.CustomerID(uuid.New()), billing.CustomerID(uuid.New())
	importLegacyCCBill(t, iw.alpha, now)(legacyCCBillMember(xia, price, "910000000000000901", "0810000000000000901", paid))
	claimed, _ := legacyCCBillMember(yan, price, "910000000000000902", "", paid)
	res, err := iw.alpha.ImportBilling(t.Context(), billing.DeclaredBilling{AsOf: now, DefaultPSP: billing.PSPRef{Key: "ccbill"},
		Customers: []billing.DeclaredCustomer{{Customer: yan}}, Subscriptions: []billing.DeclaredSubscription{claimed}})
	require.NoError(t, err)
	require.Equal(t, []string{claimed.SourceID}, res.Imported, "%v", res.Reasons)
	require.Equal(t, billing.SubscriptionActive, onlySubscription(t, iw.alpha, xia).Status)
	require.Equal(t, billing.SubscriptionUnverified, onlySubscription(t, iw.alpha, yan).Status)

	window := &billing.MetricsRange{From: now.Add(-time.Hour).Format(time.RFC3339), To: now.Add(time.Minute).Format(time.RFC3339)}
	usd := map[string][]string{"currency": {"USD"}}
	row := only(t, metricTable(t, iw.alpha, billing.QueryMetricsParams{Measures: []string{"unconfirmed_mrr", "mrr"}, Range: window, Filters: usd}))
	require.EqualValues(t, 2*ccbillMemberMRR, whole(t, row["mrr"]))
	require.EqualValues(t, ccbillMemberMRR, whole(t, row["unconfirmed_mrr"]), "Yan's, until CCBill confirms it: %v", statusHistory(t, iw.world, onlySubscription(t, iw.alpha, yan).ID))
	tile := metricTable(t, iw.alpha, billing.QueryMetricsParams{Measures: []string{"mrr_at_risk"}, Range: window, Filters: map[string][]string{"currency": {"USD"}, "risk_reason": overviewRisk}})
	require.Zero(t, whole(t, only(t, tile)["mrr_at_risk"]), "unconfirmed is no risk")
	members := split(t, metricTable(t, iw.alpha, billing.QueryMetricsParams{Measures: []string{"members"}, By: []string{"member_state"}, Range: window}), "member_state", "members")
	require.Equal(t, int64(1), members["unknown"], "Yan is a member whose provider has not confirmed her")
}

// A weekly plan, from three days before a month's end. Alice, Bob, Carol and
// Dave subscribe; Carol cancels at her period's end and Dave's card expires
// at the month's end. A week on, Alice renews, Bob renews and cancels, Dave's
// renewal declines; Carol comes back on another plan, Frank subscribes and
// Erin is comped. Each is a member in one state, the states add up to the
// members on every day, and the overview leads its Members section with them.
func membersByState(t *testing.T) {
	day := 24 * time.Hour
	boundary := monthsAgo(1)
	start := boundary.Add(-3 * day).Add(6 * time.Hour)
	a, p := newPaymentWorld(t, func(w *world) { w.clock.Advance(start.Sub(w.clock.Now())) })
	weekly := billing.CreatePriceParams{UnitAmount: 10_000_000, Currency: "USD", BillingIntervalHours: ptr(168), AccessDurationHours: ptr(168)}
	plan, other := mrrPlan(t, a.alpha, "members-weekly", weekly), mrrPlan(t, a.alpha, "members-other", weekly)
	user := func() string { return signIn(t, a.auth, authtest.NewUser(t, a.auth)).AccessToken }
	carolToken, daveToken, frankToken := user(), user(), user()
	cancel := func(token string, sub *billing.Subscription) {
		t.Helper()
		status, raw := a.request(t, http.MethodPost, "/v1/me/subscriptions/"+sub.ID.String()+"/cancel", token, map[string]any{"reason": "stops renewing"})
		require.Equal(t, http.StatusOK, status, string(raw))
	}
	alice := buyCard(t, a, p, a.aliceToken, plan, "members-alice", "4242")
	bob := buyCard(t, a, p, a.bobToken, plan, "members-bob", "4343")
	carol := buyCard(t, a, p, carolToken, plan, "members-carol", "4444")
	dave := buyCard(t, a, p, daveToken, plan, "members-dave", "4545")
	a.clock.Advance(time.Hour)
	cancel(carolToken, carol)
	expiry := boundary.Add(-day)
	status, raw := a.request(t, http.MethodPatch, "/v1/me/payment-methods/"+dave.PaymentMethodID.String(), daveToken,
		billing.UpdatePaymentMethodParams{ExpMonth: ptr(int(expiry.Month())), ExpYear: ptr(expiry.Year())})
	require.Equal(t, http.StatusOK, status, string(raw))

	p.core.SetDecline("4545", "insufficient_funds")
	due := *alice.CurrentPeriodEndsAt
	a.clock.Advance(due.Sub(a.clock.Now()))
	fleet := startFleet(t, a.world)
	runRegistered(t, fleet, "openrails.billing_pass", 2)
	for _, sub := range []*billing.Subscription{alice, bob} {
		require.Eventually(t, func() bool {
			renewed, err := a.alpha.GetSubscription(t.Context(), sub.ID)
			return err == nil && renewed.CurrentPeriodStartsAt != nil && renewed.CurrentPeriodStartsAt.Equal(due)
		}, 20*time.Second, 20*time.Millisecond, "the renewal settles")
	}
	subscriptionState(t, a, dave.ID, "past_due")
	a.clock.Advance(time.Hour)
	cancel(a.bobToken, bob)
	a.clock.Advance(time.Hour)
	back := buyCard(t, a, p, carolToken, other, "members-carol-back", "4646")
	frank := buyCard(t, a, p, frankToken, plan, "members-frank", "4747")
	erin := billing.CustomerID(uuid.New())
	_, err := a.alpha.CreateProductAccess(t.Context(), "members-erin", []billing.CreateProductAccessParams{{CustomerID: erin, ProductID: frank.ProductID, Hours: ptr(30 * 24), Reason: billing.GrantReasonComp}})
	require.NoError(t, err)
	require.NotEqual(t, carol.ID, back.ID)
	a.clock.Advance(time.Hour)

	now := &billing.MetricsRange{Last: "1d"}
	want := map[string]int64{"at_risk": 1, "leaving": 1, "stable": 1, "new": 2, "no_subscription": 1}
	byState := func(rows []map[string]any) map[string]int64 {
		out := map[string]int64{}
		for state, n := range split(t, rows, "member_state", "members") {
			if n != 0 {
				out[state] = n
			}
		}
		return out
	}
	require.Equal(t, want, byState(metricTable(t, a.alpha, billing.QueryMetricsParams{Measures: []string{"members"}, By: []string{"member_state"}, Range: now})),
		"Dave in dunning, Bob leaving, Alice stable, Carol back and Frank new, Erin comped")
	require.EqualValues(t, 6, whole(t, only(t, metricTable(t, a.alpha, billing.QueryMetricsParams{Measures: []string{"members"}, Range: now}))["members"]), "the states add up")

	// Each day as it stood: the morning after they subscribed, Carol was
	// leaving and Dave's card was expiring before his renewal.
	days := metricTable(t, a.alpha, billing.QueryMetricsParams{Measures: []string{"members"}, By: []string{"time", "member_state"}, Grain: "day",
		Range: &billing.MetricsRange{From: start.Format(time.DateOnly), To: a.clock.Now().Format(time.DateOnly)}})
	daily := map[string]map[string]int64{}
	for _, row := range days {
		bucket := fmt.Sprint(row["time"])
		if daily[bucket] == nil {
			daily[bucket] = map[string]int64{}
		}
		if n := whole(t, row["members"]); n != 0 {
			daily[bucket][fmt.Sprint(row["member_state"])] = n
		}
	}
	morning := start.Truncate(day).Add(day).Format(time.RFC3339)
	require.Equal(t, map[string]int64{"new": 2, "leaving": 1, "at_risk": 1}, daily[morning], "the day after they subscribed")
	require.Empty(t, daily[start.Truncate(day).Format(time.RFC3339)], "nobody held access as the first day began")

	// The overview leads with the owner's tiles in his order, then Members
	// (the breakdown, today's and each day's), then Revenue. Over its range,
	// the last 30 days, all but Erin are new customers and Carol came back.
	board, err := a.alpha.GetDashboard(t.Context())
	require.NoError(t, err)
	var sections, ids []string
	for _, w := range board.Widgets {
		ids = append(ids, w.ID)
		if w.Viz == dashboard.Heading {
			sections = append(sections, w.Title)
		}
	}
	require.Equal(t, []string{"kpi-expected-renewals", "kpi-mrr", "kpi-members", "kpi-new-customers", "kpi-reactivated-customers",
		"kpi-voluntary-churn", "kpi-involuntary-churn", "kpi-nrr", "kpi-at-risk", "kpi-members-at-risk"}, ids[:10])
	require.NotContains(t, ids, "kpi-unconfirmed-mrr", "unconfirmed MRR is added, not a default")
	require.Equal(t, []string{"Members", "Revenue", "Retention"}, sections[:3])
	// Revenue is the churn already scheduled; Retention the cohorts and NRR.
	require.Equal(t, []string{"scheduled-mrr"}, sectionWidgets(board, "Revenue"))
	require.Equal(t, []string{"cohort-retention", "revenue-retention"}, sectionWidgets(board, "Retention"))
	for _, w := range board.Widgets {
		if w.ID == "revenue-retention" {
			require.Equal(t, []string{"nrr"}, w.Query.Measures, "net revenue retention alone")
		}
	}
	require.NotContains(t, ids, "kpi-subscribers", "Members replaces the subscribers tile")
	answers := overviewAnswers(t, a.alpha, board.Widgets, "USD")
	require.EqualValues(t, 6, whole(t, only(t, answers["kpi-members"])["members"]), "the states' sum")
	require.NotContains(t, ids, "members-by-state", "Members now is the total; no tile repeats it")
	require.Equal(t, want, byState(answers["members-today"]))
	require.EqualValues(t, 1, whole(t, only(t, answers["kpi-members-at-risk"])["members"]), "Dave")
	require.EqualValues(t, 5, whole(t, only(t, answers["kpi-new-customers"])["subscriber_movements"]), "Alice, Bob, Carol, Dave and Frank")
	require.EqualValues(t, 1, whole(t, only(t, answers["kpi-reactivated-customers"])["subscriber_movements"]), "Carol")
	for _, id := range []string{"kpi-at-risk", "kpi-voluntary-churn", "kpi-involuntary-churn", "kpi-nrr", "members-by-day", "customers-gained-by-day", "scheduled-mrr"} {
		require.Contains(t, answers, id)
	}
}

// sectionWidgets are the ids of the widgets under the board's section titled
// title, in order.
func sectionWidgets(board *billing.Dashboard, title string) []string {
	var ids []string
	in := false
	for _, w := range board.Widgets {
		if w.Viz == dashboard.Heading {
			in = w.Title == title
			continue
		}
		if in {
			ids = append(ids, w.ID)
		}
	}
	return ids
}

// Quinn's legacy membership records no start: its earliest evidence is the
// sale two hours ago. Her MRR opens there, so she is no new customer in the
// last 24 hours, and her first month cannot be told.
func unknownStartNoNewCustomer(t *testing.T) {
	iw := bootImportWorld(t, "ccbill")
	price := ccbillMemberPrice(t, iw.alpha)
	now := iw.clock.Now().UTC().Truncate(time.Second)
	quinn := billing.CustomerID(uuid.New())
	// Its paid cycle and its sale both began two hours ago.
	sub, sale := legacyCCBillMember(quinn, price, "910000000000000951", "0810000000000000951", now.Add(718*time.Hour))
	sub.StartedAt = time.Time{}
	importLegacyCCBill(t, iw.alpha, now)(sub, sale)

	day := &billing.MetricsRange{Last: "24h"}
	gained := split(t, metricTable(t, iw.alpha, billing.QueryMetricsParams{Measures: []string{"subscriber_movements"}, By: []string{"movement"}, Range: day}), "movement", "subscriber_movements")
	require.EqualValues(t, 1, gained["opening"], "her MRR opens at its earliest evidence, the sale")
	require.Zero(t, gained["new"], "a start no source recorded is no new customer")
	members := split(t, metricTable(t, iw.alpha, billing.QueryMetricsParams{Measures: []string{"members"}, By: []string{"member_state"}, Range: &billing.MetricsRange{Last: "1d"}}), "member_state", "members")
	require.EqualValues(t, 1, members["unknown"], "her first month cannot be told")
	require.Zero(t, members["new"])
}

// statusHistory is a subscription's recorded status changes, to say what a
// failed reading read.
func statusHistory(t *testing.T, w *world, sub billing.SubscriptionID) []string {
	t.Helper()
	rows, err := w.pool.Query(t.Context(), "SELECT COALESCE(from_status, ''), to_status, occurred_at FROM "+pgx.Identifier{w.schema, "subscription_status_transitions"}.Sanitize()+
		" WHERE merchant_id = $1 AND subscription_id = $2 ORDER BY occurred_at, id", w.alpha.MerchantID().UUID(), sub.UUID())
	require.NoError(t, err)
	defer rows.Close()
	var out []string
	for rows.Next() {
		var from, to string
		var at time.Time
		require.NoError(t, rows.Scan(&from, &to, &at))
		out = append(out, fmt.Sprintf("%s>%s@%s", from, to, at.UTC().Format(time.RFC3339Nano)))
	}
	return append(out, "now "+w.clock.Now().UTC().Format(time.RFC3339Nano))
}
