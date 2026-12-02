//go:build integration

package critical_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/nmimock"
)

// A provider-run subscription's terms are the versions of its provider
// schedule: a read accepts what its provider's record states, a new version
// when that changes, and its MRR history values each stretch by the version
// in force then.
func TestProviderTermVersions(t *testing.T) {
	t.Run("OR-J60-S41/a-provider-price-change-mid-history-keeps-earlier-periods-at-the-old-amount-and-later-ones-at-the-new", func(t *testing.T) {
		const weeklyTwelveMRR = 52_000_000
		c := newClaimWorld(t)
		// $10.00 a week on the $10.00 weekly price; NMI records no charge, so
		// no paid bill values any stretch of it.
		start := c.now.Add(-30 * claimDay)
		m := c.schedule(t, start, c.now.Add(2*claimDay))
		res := c.post(t, billing.DeclaredBilling{Customers: []billing.DeclaredCustomer{{Customer: m.customer}},
			Subscriptions: []billing.DeclaredSubscription{c.subscription(m, "legacy-"+m.schedule, nil)}})
		require.Empty(t, res.Blocked, "%v", res.Reasons)
		setWritePosture(t, c.a.world, "readonly", c.a.alpha.MerchantID())
		fleet := quietFleet(t, c.a.world)
		wakeJobs(t, fleet, "openrails.psp_reads")
		require.Eventually(t, func() bool {
			return c.stored(t, m).Read != nil && c.count(t, "psp_reads", "reason <> 'unverified'") == 0
		}, 2*time.Minute, 100*time.Millisecond, "the first read settles it")
		sub := onlySubscription(t, c.a.alpha, m.customer)
		id := sub.ID.UUID()
		require.Equal(t, 1, c.count(t, "provider_schedules", "subscription_id = $2 AND accepted_bill->>'Total' = '10000000'", id), "NMI's terms are its first version")
		psp := readOf(t, c, "nmi").PSP.ID
		readAgain := func(why string) {
			t.Helper()
			_, err := c.a.alpha.CreateProviderRead(t.Context(), billing.CreateProviderReadParams{PSP: psp, Subscriptions: []billing.SubscriptionID{sub.ID}})
			require.NoError(t, err)
			require.Eventually(t, func() bool {
				wakeJobs(t, fleet, "openrails.psp_reads")
				return c.count(t, "psp_reads", "reason <> 'unverified'") == 0
			}, 2*time.Minute, 100*time.Millisecond, why)
		}

		// A day on, NMI bills $12.00 a week from its next charge: the read
		// accepts it as a new version from then.
		changed := c.now.Add(9 * claimDay)
		c.p.core.EditSchedule(m.schedule, func(s *nmimock.Schedule) { s.Amount, s.NextBilling = "12.00", changed })
		c.a.clock.Advance(claimDay)
		readAgain("the read of the new terms settles it")
		require.Equal(t, 1, c.count(t, "provider_schedules", "subscription_id = $2 AND accepted_bill->>'Total' = '12000000' AND accepted_bill->>'Currency' = 'USD' AND cadence_hours = 168 AND first_due_at = $3",
			id, changed), "the new terms are a version from NMI's next charge")
		require.Equal(t, 2, c.count(t, "provider_schedules", "subscription_id = $2", id), "the first version stands")

		// Past the change, a read of the same terms adds no version and
		// writes the history again.
		c.a.clock.Advance(changed.Add(3 * claimDay).Sub(c.a.clock.Now()))
		c.p.core.EditSchedule(m.schedule, func(s *nmimock.Schedule) { s.NextBilling = changed.Add(7 * claimDay) })
		readAgain("the read past the change settles it")
		require.Equal(t, 2, c.count(t, "provider_schedules", "subscription_id = $2", id), "the same terms are no new version")

		// Its history: $10.00 a week from its start, $12.00 a week from the
		// change, never the new amount before it.
		require.Equal(t, 1, c.count(t, "mrr_movement_lines", "subscription_id = $2 AND mrr_before = 0 AND mrr_after = $3 AND abs(extract(epoch FROM occurred_at - $4::timestamptz)) < 1",
			id, weeklyTenMRR, start), "it enters at $10.00 a week at its start")
		require.Equal(t, 1, c.count(t, "mrr_movement_lines", "subscription_id = $2 AND mrr_before = $3 AND mrr_after = $4 AND occurred_at = $5 AND cause = 'price_change'",
			id, weeklyTenMRR, weeklyTwelveMRR, changed), "it moves to $12.00 a week at the change")
		require.Zero(t, c.count(t, "mrr_movement_lines", "subscription_id = $2 AND mrr_after = $3 AND occurred_at < $4", id, weeklyTwelveMRR, changed),
			"no stretch before the change counts the new amount")
		require.EqualValues(t, weeklyTwelveMRR, mrrOf(t, c.a.alpha, sub.ID).Amount, "its MRR now is its current terms")

		// NMI bills other terms than its price: one finding says so.
		require.Equal(t, 1, c.count(t, "operator_findings", "finding_type = 'life.subscription.price_mismatch' AND resolved_at IS NULL AND cause_key LIKE 'price:%:12000000:USD:168H'"+
			" AND evidence->>'subscriptions' = '1'"))
		require.Empty(t, c.p.core.Calls(), "no Direct Post and no v5 write")
	})
}
