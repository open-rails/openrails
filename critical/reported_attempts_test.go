//go:build integration

package critical_test

import (
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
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
}
