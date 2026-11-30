//go:build integration

package critical_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/nmimock"
)

// reportedBook declares a weekly NMI member from m.start, paid through paid
// (and ended at end, of unknown reason, when end is set), whose charges legacy
// knew only by id, with the outcome and time it logged.
func (c *claimWorld) reportedBook(m claimed, paid time.Time, end *time.Time, refs ...billing.DeclaredTransactionRef) billing.DeclaredBilling {
	sub := billing.DeclaredSubscription{SourceID: "legacy-" + m.schedule, Customer: m.customer, Price: c.price, Rail: "nmi", RailSubscriptionID: m.schedule,
		StartedAt: m.start, PaidThrough: &paid, AcceptedSchedule: c.weekly(m)}
	if end != nil {
		sub.End, sub.AcceptedSchedule = &billing.DeclaredEnd{At: *end, Reason: billing.EndUnknown}, nil
	}
	return billing.DeclaredBilling{AsOf: c.now, DefaultPSP: billing.PSPRef{Key: "nmi"},
		Customers: []billing.DeclaredCustomer{{Customer: m.customer}}, Subscriptions: []billing.DeclaredSubscription{sub}, TransactionRefs: refs}
}

// legacyLog is a charge legacy logged: the NMI id, its outcome and when.
func legacyLog(m claimed, id string, approved bool, at time.Time) billing.DeclaredTransactionRef {
	outcome := billing.AttemptDeclined
	if approved {
		outcome = billing.AttemptApproved
	}
	return billing.DeclaredTransactionRef{SourceID: "log-" + id, Customer: m.customer, TransactionID: id, RailSubscriptionID: m.schedule,
		Reported: &billing.ReportedAttempt{Outcome: outcome, At: at}}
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
		book := c.reportedBook(m, c.now.Add(3*claimDay), nil,
			legacyLog(m, "7100001", true, due(m, 5).Add(h)),
			legacyLog(m, "7100002", false, due(m, 6).Add(h)), legacyLog(m, "7100003", true, due(m, 6).Add(2*claimDay)),
			legacyLog(m, "7100004", false, due(m, 7).Add(h)), legacyLog(m, "7100005", false, due(m, 7).Add(3*claimDay)),
			legacyLog(m, "7100006", true, due(m, 8).Add(h)))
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
		forecast := c.metricCells(t, &billing.MetricsRange{Next: "30d"}, "expected_rebill_rate", "expected_renewal_revenue", "renewals_due")
		require.InDelta(t, 0.75, fraction(t, forecast["expected_rebill_rate"]), 1e-12, "the expected rate rests on legacy's outcomes")
		require.NotNil(t, forecast["expected_renewal_revenue"], "so the forecast is known")
		require.EqualValues(t, 10_000_000, whole(t, forecast["renewals_due"]))
		require.EqualValues(t, 7_500_000, whole(t, forecast["expected_renewal_revenue"]), "$10 × 1 × 3/4")

		// Outcomes only: no payment, attempt a PSP answered or ledger entry.
		require.Zero(t, c.count(t, "payments", "true"))
		require.Zero(t, c.count(t, "payment_attempts", "true"))
		require.Zero(t, c.count(t, "ledger_transfers", "true"))
		require.Equal(t, 6, c.count(t, "reported_attempts", "true"))

		// The same book again places nothing twice.
		res = c.importBook(t, book)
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
		res := c.importBook(t, c.reportedBook(m, c.now.Add(3*claimDay), nil,
			legacyLog(m, confirmed.TransactionID, true, due(m, 5).Add(h)), legacyLog(m, declined.TransactionID, true, due(m, 6).Add(h))))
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
	})

	t.Run("OR-J57-S03/an-unknown-end-its-reported-declines-explain-is-a-failed-payment-from-legacy-records", func(t *testing.T) {
		c := newClaimWorld(t)
		m := c.schedule(t, c.now.Add(-120*claimDay), c.now.Add(3*claimDay))
		h := time.Hour
		end := due(m, 7)
		res := c.importBook(t, c.reportedBook(m, end, &end,
			legacyLog(m, "7200001", true, due(m, 5).Add(h)), legacyLog(m, "7200002", true, due(m, 6).Add(h)),
			legacyLog(m, "7200003", false, end.Add(h)), legacyLog(m, "7200004", false, end.Add(3*claimDay))))
		require.Empty(t, res.Blocked, "%v", res.Reasons)
		require.Equal(t, 4, res.ReportedAttempts.Placed)
		require.Equal(t, 1, c.count(t, "subscriptions", "cancel_type = 'expired' AND cancel_feedback LIKE '%legacy records%'"),
			"its last renewal failed twice and nothing collected it")
		require.Equal(t, "expired", c.churnCause(t, m.customer), "its churn is involuntary")
		require.Zero(t, c.count(t, "payments", "true"))
	})
}
