//go:build integration

package critical_test

import (
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/nmimock"
)

// reportedBook declares a weekly NMI member from m.start, paid through paid
// (and ended at end, of unknown reason, when end is set), with the attempts
// legacy logged and the charges it knew by NMI id.
func (c *claimWorld) reportedBook(m claimed, paid time.Time, end *time.Time, logged []billing.DeclaredReportedAttempt, refs ...billing.DeclaredTransactionRef) billing.DeclaredBilling {
	sub := billing.DeclaredSubscription{SourceID: "legacy-" + m.schedule, Customer: m.customer, Price: c.price, Rail: "nmi", RailSubscriptionID: m.schedule,
		StartedAt: m.start, PaidThrough: &paid, AcceptedSchedule: c.weekly(m)}
	if end != nil {
		sub.End, sub.AcceptedSchedule = &billing.DeclaredEnd{At: *end, Reason: billing.EndUnknown}, nil
	}
	return billing.DeclaredBilling{AsOf: c.now, DefaultPSP: billing.PSPRef{Key: "nmi"}, Customers: []billing.DeclaredCustomer{{Customer: m.customer}},
		Subscriptions: []billing.DeclaredSubscription{sub}, ReportedAttempts: logged, TransactionRefs: refs}
}

// renewal is a renewal attempt legacy logged against m's schedule, with NMI's
// id when it kept one.
func renewal(m claimed, key, id string, approved bool, at time.Time) billing.DeclaredReportedAttempt {
	outcome := billing.AttemptDeclined
	if approved {
		outcome = billing.AttemptApproved
	}
	return billing.DeclaredReportedAttempt{SourceID: "log-" + key, Customer: m.customer, Kind: billing.ReportedRenewal, RailSubscriptionID: m.schedule,
		TransactionID: id, Outcome: outcome, At: at}
}

// knownByID is a charge legacy knew by NMI id, read from NMI for its money.
func knownByID(m claimed, id string) billing.DeclaredTransactionRef {
	return billing.DeclaredTransactionRef{SourceID: "ref-" + id, Customer: m.customer, TransactionID: id, RailSubscriptionID: m.schedule}
}

// rebillsBy is each (evidence, outcome) pair's rebill count over [from, to).
func (c *claimWorld) rebillsBy(t *testing.T, from, to time.Time) map[[2]string]int64 {
	t.Helper()
	res, err := c.a.alpha.QueryMetrics(t.Context(), billing.QueryMetricsParams{Measures: []string{"rebills"}, By: []string{"evidence", "outcome"},
		Range: &billing.MetricsRange{From: from.Format(time.RFC3339), To: to.Format(time.RFC3339)}, Filters: map[string][]string{"currency": {"USD"}}})
	require.NoError(t, err)
	out := map[[2]string]int64{}
	for _, row := range res.Rows {
		cells := map[string]any{}
		for i, col := range res.Columns {
			cells[col.Name] = row[i]
		}
		evidence, _ := cells["evidence"].(string)
		outcome, _ := cells["outcome"].(string)
		if n := whole(t, cells["rebills"]); n != 0 {
			out[[2]string{evidence, outcome}] = n
		}
	}
	return out
}

// metricCells is one total row of the measures over rng.
func (c *claimWorld) metricCells(t *testing.T, rng *billing.MetricsRange, measures ...string) map[string]any {
	t.Helper()
	res, err := c.a.alpha.QueryMetrics(t.Context(), billing.QueryMetricsParams{Measures: measures, Range: rng, Filters: map[string][]string{"currency": {"USD"}}})
	require.NoError(t, err)
	require.Len(t, res.Rows, 1)
	cells := map[string]any{}
	for i, col := range res.Columns {
		cells[col.Name] = res.Rows[0][i]
	}
	return cells
}

