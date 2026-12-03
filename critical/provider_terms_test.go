//go:build integration

package critical_test

import (
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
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
			return c.stored(t, m).Read != nil && c.count(t, "psp_reads", "reasons <> '{unverified}'") == 0
		}, 2*time.Minute, 100*time.Millisecond, "the first read settles it")
		sub := onlySubscription(t, c.a.alpha, m.customer)
		id := sub.ID.UUID()
		require.Equal(t, 1, c.count(t, "subscriptions", "id = $2 AND terms_amount = 10000000", id), "NMI's terms are its first version")
		psp := readOf(t, c, "nmi").PSP.ID
		readAgain := func(why string) {
			t.Helper()
			_, err := invoke[*billing.ProviderReadRequest](t.Context(), c.a.alpha, "CreateProviderRead", billing.CreateProviderReadParams{PSP: psp, Subscriptions: []billing.SubscriptionID{sub.ID}})
			require.NoError(t, err)
			require.Eventually(t, func() bool {
				wakeJobs(t, fleet, "openrails.psp_reads")
				return c.count(t, "psp_reads", "reasons <> '{unverified}'") == 0
			}, 2*time.Minute, 100*time.Millisecond, why)
		}

		// A day on, NMI bills $12.00 a week from its next charge: the read
		// accepts it as a new version from then.
		changed := c.now.Add(9 * claimDay)
		c.p.core.EditSchedule(m.schedule, func(s *nmimock.Schedule) { s.Amount, s.NextBilling = "12.00", changed })
		c.a.clock.Advance(claimDay)
		readAgain("the read of the new terms settles it")
		require.Equal(t, 1, c.count(t, "subscriptions", "id = $2 AND terms_amount = 12000000 AND terms_currency = 'USD' AND terms_cadence_hours = 168 AND terms_due_at = $3",
			id, changed), "the new terms are a version from NMI's next charge")
		require.Equal(t, 1, c.count(t, "subscription_changes", "subscription_id = $2 AND kind = 'terms' AND from_amount = 10000000 AND to_due_at = $3", id, changed),
			"the first version stands until then")

		// Past the change, a read of the same terms adds no version and
		// writes the history again.
		c.a.clock.Advance(changed.Add(3 * claimDay).Sub(c.a.clock.Now()))
		c.p.core.EditSchedule(m.schedule, func(s *nmimock.Schedule) { s.NextBilling = changed.Add(7 * claimDay) })
		readAgain("the read past the change settles it")
		require.Equal(t, 1, c.count(t, "subscription_changes", "subscription_id = $2 AND kind = 'terms'", id), "the same terms are no new version")

		// Its history: $10.00 a week from its start, $12.00 a week from the
		// change, never the new amount before it.
		require.Equal(t, 1, c.derivedCount(t, "mrr_ln", "subscription_id = $2 AND mrr_before = 0 AND mrr_after = $3 AND abs(extract(epoch FROM occurred_at - $4::timestamptz)) < 1",
			id, weeklyTenMRR, start), "it enters at $10.00 a week at its start")
		require.Equal(t, 1, c.derivedCount(t, "mrr_ln", "subscription_id = $2 AND mrr_before = $3 AND mrr_after = $4 AND occurred_at = $5 AND cause = 'price_change'",
			id, weeklyTenMRR, weeklyTwelveMRR, changed), "it moves to $12.00 a week at the change")
		require.Zero(t, c.derivedCount(t, "mrr_ln", "subscription_id = $2 AND mrr_after = $3 AND occurred_at < $4", id, weeklyTwelveMRR, changed),
			"no stretch before the change counts the new amount")
		require.EqualValues(t, weeklyTwelveMRR, mrrOf(t, c.a.alpha, sub.ID).Amount, "its MRR now is its current terms")

		// NMI bills other terms than its price: one finding says so.
		require.Equal(t, 1, c.count(t, "operator_findings", "finding_type = 'life.subscription.price_mismatch' AND resolved_at IS NULL AND cause_key LIKE 'price:%:12000000:USD:168H'"+
			" AND evidence->>'subscriptions' = '1'"))
		require.Empty(t, c.p.core.Calls(), "no Direct Post and no v5 write")
	})

	t.Run("OR-J60-S47/the-cleanup-keeps-a-terms-change-past-the-change-logs-25-months-and-its-period-keeps-those-terms", func(t *testing.T) {
		const weeklyTwelveMRR = 52_000_000
		c := newClaimWorld(t)
		start := c.now.Add(-800 * claimDay)
		m := c.schedule(t, start, c.now.Add(2*claimDay))
		res := c.post(t, billing.DeclaredBilling{Customers: []billing.DeclaredCustomer{{Customer: m.customer}},
			Subscriptions: []billing.DeclaredSubscription{c.subscription(m, "legacy-"+m.schedule, nil)}})
		require.Empty(t, res.Blocked, "%v", res.Reasons)
		setWritePosture(t, c.a.world, "readonly", c.a.alpha.MerchantID())
		fleet := quietFleet(t, c.a.world)
		wakeJobs(t, fleet, "openrails.psp_reads")
		require.Eventually(t, func() bool {
			return c.stored(t, m).Read != nil && c.count(t, "psp_reads", "reasons <> '{unverified}'") == 0
		}, 2*time.Minute, 100*time.Millisecond, "the first read accepts NMI's $10.00 a week")
		sub := onlySubscription(t, c.a.alpha, m.customer)
		mid, id := c.a.alpha.MerchantID().UUID(), sub.ID.UUID()

		// Until those terms, its provider billed $12.00 a week: a terms
		// change recorded 800 days ago, beside a routine change as old.
		changes, subs := pgx.Identifier{c.a.schema, "subscription_changes"}.Sanitize(), pgx.Identifier{c.a.schema, "subscriptions"}.Sanitize()
		_, err := c.a.pool.Exec(t.Context(), "INSERT INTO "+changes+" (merchant_id, subscription_id, kind, occurred_at, from_source, from_price_id, from_amount, from_currency,"+
			" from_cadence_hours, from_cadence_months, from_anchor_at, from_due_at, to_due_at) SELECT merchant_id, id, 'terms', now() - interval '800 days', 'book', terms_price_id,"+
			" 12000000, 'USD', 168, 0, $3, $3, terms_due_at FROM "+subs+" WHERE merchant_id = $1 AND id = $2", mid, id, start)
		require.NoError(t, err)
		_, err = c.a.pool.Exec(t.Context(), "INSERT INTO "+changes+" (merchant_id, subscription_id, kind, occurred_at)"+
			" VALUES ($1, $2, 'card_selection', now() - interval '800 days')", mid, id)
		require.NoError(t, err)

		runRegistered(t, fleet, "openrails.cleanup_expired_data", 1)
		require.Equal(t, 1, c.count(t, "subscription_changes", "subscription_id = $2 AND kind = 'terms'", id), "a terms change is permanent")
		require.Zero(t, c.count(t, "subscription_changes", "subscription_id = $2 AND kind <> 'terms' AND occurred_at < now() - interval '761 days'", id),
			"every other change past 25 months is deleted")

		// A read restates its history: its old period at the terms in force then.
		_, err = invoke[*billing.ProviderReadRequest](t.Context(), c.a.alpha, "CreateProviderRead", billing.CreateProviderReadParams{PSP: readOf(t, c, "nmi").PSP.ID, Subscriptions: []billing.SubscriptionID{sub.ID}})
		require.NoError(t, err)
		require.Eventually(t, func() bool {
			wakeJobs(t, fleet, "openrails.psp_reads")
			return c.count(t, "psp_reads", "reasons <> '{unverified}'") == 0
		}, 2*time.Minute, 100*time.Millisecond, "the read settles it")
		require.Equal(t, 1, c.derivedCount(t, "mrr_ln", "subscription_id = $2 AND mrr_before = 0 AND mrr_after = $3 AND abs(extract(epoch FROM occurred_at - $4::timestamptz)) < 1",
			id, weeklyTwelveMRR, start), "it enters at $12.00 a week at its start, not at its current terms")
	})
}
