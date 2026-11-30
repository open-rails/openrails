//go:build integration

package critical_test

import (
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/nmimock"
)

// What OpenRails reads of an import's NMI schedules is queued and read in
// NMI's batches: 50 schedules a transaction search, a schedule's own record
// by id. A read-only merchant's reads write nothing to NMI.
func TestBatchedProviderReads(t *testing.T) {
	t.Run("OR-J60-S13/an-imports-nmi-schedules-are-read-fifty-a-search-and-nothing-is-written-to-nmi", func(t *testing.T) {
		c := newClaimWorld(t)
		const members = 60
		start := c.now.Add(-60 * claimDay)
		book := billing.DeclaredBilling{AsOf: c.now, DefaultPSP: billing.PSPRef{Key: "nmi"}}
		last := map[string]time.Time{}
		for i := range members {
			m := c.schedule(t, start, c.now.Add(claimDay))
			c.p.core.AddScheduleSale(m.schedule, start)
			paid := start.Add(time.Duration(1+i%5) * 7 * claimDay).Truncate(time.Second)
			c.p.core.AddScheduleSale(m.schedule, paid)
			c.p.core.DeleteSchedule(m.schedule)
			last[m.schedule] = paid
			book.Customers = append(book.Customers, billing.DeclaredCustomer{Customer: m.customer})
			// The source recorded that it ended, not when.
			book.Subscriptions = append(book.Subscriptions, billing.DeclaredSubscription{SourceID: "legacy-" + m.schedule, Customer: m.customer, Price: c.price, Rail: "nmi",
				RailSubscriptionID: m.schedule, StartedAt: start, End: &billing.DeclaredEnd{Reason: billing.EndUnknown}})
		}
		require.NoError(t, c.p.persist(t.Context()))
		res, err := c.a.alpha.ImportBilling(t.Context(), book)
		require.NoError(t, err)
		require.Empty(t, res.Blocked, "%v", res.Reasons)
		require.Equal(t, members, c.count(t, "subscriptions", "last_seen_at IS NOT NULL AND ended_at IS NULL"), "each end lands undated")

		setWritePosture(t, c.a.world, "readonly", c.a.alpha.MerchantID())
		reads, searches := c.p.core.Reads(), len(c.p.core.Searches())
		fleet := quietFleet(t, c.a.world)
		wakeJobs(t, fleet, "openrails.import_recovery")
		require.Eventually(t, func() bool {
			return c.count(t, "subscriptions", "last_seen_at > $2", start.Add(claimDay)) == members
		}, 3*time.Minute, 100*time.Millisecond, "NMI's last charge of each schedule is read")

		seen := map[string]time.Time{}
		rows, err := c.a.pool.Query(t.Context(), "SELECT rail_subscription_id, last_seen_at FROM "+pgx.Identifier{c.a.schema, "subscriptions"}.Sanitize()+" WHERE merchant_id = $1",
			c.a.alpha.MerchantID().UUID())
		require.NoError(t, err)
		for rows.Next() {
			var id string
			var at time.Time
			require.NoError(t, rows.Scan(&id, &at))
			seen[id] = at
		}
		require.NoError(t, rows.Err())
		for id, paid := range last {
			require.WithinDuration(t, paid, seen[id], time.Second, "schedule %s was live until at least its last charge", id)
		}
		require.Equal(t, members, c.count(t, "subscriptions", "ended_at IS NULL"), "NMI records no end of a deleted schedule: none is invented")
		require.Eventually(t, func() bool {
			return c.count(t, "payments", "status = 'succeeded' AND amount = 10000000 AND currency = 'USD'") == 2*members
		}, time.Minute, 100*time.Millisecond, "each paid cycle is recorded, $10.00 exactly")

		// One transaction search for each fifty schedules, never one alone;
		// a schedule's own record is the read NMI makes one by one.
		var batched int
		for _, form := range c.p.core.Searches()[searches:] {
			ids := form.Get("subscription_id")
			require.True(t, ids == "" || strings.Contains(ids, ","), "no schedule is searched alone: %s", ids)
			if ids != "" {
				batched++
			}
		}
		require.Equal(t, 2, batched, "60 schedules are two searches")
		after := c.p.core.Reads()
		require.Equal(t, members, after["v5:subscriptions/{id}"]-reads["v5:subscriptions/{id}"], "each schedule's record is read once")
		require.Zero(t, after["v5:customers/{id}"]-reads["v5:customers/{id}"], "no vault holds a card OpenRails stores")

		// Read-only: nothing reached NMI but reads, and nothing waits to.
		require.Empty(t, c.p.core.Calls(), "no Direct Post and no v5 write")
		require.Zero(t, c.count(t, "provider_intents", "true"), "no provider write, the account updater's included, is queued")
	})
	t.Run("OR-J60-S14/a-read-writes-mrr-history-at-what-the-provider-charged-and-flags-a-price-that-differs", func(t *testing.T) {
		c := newClaimWorld(t)
		start := c.now.Add(-60 * claimDay).Truncate(time.Second)
		end := start.Add(21 * claimDay)
		canceled := end.Add(-claimDay)
		// Ann's schedule charged $12.00 a week, Bea's $10.00; both map to the
		// $10.00 weekly price. Each paid three weeks and ended.
		member := func(amount string) claimed {
			vault := c.p.core.AddVault(nmimock.Card{Brand: "visa", Last4: "4242"})
			id := c.p.core.AddSchedule(nmimock.Schedule{Vault: vault, Plan: "weekly", Amount: amount, Days: 7, Created: start, NextBilling: end, Order: "legacy-" + vault})
			for week := range 3 {
				c.p.core.AddScheduleSale(id, start.Add(time.Duration(week)*7*claimDay))
			}
			c.p.core.DeleteSchedule(id)
			return claimed{customer: billing.CustomerID(uuid.New()), schedule: id, vault: vault, start: start, end: end}
		}
		ann, bea := member("12.00"), member("10.00")
		book := billing.DeclaredBilling{AsOf: c.now, DefaultPSP: billing.PSPRef{Key: "nmi"}}
		for _, m := range []claimed{ann, bea} {
			book.Customers = append(book.Customers, billing.DeclaredCustomer{Customer: m.customer})
			book.Subscriptions = append(book.Subscriptions, billing.DeclaredSubscription{SourceID: "legacy-" + m.schedule, Customer: m.customer, Price: c.price, Rail: "nmi",
				RailSubscriptionID: m.schedule, StartedAt: start, End: &billing.DeclaredEnd{At: end, Reason: billing.EndUserCanceled, CanceledAt: &canceled}})
		}
		res := c.importBook(t, book)
		require.Empty(t, res.Blocked, "%v", res.Reasons)

		fleet := quietFleet(t, c.a.world)
		wakeJobs(t, fleet, "openrails.import_recovery")
		wakeJobs(t, fleet, "openrails.psp_reads")
		require.Eventually(t, func() bool {
			return c.count(t, "payments", "status = 'succeeded'") == 6 && c.count(t, "psp_reads", "true") == 0
		}, 2*time.Minute, 100*time.Millisecond, "each schedule's three charges are read and its read settled")

		annID := uuid.UUID(onlySubscription(t, c.a.alpha, ann.customer).ID)
		beaID := uuid.UUID(onlySubscription(t, c.a.alpha, bea.customer).ID)
		require.Equal(t, 1, c.count(t, "subscriptions", "id = $2 AND provider_amount = 12000000 AND provider_currency = 'USD' AND provider_interval_hours = 168", annID),
			"the read records what NMI charges")
		// Its history is what NMI charged: $12.00 a week from its start to its end.
		const annMRR, beaMRR = int64(52_000_000), int64(43_333_333)
		for _, m := range []struct {
			id  uuid.UUID
			mrr int64
		}{{annID, annMRR}, {beaID, beaMRR}} {
			require.Equal(t, 1, c.count(t, "mrr_movement_lines", "subscription_id = $2 AND mrr_before = 0 AND mrr_after = $3 AND occurred_at = $4", m.id, m.mrr, start),
				"%s enters at what it was charged, at its start", m.id)
			require.Equal(t, 1, c.count(t, "mrr_movement_lines", "subscription_id = $2 AND mrr_before = $3 AND mrr_after = 0 AND occurred_at = $4", m.id, m.mrr, end),
				"%s leaves at its end", m.id)
		}
		// An operator is told Ann's price differs from what NMI charges; Bea's does not.
		require.Equal(t, 1, c.count(t, "reconciliation_findings", "finding_type = 'catalog.price.mismatch' AND subject_key = $2 AND resolved_at IS NULL"+
			" AND evidence->'provider'->>'amount' = '12000000' AND evidence->'price'->>'amount' = '10000000' AND evidence->'provider'->>'cycle' = '168H'", "subscription:"+annID.String()))
		require.Zero(t, c.count(t, "reconciliation_findings", "finding_type = 'catalog.price.mismatch' AND subject_key = $2", "subscription:"+beaID.String()))
	})
}