func TestReportedAttempts(t *testing.T) {
	// A weekly member since four months ago: renewals due at start + 7k days.
	due := func(m claimed, k int) time.Time { return m.start.Add(time.Duration(7*k) * claimDay) }

	t.Run("OR-J57-S01/outcomes-a-book-reported-decide-its-renewals-with-no-provider-read-and-never-reach-the-ledger", func(t *testing.T) {
		c := newClaimWorld(t)
		m := c.schedule(t, c.now.Add(-120*claimDay), c.now.Add(3*claimDay))
		h := time.Hour
		// Approved; recovered after a decline; lost after two; approved.
		book := c.reportedBook(m, c.now.Add(3*claimDay), nil, []billing.DeclaredReportedAttempt{
			renewal(m, "1", "7100001", true, due(m, 5).Add(h)),
			renewal(m, "2", "7100002", false, due(m, 6).Add(h)), renewal(m, "3", "7100003", true, due(m, 6).Add(2*claimDay)),
			renewal(m, "4", "7100004", false, due(m, 7).Add(h)), renewal(m, "5", "7100005", false, due(m, 7).Add(3*claimDay)),
			renewal(m, "6", "7100006", true, due(m, 8).Add(h))})
		res := c.importBook(t, book)
		require.Empty(t, res.Blocked, "%v", res.Reasons)
		require.Equal(t, billing.ReportedAttemptCounts{Placed: 6}, res.ReportedAttempts)

		from, to := c.now.Add(-90*claimDay), c.now
		require.Equal(t, map[[2]string]int64{{"host_reported", "approved"}: 2, {"host_reported", "recovered"}: 1, {"host_reported", "lost"}: 1},
			c.rebillsBy(t, from, to), "each renewal's outcome is what legacy logged, marked as legacy's")
		rates := c.metricCells(t, &billing.MetricsRange{From: from.Format(time.RFC3339), To: to.Format(time.RFC3339)},
			"rebill_rate", "first_try_rebill_approval_rate", "dunning_recovery_rate")
		require.InDelta(t, 0.75, fraction(t, rates["rebill_rate"]), 1e-12)
		require.InDelta(t, 0.5, fraction(t, rates["first_try_rebill_approval_rate"]), 1e-12)
		require.InDelta(t, 0.5, fraction(t, rates["dunning_recovery_rate"]), 1e-12)
		forecast := c.metricCells(t, &billing.MetricsRange{Next: "30d"}, "expected_rebill_rate", "expected_renewal_revenue", "renewals_due", "undated_renewals")
		require.InDelta(t, 0.75, fraction(t, forecast["expected_rebill_rate"]), 1e-12, "the expected rate rests on legacy's outcomes")
		// NMI has not been read: the schedule's next charge is unknown, so
		// the renewal is undated, counted from its MRR rather than at
		// legacy's paid-through.
		require.Zero(t, whole(t, forecast["renewals_due"]))
		require.EqualValues(t, 1, whole(t, forecast["undated_renewals"]))
		require.Positive(t, whole(t, forecast["expected_renewal_revenue"]), "known from its MRR at the reported rate")
		// The forecast says what it rests on: the console's "from legacy records".
		res2, err := c.a.alpha.QueryMetrics(t.Context(), billing.QueryMetricsParams{Measures: []string{"expected_renewal_revenue", "expected_rebill_rate", "renewals_due"},
			Range: &billing.MetricsRange{Next: "30d"}, Filters: map[string][]string{"currency": {"USD"}}})
		require.NoError(t, err)
		for _, col := range res2.Columns {
			switch col.Name {
			case "expected_renewal_revenue", "expected_rebill_rate":
				require.Equal(t, &billing.MetricsReported{Renewals: 4, All: 4}, col.Reported, "%s rests on legacy's renewals", col.Name)
			default:
				require.Nil(t, col.Reported, col.Name)
			}
		}

		// Outcomes only: no payment, attempt a PSP answered or ledger entry.
		require.Zero(t, c.count(t, "payments", "true"))
		require.Zero(t, c.count(t, "payment_attempts", "true"))
		require.Zero(t, c.count(t, "ledger_transfers", "true"))
		require.Equal(t, 6, c.count(t, "reported_attempts", "true"))

		// The same book again places nothing twice.
		c.importBook(t, book)
		require.Equal(t, 6, c.count(t, "reported_attempts", "true"))
		require.Equal(t, 4, c.count(t, "rebill_cycles", "true"))
	})

	t.Run("OR-J57-S02/nmis-record-of-a-reported-charge-confirms-it-or-corrects-it-and-wins", func(t *testing.T) {
		c := newClaimWorld(t)
		m := c.schedule(t, c.now.Add(-120*claimDay), c.now.Add(3*claimDay))
		h := time.Hour
		confirmed := c.p.core.AddScheduleSale(m.schedule, due(m, 5).Add(h))
		// Legacy logged this one approved; NMI declined it.
		declined := c.p.core.AddSale(nmimock.Sale{Vault: m.vault, OrderID: "legacy-" + m.vault, ScheduleID: m.schedule, Amount: "10.00",
			Declined: "200", At: due(m, 6).Add(h)})
		res := c.importBook(t, c.reportedBook(m, c.now.Add(3*claimDay), nil, []billing.DeclaredReportedAttempt{
			renewal(m, "1", confirmed.TransactionID, true, due(m, 5).Add(h)), renewal(m, "2", declined.TransactionID, true, due(m, 6).Add(h))},
			knownByID(m, confirmed.TransactionID), knownByID(m, declined.TransactionID)))
		require.Empty(t, res.Blocked, "%v", res.Reasons)
		from, to := c.now.Add(-90*claimDay), c.now
		require.Equal(t, map[[2]string]int64{{"host_reported", "approved"}: 2}, c.rebillsBy(t, from, to))

		fleet := quietFleet(t, c.a.world)
		require.Eventually(t, func() bool { return c.count(t, "reported_attempts", "true") == 0 }, 30*time.Second, 50*time.Millisecond,
			"NMI's record of each id replaces what legacy reported")
		catchUpsSettled(t, fleet)
		require.Equal(t, 1, c.count(t, "payment_attempts", "transaction_id = $2 AND outcome = 'approved' AND observed_via = 'pull' AND cycle_id IS NOT NULL", confirmed.TransactionID))
		require.Equal(t, 1, c.count(t, "payment_attempts", "transaction_id = $2 AND outcome = 'declined' AND cycle_id IS NOT NULL", declined.TransactionID))
		require.Zero(t, c.count(t, "reconciliation_findings", "finding_type = 'life.import.reported_attempt_corrected' AND subject_key = $2", "transaction:"+confirmed.TransactionID),
			"a confirmed report raises nothing")
		require.Equal(t, 1, c.count(t, "reconciliation_findings", "finding_type = 'life.import.reported_attempt_corrected' AND subject_key = $2", "transaction:"+declined.TransactionID),
			"a contradicted one is kept beside NMI's answer")
		require.Equal(t, map[[2]string]int64{{"provider", "approved"}: 1, {"provider", "lost"}: 1}, c.rebillsBy(t, from, to), "NMI's record wins")
		res2, err := c.a.alpha.QueryMetrics(t.Context(), billing.QueryMetricsParams{Measures: []string{"expected_rebill_rate"},
			Range: &billing.MetricsRange{Next: "30d"}, Filters: map[string][]string{"currency": {"USD"}}})
		require.NoError(t, err)
		require.Nil(t, res2.Columns[0].Reported, "once confirmed, nothing rests on legacy's word")
	})

	t.Run("OR-J57-S03/an-unknown-ends-reason-stays-unknown-whatever-declines-legacy-reported", func(t *testing.T) {
		c := newClaimWorld(t)
		m := c.schedule(t, c.now.Add(-120*claimDay), c.now.Add(3*claimDay))
		h := time.Hour
		end := due(m, 7)
		// Legacy kept no id for its own vault rebills.
		res := c.importBook(t, c.reportedBook(m, end, &end, []billing.DeclaredReportedAttempt{
			renewal(m, "1", "7200001", true, due(m, 5).Add(h)), renewal(m, "2", "7200002", true, due(m, 6).Add(h)),
			renewal(m, "3", "", false, end.Add(h)), renewal(m, "4", "", false, end.Add(3*claimDay))}))
		require.Empty(t, res.Blocked, "%v", res.Reasons)
		require.Equal(t, 4, res.ReportedAttempts.Placed)
		ended := onlySubscription(t, c.a.alpha, m.customer)
		require.NotNil(t, ended.CancelType)
		require.Equal(t, "unknown", *ended.CancelType, "declines legacy reported, unconfirmed by NMI, give no reason: it stays unknown")
		require.Zero(t, c.count(t, "subscriptions", "cancel_feedback LIKE '%legacy records%'"), "nothing is recovered from legacy's word")
		require.Equal(t, "unknown", c.churnCause(t, m.customer), "its churn is not involuntary on legacy's word")
		require.Zero(t, c.count(t, "payments", "true"))
	})

	t.Run("OR-J57-S04/id-less-declines-legacy-logged-count-in-the-rebill-rate-and-checkout-declines-do-not", func(t *testing.T) {
		c := newClaimWorld(t)
		m := c.schedule(t, c.now.Add(-120*claimDay), c.now.Add(3*claimDay))
		h := time.Hour
		// Legacy kept NMI's id for approvals only; its vault rebill declines
		// name the schedule or nothing, and a declined checkout came first.
		unnamed := renewal(m, "6", "", false, due(m, 7).Add(3*claimDay))
		unnamed.RailSubscriptionID = ""
		checkout := billing.DeclaredReportedAttempt{SourceID: "log-checkout", Customer: m.customer, Kind: billing.ReportedCheckout,
			Outcome: billing.AttemptDeclined, At: m.start.Add(-claimDay)}
		res := c.importBook(t, c.reportedBook(m, c.now.Add(3*claimDay), nil, []billing.DeclaredReportedAttempt{
			checkout,
			renewal(m, "1", "7300001", true, due(m, 5).Add(h)),
			renewal(m, "2", "", false, due(m, 6).Add(h)), renewal(m, "3", "7300003", true, due(m, 6).Add(2*claimDay)),
			renewal(m, "4", "", false, due(m, 7).Add(h)), unnamed,
			renewal(m, "7", "7300007", true, due(m, 8).Add(h))}))
		require.Empty(t, res.Blocked, "%v", res.Reasons)
		require.Equal(t, billing.ReportedAttemptCounts{Placed: 6, Checkouts: 1}, res.ReportedAttempts)
		from, to := c.now.Add(-90*claimDay), c.now
		require.Equal(t, map[[2]string]int64{{"host_reported", "approved"}: 2, {"host_reported", "recovered"}: 1, {"host_reported", "lost"}: 1},
			c.rebillsBy(t, from, to), "the declines legacy kept no id for decide their renewals")
		rates := c.metricCells(t, &billing.MetricsRange{From: from.Format(time.RFC3339), To: to.Format(time.RFC3339)}, "rebill_rate", "dunning_recovery_rate")
		require.InDelta(t, 0.75, fraction(t, rates["rebill_rate"]), 1e-12, "not the 100% the approvals alone would give")
		require.InDelta(t, 0.5, fraction(t, rates["dunning_recovery_rate"]), 1e-12)
		require.Equal(t, 1, c.count(t, "reported_attempts", "kind = 'checkout' AND cycle_id IS NULL"), "the declined checkout is kept, on no renewal")
		require.Zero(t, c.count(t, "payments", "true"))
	})

	t.Run("OR-J57-S05/a-provider-read-of-a-renewal-replaces-the-id-less-attempts-legacy-logged-on-it", func(t *testing.T) {
		c := newClaimWorld(t)
		paid := c.now.Add(-2 * claimDay)
		m := c.schedule(t, paid.Add(-63*claimDay), paid.Add(7*claimDay))
		// NMI collected the renewal due at paid; legacy logged its own retry
		// as declined, keeping no id.
		c.p.core.AddScheduleSale(m.schedule, paid.Add(-7*claimDay))
		renewed := c.p.core.AddScheduleSale(m.schedule, paid.Add(time.Hour))
		res := c.importBook(t, c.reportedBook(m, paid, nil, []billing.DeclaredReportedAttempt{
			renewal(m, "1", "", false, paid.Add(30*time.Minute)), renewal(m, "2", "", false, paid.Add(claimDay))}))
		require.Empty(t, res.Blocked, "%v", res.Reasons)
		require.Equal(t, 2, res.ReportedAttempts.Placed)
		from, to := paid.Add(-claimDay), c.now.Add(claimDay)
		require.Equal(t, map[[2]string]int64{{"host_reported", "open"}: 1}, c.rebillsBy(t, from, to), "legacy's declines, still in dunning")

		fleet := quietFleet(t, c.a.world)
		catchUpsSettled(t, fleet)
		require.Eventually(t, func() bool {
			return c.count(t, "payment_attempts", "transaction_id = $2 AND cycle_id IS NOT NULL", renewed.TransactionID) == 1
		}, 30*time.Second, 50*time.Millisecond, "NMI's read records its charge on the renewal")
		require.Eventually(t, func() bool { return c.count(t, "reported_attempts", "true") == 0 }, 20*time.Second, 50*time.Millisecond,
			"and replaces what legacy logged of it without an id")
		require.Equal(t, map[[2]string]int64{{"provider", "approved"}: 1}, c.rebillsBy(t, from, to), "the provider's record of the cycle wins")
	})

	t.Run("OR-J57-S06/an-unpriced-earlier-subscriptions-reported-runs-move-the-rebill-rate-and-add-no-revenue-or-mrr", func(t *testing.T) {
		c := newClaimWorld(t)
		book, m := c.unpricedReportedBook(t)
		start := m.start
		at := func(key string, approved bool, when time.Time) billing.DeclaredReportedAttempt {
			r := renewal(m, key, "", approved, when)
			r.Currency = "USD"
			return r
		}
		h := time.Hour
		book.ReportedAttempts = []billing.DeclaredReportedAttempt{
			at("signup", true, start.Add(h)),
			at("1", true, start.Add(30*claimDay)),
			at("2", false, start.Add(60*claimDay)), at("3", true, start.Add(62*claimDay)),
			at("4", false, start.Add(90*claimDay)), at("5", false, start.Add(93*claimDay)),
		}
		res := c.importBook(t, book)
		require.Empty(t, res.Blocked, "%v", res.Reasons)
		require.Equal(t, billing.ReportedAttemptCounts{Placed: 5, Unplaced: 1}, res.ReportedAttempts, "the signup is no renewal")
		require.Equal(t, 3, c.count(t, "rebill_cycles", "amount IS NULL"), "three runs, each a cycle of its own evidence, with no terms")

		require.Equal(t, map[[2]string]int64{{"host_reported", "approved"}: 1, {"host_reported", "recovered"}: 1, {"host_reported", "lost"}: 1},
			c.rebillsBy(t, start, c.now))
		rates := c.metricCells(t, &billing.MetricsRange{From: start.Format(time.RFC3339), To: c.now.Format(time.RFC3339)}, "rebill_rate")
		require.InDelta(t, 2.0/3, fraction(t, rates["rebill_rate"]), 1e-12)
		require.Zero(t, c.count(t, "mrr_movements", "true"), "no MRR: nothing says what it billed")
		require.Zero(t, c.count(t, "payments", "true"))
		require.Zero(t, c.count(t, "ledger_transfers", "true"))
	})

	t.Run("OR-J57-S07/a-declared-charge-of-an-unpriced-renewal-names-its-currency-beside-the-attempts-legacy-logged", func(t *testing.T) {
		c := newClaimWorld(t)
		book, m := c.unpricedReportedBook(t)
		approvedAt := m.start.Add(30 * claimDay)
		const id = "90012302"
		// The book declares the approval as a charge and as a logged attempt.
		book.Transactions = []billing.DeclaredTransaction{{RailSubscriptionID: m.schedule, TransactionID: id, Type: "sale",
			Success: true, Amount: 10_000_000, Currency: "USD", OccurredAt: approvedAt}}
		decline := renewal(m, "decline", "", false, approvedAt.Add(-claimDay))
		decline.Currency = "USD"
		approval := renewal(m, "approval", id, true, approvedAt)
		approval.Currency = "USD"
		book.ReportedAttempts = []billing.DeclaredReportedAttempt{decline, approval}

		res := c.importBook(t, book)
		require.Empty(t, res.Blocked, "%v", res.Reasons)
		require.Equal(t, billing.ReportedAttemptCounts{Placed: 2}, res.ReportedAttempts, "the charge counts once, in its currency")
		require.Equal(t, map[[2]string]int64{{"host_reported", "recovered"}: 1}, c.rebillsBy(t, m.start, c.now))
		require.Zero(t, c.count(t, "payments", "true"))
		require.Zero(t, c.count(t, "ledger_transfers", "true"))
	})
	t.Run("OR-J57-S08/a-renewal-legacy-reported-declined-is-at-risk-until-an-approval-or-a-provider-read-settles-it", func(t *testing.T) {
		c := newClaimWorld(t)
		// Two weekly members whose renewal is due within the hour; legacy
		// tried each a little early and logged a decline.
		paid := c.now.Add(time.Hour)
		declined := c.now.Add(-time.Hour)
		a := c.schedule(t, paid.Add(-56*claimDay), paid)
		b := c.schedule(t, paid.Add(-56*claimDay), paid)
		// NMI's record of a's attempt: it was approved.
		sale := c.p.core.AddScheduleSale(a.schedule, declined)
		res := c.importBook(t, c.reportedBook(a, paid, nil, []billing.DeclaredReportedAttempt{renewal(a, "a", sale.TransactionID, false, declined)}, knownByID(a, sale.TransactionID)))
		require.Empty(t, res.Blocked, "%v", res.Reasons)
		bLogs := []billing.DeclaredReportedAttempt{renewal(b, "b", "", false, declined)}
		res = c.importBook(t, c.reportedBook(b, paid, nil, bLogs))
		require.Empty(t, res.Blocked, "%v", res.Reasons)

		now := &billing.MetricsRange{From: c.now.Add(-claimDay).Format(time.RFC3339), To: c.now.Format(time.RFC3339)}
		atRisk := func() (int64, *billing.MetricsReported) {
			// Read at the clock's instant: state, and a key of its own.
			at := c.a.clock.Now()
			rng := &billing.MetricsRange{From: at.Add(-claimDay).Format(time.RFC3339), To: at.Format(time.RFC3339)}
			res, err := c.a.alpha.QueryMetrics(t.Context(), billing.QueryMetricsParams{Measures: []string{"mrr_at_risk"}, Range: rng,
				Filters: map[string][]string{"currency": {"USD"}, "risk_reason": {"renewal_declined"}}})
			require.NoError(t, err)
			require.Len(t, res.Rows, 1)
			return whole(t, res.Rows[0][len(res.Rows[0])-1]), res.Columns[len(res.Columns)-1].Reported
		}
		mrr := whole(t, c.metricCells(t, now, "mrr")["mrr"])
		require.Positive(t, mrr)
		risk, reported := atRisk()
		require.Equal(t, mrr, risk, "both members' MRR is at risk on legacy's word")
		require.Equal(t, &billing.MetricsReported{Renewals: 2, All: 2}, reported, "and the tile says so")
		members, err := c.a.alpha.QueryMetrics(t.Context(), billing.QueryMetricsParams{Measures: []string{"members"}, By: []string{"member_state"}, Range: now})
		require.NoError(t, err)
		states := map[string]int64{}
		for _, row := range members.Rows {
			states[row[0].(string)] = whole(t, row[1])
		}
		require.EqualValues(t, 2, states["at_risk"], "%v", states)
		moved := c.metricCells(t, &billing.MetricsRange{From: c.now.Add(-claimDay).Format(time.RFC3339), To: c.now.Format(time.RFC3339)}, "net_new_mrr_at_risk")
		require.Equal(t, mrr, whole(t, moved["net_new_mrr_at_risk"]), "the risk entered when legacy logged the decline")
		// Display only: nothing acted on it.
		for _, m := range []claimed{a, b} {
			require.Equal(t, billing.SubscriptionUnverified, onlySubscription(t, c.a.alpha, m.customer).Status)
			require.True(t, entitled(t, c.a.alpha, m.customer, "nmi:member"))
		}
		require.Zero(t, c.count(t, "provider_intents", "true"))

		// Legacy's later approval of b's renewal settles it.
		bLogs = append(bLogs, renewal(b, "b2", "", true, c.now.Add(-30*time.Minute)))
		res = c.importBook(t, c.reportedBook(b, paid, nil, bLogs))
		require.Empty(t, res.Blocked, "%v", res.Reasons)
		require.Equal(t, billing.ReportedAttemptCounts{Placed: 2}, res.ReportedAttempts, "b's decline again, and its approval")
		require.Equal(t, 3, c.count(t, "reported_attempts", "true"))
		require.Equal(t, 1, c.count(t, "mrr_risk_cases", "entry_reason = 'renewal_declined' AND closed_at IS NULL"), "b's approval closes its run")
		require.Equal(t, 1, c.count(t, "mrr_risk_cases", "entry_reason = 'renewal_declined' AND outcome = 'recovered'"))
		c.a.clock.Advance(2 * time.Minute) // past the metrics cache
		risk, reported = atRisk()
		require.Equal(t, mrr/2, risk, "only a is at risk now")
		require.Equal(t, &billing.MetricsReported{Renewals: 1, All: 1}, reported)

		// NMI's record of a's renewal settles it too.
		fleet := quietFleet(t, c.a.world)
		require.Eventually(t, func() bool {
			return c.count(t, "mrr_risk_cases", "entry_reason = 'renewal_declined' AND closed_at IS NULL") == 0
		}, 30*time.Second, 50*time.Millisecond, "a provider read of the renewal replaces legacy's decline")
		catchUpsSettled(t, fleet)
		c.a.clock.Advance(2 * time.Minute)
		risk, reported = atRisk()
		require.Zero(t, risk)
		require.Nil(t, reported)
	})
	t.Run("OR-J57-S09/a-book-keeps-every-attempt-of-a-customer-it-names-nowhere-else", func(t *testing.T) {
		c := newClaimWorld(t)
		// A card-testing burst: thousands of declined checkouts of a customer
		// whose only subscription the host did not declare (never paid).
		tester := billing.CustomerID(uuid.New())
		burst := c.now.Add(-600 * claimDay)
		const declines = 3000
		logged := make([]billing.DeclaredReportedAttempt, 0, declines)
		for i := range declines {
			logged = append(logged, billing.DeclaredReportedAttempt{SourceID: fmt.Sprintf("users_logs:%d", 900_000+i), Customer: tester,
				Kind: billing.ReportedCheckout, Outcome: billing.AttemptDeclined, At: burst.Add(time.Duration(i) * time.Second)})
		}
		res := c.importBook(t, billing.DeclaredBilling{AsOf: c.now, DefaultPSP: billing.PSPRef{Key: "nmi"}, ReportedAttempts: logged})
		require.Equal(t, billing.ReportedAttemptCounts{Checkouts: declines}, res.ReportedAttempts)
		require.Equal(t, declines, c.count(t, "reported_attempts", "customer_id = $2 AND kind = 'checkout' AND outcome = 'declined'", tester.UUID()),
			"every attempt is kept, its customer with it")
		require.Equal(t, 1, c.count(t, "customers", "id = $2", tester.UUID()))
		require.Zero(t, c.count(t, "subscriptions", "customer_id = $2", tester.UUID()))
	})

	t.Run("OR-J57-S10/each-run-of-renewals-legacy-reported-declined-is-at-risk-from-its-first-decline-to-its-approval-its-end-or-its-last-attempt", func(t *testing.T) {
		c := newClaimWorld(t)
		// Weekly members since long before: r's renewal declined, approved
		// five days later; ch's declined four days before its dated end; u's
		// declined twice, nothing after, its period since moved on; x's
		// declined, its end undated.
		paid, start := c.now.Add(time.Hour), c.now.Add(-120*claimDay)
		r, ch, u, x := c.schedule(t, start, paid), c.schedule(t, start, paid), c.schedule(t, start, paid), c.schedule(t, start, paid)
		rDecl := c.now.Add(-40 * claimDay)
		chDecl, chEnd := c.now.Add(-30*claimDay), c.now.Add(-26*claimDay)
		uDecl := c.now.Add(-20 * claimDay)
		xDecl := c.now.Add(-16 * claimDay)
		for _, book := range []billing.DeclaredBilling{
			c.reportedBook(r, paid, nil, []billing.DeclaredReportedAttempt{renewal(r, "r1", "", false, rDecl), renewal(r, "r2", "", true, rDecl.Add(5*claimDay))}),
			c.reportedBook(ch, chEnd, &chEnd, []billing.DeclaredReportedAttempt{renewal(ch, "ch1", "", false, chDecl)}),
			c.reportedBook(u, paid, nil, []billing.DeclaredReportedAttempt{renewal(u, "u1", "", false, uDecl), renewal(u, "u2", "", false, uDecl.Add(2*claimDay))}),
			c.reportedBook(x, xDecl, &time.Time{}, []billing.DeclaredReportedAttempt{renewal(x, "x1", "", false, xDecl)}),
		} {
			res := c.importBook(t, book)
			require.Empty(t, res.Blocked, "%v", res.Reasons)
			require.Positive(t, res.ReportedAttempts.Placed)
		}
		live := whole(t, c.metricCells(t, &billing.MetricsRange{From: c.now.Add(-claimDay).Format(time.RFC3339), To: c.now.Format(time.RFC3339)}, "mrr")["mrr"])
		require.Positive(t, live)
		each := live / 2 // r and u
		atRisk := func(at time.Time) int64 {
			return atRiskMRR(t, c.a.alpha, &billing.MetricsRange{From: at.Add(-claimDay).Format(time.RFC3339), To: at.Format(time.RFC3339)}, "risk_reason")["USD renewal_declined"]
		}
		require.Equal(t, each, atRisk(rDecl.Add(2*claimDay)), "r's decline put its MRR at risk")
		require.Zero(t, atRisk(rDecl.Add(6*claimDay)), "until its approval five days later")
		require.Equal(t, each, atRisk(chDecl.Add(2*claimDay)), "ch's decline put its MRR at risk")
		require.Zero(t, atRisk(chEnd.Add(claimDay)), "until its end")
		require.Equal(t, each, atRisk(uDecl.Add(claimDay)), "u's declines put its MRR at risk")
		require.Zero(t, atRisk(uDecl.Add(3*claimDay)), "as far as its last attempt, and no further")
		require.Zero(t, atRisk(xDecl.Add(claimDay)), "x's undated end added no MRR to put at risk")
		require.Zero(t, atRisk(c.a.clock.Now()), "nothing is at risk now")

		window := &billing.MetricsRange{From: c.now.Add(-60 * claimDay).Format(time.RFC3339), To: c.now.Format(time.RFC3339)}
		require.InDelta(t, 0.5, recoveryRate(t, c.a.alpha, window)["USD"], 1e-9, "r recovered and ch churned; u's unknown counts in neither")
		moved := c.metricCells(t, &billing.MetricsRange{From: rDecl.Add(-claimDay).Format(time.RFC3339), To: rDecl.Add(claimDay).Format(time.RFC3339)}, "net_new_mrr_at_risk")
		require.Equal(t, each, whole(t, moved["net_new_mrr_at_risk"]), "the risk entered at r's decline")
		cases := func(m claimed, where string, args ...any) int {
			return c.count(t, "mrr_risk_cases", "subscription_id = $2 AND entry_reason = 'renewal_declined' AND "+where,
				append([]any{onlySubscription(t, c.a.alpha, m.customer).ID.UUID()}, args...)...)
		}
		require.Equal(t, 1, cases(r, "outcome = 'recovered' AND opened_at = $3 AND closed_at = $4", rDecl, rDecl.Add(5*claimDay)))
		require.Equal(t, 1, cases(ch, "outcome = 'churned' AND NOT voluntary AND opened_at = $3 AND closed_at = $4", chDecl, chEnd))
		require.Equal(t, 1, cases(u, "outcome = 'unknown' AND opened_at = $3 AND closed_at = $4", uDecl, uDecl.Add(2*claimDay)), "closed where its evidence ends, never at a made-up date")
		require.Zero(t, cases(x, "COALESCE(closed_at, 'infinity') > $3", xDecl), "x's is never at risk past its last attempt")
		// Display only: nothing acted on it.
		require.Zero(t, c.count(t, "provider_intents", "true"))
	})
}

// unpricedReportedBook declares an earlier NMI schedule legacy holds no
// amount or terms for, product only, ended for an unknown reason.
func (c *claimWorld) unpricedReportedBook(t *testing.T) (billing.DeclaredBilling, claimed) {
	t.Helper()
	price, err := c.a.alpha.GetPrice(t.Context(), c.price)
	require.NoError(t, err)
	start := c.now.Add(-200 * claimDay)
	end := start.Add(95 * claimDay)
	m := claimed{customer: billing.CustomerID(uuid.New()), schedule: "legacy-earlier-" + uuid.NewString()[:8], start: start}
	book := billing.DeclaredBilling{AsOf: c.now, DefaultPSP: billing.PSPRef{Key: "nmi"}, Customers: []billing.DeclaredCustomer{{Customer: m.customer}},
		Subscriptions: []billing.DeclaredSubscription{{SourceID: "legacy-" + m.schedule, Customer: m.customer, Product: price.ProductID, Rail: "nmi",
			RailSubscriptionID: m.schedule, StartedAt: start, End: &billing.DeclaredEnd{At: end, Reason: billing.EndUnknown}}}}
	return book, m
}
