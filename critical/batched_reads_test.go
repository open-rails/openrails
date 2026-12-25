//go:build integration

package critical_test

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/open-rails/openrails/internal/jobargs"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	internalengine "github.com/open-rails/openrails/internal/engine"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/mrrhistory"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/nmimock"
	"github.com/open-rails/openrails/internal/reconcile"
	riverjobs "github.com/open-rails/openrails/internal/river"
)

// What OpenRails reads of an import's NMI schedules is queued and read in
// NMI's batches: 50 schedules a transaction search, a schedule's own record
// by id. A read-only merchant's reads write nothing to NMI.
func TestBatchedProviderReads(t *testing.T) {
	t.Run("OR-J60-S13/an-imports-nmi-schedules-are-read-fifty-a-search-and-nothing-is-written-to-nmi", func(t *testing.T) {
		c := newClaimWorld(t)
		const members = 120
		start := c.now.Add(-60 * claimDay)
		book := billing.DeclaredBilling{}
		var ms []claimed
		lastCharge := map[string]time.Time{}
		for i := range members {
			m := c.schedule(t, start, c.now.Add(claimDay))
			c.p.core.AddScheduleSale(m.schedule, start)
			lastCharge[m.schedule] = c.p.core.AddScheduleSale(m.schedule, start.Add(time.Duration(1+i%5)*7*claimDay).Truncate(time.Second)).At
			c.p.core.DeleteSchedule(m.schedule)
			ms = append(ms, m)
			book.Customers = append(book.Customers, billing.DeclaredCustomer{Customer: m.customer})
			// The source recorded that it ended, not when.
			book.Subscriptions = append(book.Subscriptions, c.subscription(m, "legacy-"+m.schedule, &billing.DeclaredEnd{}))
		}
		res := c.post(t, book)
		require.Empty(t, res.Blocked, "%v", res.Reasons)
		require.Equal(t, members, c.count(t, "subscriptions", "status = 'ended' AND ended_at IS NULL"), "each end lands undated")
		require.Equal(t, members, c.count(t, "psp_reads", "'import' = ANY(reasons)"), "each is queued for its read")

		setWritePosture(t, c.a.world, "readonly", c.a.alpha.MerchantID())
		reads, searches := c.p.core.Reads(), len(c.p.core.Searches())
		c.readAll(t, ms...)

		eventually(t, func() bool {
			return c.count(t, "payments", "reversal_kind IS NULL AND amount = 10000000 AND currency = 'USD'") == 2*members
		}, time.Minute, 100*time.Millisecond, "each paid cycle is recorded, $10.00 exactly")
		for _, m := range ms {
			s := c.stored(t, m)
			require.NotNil(t, s.Started, "NMI's record states its start")
			require.WithinDuration(t, start, *s.Started, claimDay, "schedule %s", m.schedule)
			// NMI records no end of a deleted schedule: it ended at its last
			// charge, the last evidence it was live.
			require.NotNil(t, s.Ended, "schedule %s", m.schedule)
			require.WithinDuration(t, lastCharge[m.schedule], *s.Ended, time.Second, "schedule %s", m.schedule)
		}

		// Owner decision (2026-12-06, #1997): bulk /v5/customers vault-roster
		// buffering was replaced by bounded background streaming vault hydration
		// (openrails.psp_vault_hydration), which pages /v5/customers (100 vaults
		// a page) after hot-window history crosses without per-vault GetCustomer
		// calls and without fabricating payment_methods on canceled legacy rows.
		eventually(t, func() bool {
			return c.count(t, "psp_sync_state", "vault_hydration_state = $2", jobargs.VaultHydrationDone) == 1
		}, time.Minute, 100*time.Millisecond, "background vault hydration streams the customer roster")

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
		require.Equal(t, 3, batched, "120 schedules are three searches")
		after := c.p.core.Reads()
		require.Equal(t, members, after["v5:subscriptions/{id}"]-reads["v5:subscriptions/{id}"], "each schedule's record is read once")
		require.Zero(t, after["v5:customers/{id}"]-reads["v5:customers/{id}"], "no vault is read alone: background vault hydration streams the vault roster")
		pages := after["v5:customers"] - reads["v5:customers"]
		require.True(t, pages >= 2 && pages <= 3, "the roster is paged once, 100 vaults a page: %d pages", pages)

		// Read-only: nothing reached NMI but reads, and nothing waits to.
		require.Empty(t, c.p.core.Calls(), "no Direct Post and no v5 write")
		require.Zero(t, c.count(t, "actions", "true"), "no provider write, the account updater's included, is queued")
	})
	t.Run("OR-J60-S14/a-read-writes-mrr-history-at-what-the-provider-charged-and-flags-a-price-that-differs-once", func(t *testing.T) {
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
		var book billing.DeclaredBilling
		for _, m := range []claimed{ann, bea} {
			book.Customers = append(book.Customers, billing.DeclaredCustomer{Customer: m.customer})
			book.Subscriptions = append(book.Subscriptions, billing.DeclaredSubscription{SourceID: "legacy-" + m.schedule, Customer: m.customer, Price: c.price, Rail: "nmi",
				RailSubscriptionID: m.schedule, End: &billing.DeclaredEnd{At: end, EndReason: billing.EndReasonUser, CanceledAt: &canceled}})
		}
		// Cal and Dan are live on the same price, NMI billing them $12.00 a
		// week too: one cause.
		joined, paid := c.now.Add(-10*claimDay).Truncate(time.Second), c.now.Add(4*claimDay).Truncate(time.Second)
		var live []billing.CustomerID
		for _, who := range []string{"cal", "dan"} {
			vault := c.p.core.AddVault(nmimock.Card{Brand: "visa", Last4: "4242"})
			id := c.p.core.AddSchedule(nmimock.Schedule{Vault: vault, Plan: "weekly", Amount: "12.00", Days: 7, Created: joined, NextBilling: paid, Order: "legacy-" + vault})
			c.p.core.AddScheduleSale(id, joined)
			c.p.core.AddScheduleSale(id, joined.Add(7*claimDay))
			customer := billing.CustomerID(uuid.New())
			live = append(live, customer)
			book.Customers = append(book.Customers, billing.DeclaredCustomer{Customer: customer})
			book.Subscriptions = append(book.Subscriptions, billing.DeclaredSubscription{SourceID: "legacy-" + who, Customer: customer, Price: c.price, Rail: "nmi",
				RailSubscriptionID: id})
		}
		res := c.post(t, book)
		require.Empty(t, res.Blocked, "%v", res.Reasons)

		fleet := quietFleet(t, c.a.world)
		wakeJobs(t, fleet, "openrails.psp_reads")
		eventually(t, func() bool {
			return c.count(t, "payments", "reversal_kind IS NULL") >= 6 && c.count(t, "psp_reads", "reasons <> '{unverified}'") == 0
		}, 2*time.Minute, 100*time.Millisecond, "each ended schedule's three charges are read and every read settled")

		annID := uuid.UUID(onlySubscription(t, c.a.alpha, ann.customer).ID)
		beaID := uuid.UUID(onlySubscription(t, c.a.alpha, bea.customer).ID)
		// The read accepts what NMI charges a live one as its terms, though
		// its price says otherwise: $12.00 a week, and its charges are
		// payments at that.
		for _, customer := range live {
			id := uuid.UUID(onlySubscription(t, c.a.alpha, customer).ID)
			require.Equal(t, 1, c.count(t, "subscriptions", "id = $2 AND terms_amount = 12000000 AND terms_currency = 'USD' AND terms_cadence_hours = 168", id),
				"the read records what NMI charges")
			require.Equal(t, 2, c.count(t, "payments", "subscription_id = $2 AND reversal_kind IS NULL AND amount = 12000000", id), "each charge is a payment, $12.00 exactly")
		}
		require.Zero(t, c.count(t, "subscriptions", "id IN ($2, $3) AND terms_source IS NOT NULL", annID, beaID), "an ended one's record bills nothing")
		// Its history is what NMI charged: $12.00 a week from its start to its end.
		const annMRR, beaMRR = int64(52_000_000), int64(43_333_333)
		for _, m := range []struct {
			id  uuid.UUID
			mrr int64
		}{{annID, annMRR}, {beaID, beaMRR}} {
			require.Equal(t, 1, c.derivedCount(t, "mrr_ln", "subscription_id = $2 AND mrr_before = 0 AND mrr_after = $3 AND occurred_at = $4", m.id, m.mrr, start),
				"%s enters at what it was charged, at its start", m.id)
			require.Equal(t, 1, c.derivedCount(t, "mrr_ln", "subscription_id = $2 AND mrr_before = $3 AND mrr_after = 0 AND occurred_at = $4", m.id, m.mrr, end),
				"%s leaves at its end", m.id)
		}
		// An operator is told once that the price's live subscriptions are
		// billed otherwise: one incident for the cause, counting both; an ended
		// one's history and Bea's agreeing terms raise none.
		require.Equal(t, 1, c.count(t, "incidents", "type = $2 AND left(subject, length($3::text)) = $3::text", incidents.SubscriptionTerms, mrrhistory.TermsMismatch), "one incident per cause, never one per subscription")
		require.Equal(t, 1, c.count(t, "incidents", "type = $2 AND state = 'open' AND subject LIKE $3::text || 'price:%:12000000:USD:168H'"+
			" AND evidence->>'subscriptions' = '2' AND evidence->'provider'->>'amount' = '12000000' AND evidence->'price'->>'amount' = '10000000' AND action LIKE '2 subscriptions on %'",
			incidents.SubscriptionTerms, mrrhistory.TermsMismatch))
	})
	t.Run("OR-J60-S26/a-books-live-subscriptions-are-read-before-its-ended-ones", func(t *testing.T) {
		c := newClaimWorld(t)
		start := c.now.Add(-20 * claimDay).Truncate(time.Second)
		book := billing.DeclaredBilling{}
		var ended, live []claimed
		// The book lists its ended members first; all are due together.
		for i := range 10 {
			m := c.schedule(t, start, c.now.Add(claimDay))
			c.p.core.AddScheduleSale(m.schedule, start)
			var end *billing.DeclaredEnd
			if i < 5 {
				c.p.core.DeleteSchedule(m.schedule)
				end = &billing.DeclaredEnd{}
				ended = append(ended, m)
			} else {
				live = append(live, m)
			}
			book.Customers = append(book.Customers, billing.DeclaredCustomer{Customer: m.customer})
			book.Subscriptions = append(book.Subscriptions, c.subscription(m, "legacy-"+m.schedule, end))
		}
		res := c.post(t, book)
		require.Empty(t, res.Blocked, "%v", res.Reasons)
		require.Equal(t, 10, c.count(t, "psp_reads", "'import' = ANY(reasons)"), "each is queued for its read")
		mark := len(c.p.core.Arrivals())
		c.readAll(t, append(ended, live...)...)

		// Each schedule's own record is read one by one, in the queue's order.
		first := map[string]int{}
		for i, a := range c.p.core.Arrivals()[mark:] {
			if a.API != "v5" || a.Method != http.MethodGet {
				continue
			}
			for _, m := range append(ended, live...) {
				if _, seen := first[m.schedule]; !seen && strings.HasSuffix(a.Path, "/subscriptions/"+m.schedule) {
					first[m.schedule] = i
				}
			}
		}
		for _, l := range live {
			require.Contains(t, first, l.schedule)
			for _, e := range ended {
				require.Contains(t, first, e.schedule)
				require.Less(t, first[l.schedule], first[e.schedule], "live schedule %s is read before ended schedule %s", l.schedule, e.schedule)
			}
		}
	})
	t.Run("OR-J60-S22/a-subscription-whose-start-no-source-recorded-is-in-no-mrr-movement-until-its-read-states-it", func(t *testing.T) {
		c := newClaimWorld(t)
		start := c.now.Add(-20 * claimDay).Truncate(time.Second)
		m := c.schedule(t, start, start.Add(21*claimDay))
		for week := range 3 {
			c.p.core.AddScheduleSale(m.schedule, start.Add(time.Duration(week)*7*claimDay))
		}
		res := c.post(t, billing.DeclaredBilling{Customers: []billing.DeclaredCustomer{{Customer: m.customer}},
			Subscriptions: []billing.DeclaredSubscription{c.subscription(m, "legacy-"+m.schedule, nil)}})
		require.Empty(t, res.Blocked, "%v", res.Reasons)

		// It lands on its price with no start: it adds no MRR and is in no
		// movement, none dated when it was found.
		sub := onlySubscription(t, c.a.alpha, m.customer)
		require.Nil(t, sub.StartedAt)
		require.Equal(t, decUSD(0), mrrOf(t, c.a.alpha, sub.ID).Amount, "no start, no MRR")
		require.Zero(t, c.derivedCount(t, "mrr_mv", "customer_id = $2", m.customer.UUID()), "no movement")
		require.Zero(t, c.derivedCount(t, "mrr_ln", "subscription_id = $2", sub.ID.UUID()), "no line")

		// NMI's read states its start: it enters there, new, at what NMI
		// charges, its history written from the read.
		fleet := quietFleet(t, c.a.world)
		wakeJobs(t, fleet, "openrails.psp_reads")
		eventually(t, func() bool {
			return c.stored(t, m).Read != nil && c.count(t, "psp_reads", "reasons <> '{unverified}'") == 0
		}, 2*time.Minute, 100*time.Millisecond, "its read settles it and writes its history")
		require.NotNil(t, c.stored(t, m).Started, "NMI's record states its start")
		kinds := c.movementKinds(t, m.customer)
		require.Equal(t, []string{"new"}, kindsOf(kinds))
		require.WithinDuration(t, start, kinds["new"], time.Second, "new at the schedule's start")
		require.Equal(t, 1, c.derivedCount(t, "mrr_ln", "subscription_id = $2 AND cause = 'subscribed' AND mrr_before = 0 AND mrr_after = $3",
			sub.ID.UUID(), weeklyTenMRR))
		require.Zero(t, c.derivedCount(t, "mrr_ln", "subscription_id = $2 AND occurred_at >= $3", sub.ID.UUID(), start.Add(time.Minute)), "nothing dated at the read")
		require.Equal(t, decUSD(weeklyTenMRR), mrrOf(t, c.a.alpha, sub.ID).Amount)
	})
	t.Run("streaming-bootstrap-verifies-live-pages-incrementally-and-settles-phase2-from-cache", func(t *testing.T) {
		c := newClaimWorld(t)
		// Owner decision (2026-12-06, #1990/#1997): Phase 0 lean import skips
		// psp_reads for complete past-ended canceled rows, Phase 1 streams live
		// /v5/subscriptions pages incrementally while deferring transaction/card
		// reads to Phase 2a hot-window history and background vault hydration.
		const (
			liveCount     = 105 // 3 pages of GET /v5/subscriptions (50 + 50 + 5), exceeding bootstrapRows (100)
			canceledCount = 38  // known price, start, past end, complete linked card (landed without psp_reads)
		)
		start := c.now.Truncate(claimDay).Add(-30 * claimDay)
		endAt := start.Add(14 * claimDay)
		canceledAt := endAt.Add(-claimDay)
		nextBill := c.now.Truncate(claimDay).Add(5 * claimDay)

		book := billing.DeclaredBilling{}
		var liveMembers, canceledMembers []claimed

		// 105 live subscriptions on NMI.
		for range liveCount {
			m := c.schedule(t, start, nextBill)
			c.p.core.AddScheduleSale(m.schedule, start)
			liveMembers = append(liveMembers, m)
			book.Customers = append(book.Customers, billing.DeclaredCustomer{Customer: m.customer})
			book.Subscriptions = append(book.Subscriptions, c.subscription(m, "legacy-live-"+m.schedule, nil))
		}

		// 38 already-canceled subscriptions with known start date, past end, and complete linked card.
		for range canceledCount {
			m := c.schedule(t, start, nextBill)
			vault := c.p.core.Vault(m.vault)
			c.p.core.AddScheduleSale(m.schedule, start)
			c.p.core.DeleteSchedule(m.schedule)
			canceledMembers = append(canceledMembers, m)
			pmSource := "card-" + m.vault
			book.Customers = append(book.Customers, billing.DeclaredCustomer{Customer: m.customer})
			book.PaymentMethods = append(book.PaymentMethods, billing.DeclaredPaymentMethod{
				SourceID:        pmSource,
				Customer:        m.customer,
				Rail:            "nmi",
				RailCustomerRef: m.vault,
				RailMethodRef:   vault.BillingID,
			})
			book.Subscriptions = append(book.Subscriptions, billing.DeclaredSubscription{
				SourceID:           "legacy-canceled-" + m.schedule,
				Customer:           m.customer,
				Price:              c.price,
				Rail:               "nmi",
				RailSubscriptionID: m.schedule,
				StartedAt:          &start,
				End:                &billing.DeclaredEnd{At: endAt, EndReason: billing.EndReasonUser, CanceledAt: &canceledAt},
			})
		}

		// 1 locally-unverified subscription deleted on NMI (tombstone): must settle to canceled in Phase 2.
		tombstone := c.schedule(t, start, nextBill)
		c.p.core.AddScheduleSale(tombstone.schedule, start)
		c.p.core.DeleteSchedule(tombstone.schedule)
		book.Customers = append(book.Customers, billing.DeclaredCustomer{Customer: tombstone.customer})
		book.Subscriptions = append(book.Subscriptions, c.subscription(tombstone, "legacy-tombstone-"+tombstone.schedule, nil))

		// 1 locally-unverified subscription NMI never held (E_NOT_FOUND): must raise absent finding in Phase 2.
		absent := claimed{customer: billing.CustomerID(uuid.New()), schedule: "never-held-streaming-sched"}
		book.Customers = append(book.Customers, billing.DeclaredCustomer{Customer: absent.customer})
		book.Subscriptions = append(book.Subscriptions, c.subscription(absent, "legacy-absent-"+absent.schedule, nil))

		res := c.post(t, book)
		require.Empty(t, res.Blocked, "%v", res.Reasons)
		require.Equal(t, liveCount+2, c.count(t, "psp_reads", "'import' = ANY(reasons)"),
			"only live and unverified rows enter psp_reads; complete past-ended canceled rows land directly")

		// Mark the 38 already-canceled subscriptions' cards complete and linked,
		// simulating an account whose historical card metadata is already stored.
		pmTable := pgx.Identifier{c.a.schema, "payment_methods"}.Sanitize()
		subsTable := pgx.Identifier{c.a.schema, "subscriptions"}.Sanitize()
		merchantUUID := c.a.alpha.MerchantID().UUID()
		_, err := c.a.pool.Exec(t.Context(),
			"UPDATE "+pmTable+" SET card_brand = 'visa', card_last4 = '4242', card_exp_month = 12, card_exp_year = 2029 WHERE merchant_id = $1",
			merchantUUID)
		require.NoError(t, err)
		_, err = c.a.pool.Exec(t.Context(),
			"UPDATE "+subsTable+" s SET payment_method_id = pm.id FROM "+pmTable+" pm WHERE s.merchant_id = $1 AND pm.merchant_id = s.merchant_id AND pm.customer_id = s.customer_id AND s.status = 'ended'",
			merchantUUID)
		require.NoError(t, err)

		setWritePosture(t, c.a.world, "limited", c.a.alpha.MerchantID())
		armDestructive(t, c.a, true)

		readsBefore := c.p.core.Reads()
		var (
			subPage                   atomic.Int64
			readBeforePage2           atomic.Int64
			readsRemainingBeforePage2 atomic.Int64
			customersBeforePage2      atomic.Int64
			customerIDsBeforePage2    atomic.Int64
			page2Observed             atomic.Bool
			page2QueryErr             atomic.Pointer[error]
		)
		readsTable := pgx.Identifier{c.a.schema, "psp_reads"}.Sanitize()
		c.p.core.Intercept(func(r *http.Request) bool {
			return r.Method == http.MethodGet && r.URL.Path == "/api/v5/subscriptions"
		}, func(_ *http.Request, serve func() *http.Response) (*http.Response, error) {
			if subPage.Add(1) == 2 {
				var readCount, remainingCount int
				if err := c.a.pool.QueryRow(context.Background(),
					"SELECT count(*) FROM "+subsTable+" WHERE merchant_id = $1 AND provider_read_at IS NOT NULL",
					merchantUUID).Scan(&readCount); err != nil {
					e := err
					page2QueryErr.CompareAndSwap(nil, &e)
				}
				if err := c.a.pool.QueryRow(context.Background(),
					"SELECT count(*) FROM "+readsTable+" WHERE merchant_id = $1 AND reasons <> '{unverified}'",
					merchantUUID).Scan(&remainingCount); err != nil {
					e := err
					page2QueryErr.CompareAndSwap(nil, &e)
				}
				readBeforePage2.Store(int64(readCount))
				readsRemainingBeforePage2.Store(int64(remainingCount))
				customersBeforePage2.Store(int64(c.p.core.Reads()["v5:customers"] - readsBefore["v5:customers"]))
				customerIDsBeforePage2.Store(int64(c.p.core.Reads()["v5:customers/{id}"] - readsBefore["v5:customers/{id}"]))
				page2Observed.Store(true)
			}
			return serve(), nil
		})

		fleet := quietFleet(t, c.a.world)
		wakeJobs(t, fleet, "openrails.psp_reads")
		eventually(t, func() bool {
			return c.count(t, "psp_reads", "reasons <> '{unverified}'") == 0 &&
				c.count(t, "psp_sync_state", "roster_watermark_at IS NOT NULL") == 1
		}, 3*time.Minute, 100*time.Millisecond, "streaming Phase 1, Phase 2 mismatch probes, and WalkRoster all complete")

		require.True(t, page2Observed.Load(), "GET /v5/subscriptions must page 3 pages for 105 live schedules")
		require.Nil(t, page2QueryErr.Load())
		require.Equal(t, int64(50), readBeforePage2.Load(), "page 1's 50 live subscriptions must be verified and committed in Postgres before page 2 finishes")
		require.Equal(t, int64(liveCount+2-50), readsRemainingBeforePage2.Load(), "page 1's 50 rows must already be removed from preparatory psp_reads before page 2 finishes")
		require.Zero(t, customersBeforePage2.Load(), "zero bulk v5:customers requests during Phase 1")
		require.Zero(t, customerIDsBeforePage2.Load(), "zero per-vault v5:customers/{id} requests during Phase 1")

		afterPhase2 := c.p.core.Reads()
		require.Equal(t, 3, afterPhase2["v5:subscriptions"]-readsBefore["v5:subscriptions"], "live subscription roster paged once (3 pages) and reused across Phase 2 and WalkRoster")
		require.Equal(t, 2, afterPhase2["v5:subscriptions/{id}"]-readsBefore["v5:subscriptions/{id}"], "only the 2 missing-unverified rows probed by id; 0 per-ID GETs for 105 live and 38 complete canceled rows")
		require.Zero(t, afterPhase2["v5:customers/{id}"]-readsBefore["v5:customers/{id}"], "Phase 1 streaming and Phase 2 mismatch probing do not fire per-vault GET /v5/customers/{id}")

		// Phase 2a hot-window history settles all 105 live subscriptions to verified active
		// (the 1 absent unheld schedule stays unconfirmed with an open 'unverified' psp_reads row).
		verifiedLiveWhere := "status = 'active' AND provider_read_at IS NOT NULL AND current_period_ends_at IS NOT NULL AND NOT EXISTS (SELECT 1 FROM " + readsTable + " pr WHERE pr.merchant_id = subscriptions.merchant_id AND pr.subscription_id = subscriptions.id AND 'unverified' = ANY(pr.reasons))"
		eventually(t, func() bool {
			return c.count(t, "subscriptions", verifiedLiveWhere) == liveCount
		}, 3*time.Minute, 100*time.Millisecond, "Phase 2a hot-window history settles all live subscriptions")

		// Verify final database state across all cohorts.
		require.Equal(t, liveCount, c.count(t, "subscriptions", verifiedLiveWhere))
		require.Equal(t, "unconfirmed", subscriptionReadState(t, c.a.world, onlySubscription(t, c.a.alpha, absent.customer).ID),
			"absent schedule stays unconfirmed after Phase 2 probe")
		require.Equal(t, 1, c.count(t, "psp_reads", "'unverified' = ANY(reasons)"),
			"only the absent schedule retains an open unverified verification read")
		for _, m := range canceledMembers {
			s := c.stored(t, m)
			require.Equal(t, "ended", s.Status)
			require.Nil(t, s.Read, "complete past-ended canceled row must not be verified by catch-up")
		}
		tombStored := c.stored(t, tombstone)
		require.Equal(t, "ended", tombStored.Status)
		require.Equal(t, "provider_ended", tombStored.EndReason)
		require.Equal(t, 1, c.count(t, "incidents", "type = $2 AND subject = $3 AND state = 'open'", incidents.ImportReview, reconcile.ImportUnreadableSubject+"absent"), "absent unverified row raises an unreadable finding")
	})
}

// After an import's subscriptions are read, the PSP's history is read back
// once in date windows and each charge placed by NMI's attachment rule.
func TestPSPHistoryRead(t *testing.T) {
	t.Run("OR-J60-S18/a-charge-no-subscription-holds-is-its-customers-payment-and-one-on-an-unknown-vault-waits-for-its-vault", func(t *testing.T) {
		c := newClaimWorld(t)
		start := c.now.Add(-60 * claimDay)
		m := c.schedule(t, start, c.now.Add(claimDay))
		vault := c.p.core.Vault(m.vault)
		c.p.core.AddScheduleSale(m.schedule, start)
		c.p.core.DeleteSchedule(m.schedule)
		// A sale on the member's card before the schedule began, and one on
		// a card no customer of the merchant holds.
		before := c.p.core.AddSale(nmimock.Sale{Vault: m.vault, Amount: "4.00", Currency: "USD", OrderID: "signup", At: start.Add(-20 * claimDay)})
		stranger := c.p.core.AddVault(nmimock.Card{Brand: "visa", Last4: "1111"})
		foreign := c.p.core.AddSale(nmimock.Sale{Vault: stranger, Amount: "7.00", Currency: "USD", OrderID: "elsewhere", At: start.Add(-10 * claimDay)})
		require.NoError(t, c.p.persist(t.Context()))
		res, err := c.a.alpha.Merchant().Import(t.Context(), billing.DeclaredBilling{AsOf: c.now, DefaultPSP: billing.PSPRef{Key: "nmi"},
			Customers:      []billing.DeclaredCustomer{{Customer: m.customer}},
			PaymentMethods: []billing.DeclaredPaymentMethod{{SourceID: "card-" + m.vault, Customer: m.customer, Rail: "nmi", RailCustomerRef: m.vault, RailMethodRef: vault.BillingID}},
			Subscriptions: []billing.DeclaredSubscription{{SourceID: "legacy-" + m.schedule, Customer: m.customer, Price: c.price, Rail: "nmi",
				RailSubscriptionID: m.schedule, End: &billing.DeclaredEnd{}}},
		})
		require.NoError(t, err)
		require.Empty(t, res.Blocked, "%v", res.Reasons)

		setWritePosture(t, c.a.world, "readonly", c.a.alpha.MerchantID())
		searches := len(c.p.core.Searches())
		quietFleet(t, c.a.world)
		eventually(t, func() bool {
			return c.count(t, "payments", "transaction_id = $2 AND subscription_id IS NULL AND customer_id = $3 AND amount = 4000000 AND reversal_kind IS NULL",
				before.TransactionID, m.customer.UUID()) == 1
		}, 2*time.Minute, 100*time.Millisecond, "the sale no subscription spans is its customer's payment, $4.00 exactly")
		// Real NMI history is backdated to the provider's transaction.
		// Its completed invoice already records the service its lines sold.
		var paid uuid.UUID
		var storedAt time.Time
		require.NoError(t, c.a.pool.QueryRow(t.Context(),
			"SELECT id, created_at FROM "+booksTable(c.a.world, "payments")+" WHERE merchant_id=$1 AND transaction_id=$2",
			c.a.alpha.MerchantID().UUID(), before.TransactionID).Scan(&paid, &storedAt))
		require.True(t, storedAt.Before(c.now))
		var serviced bool
		require.NoError(t, c.a.pool.QueryRow(t.Context(), "SELECT "+
			"EXISTS (SELECT 1 FROM "+booksTable(c.a.world, "invoice_lines")+" l WHERE l.merchant_id=p.merchant_id AND l.invoice_id=p.invoice_id AND l.service_starts_at IS NOT NULL) "+
			"FROM "+booksTable(c.a.world, "payments")+" p WHERE p.merchant_id=$1 AND p.id=$2",
			c.a.alpha.MerchantID().UUID(), paid).Scan(&serviced))
		require.True(t, serviced)

		// Already-recorded standalone customer sales do not flood provider.unapplied.
		require.Zero(t, c.count(t, "incident_items", "type = $2 AND key = $3 AND cleared_at IS NULL", incidents.ProviderUnapplied, "transaction:"+before.TransactionID))
		// A charge on a vault no customer holds waits for the vault's link: an
		// item of the vault's incident, recorded nowhere until then.
		eventually(t, func() bool {
			return c.count(t, "incident_items", "type = $2 AND key = $3 AND cleared_at IS NULL", incidents.OrphanUnplaced, "transaction:"+foreign.TransactionID) == 1
		}, time.Minute, 100*time.Millisecond, "a charge on a vault no customer holds waits for its vault")
		require.Equal(t, 1, c.count(t, "incidents", "type = $2 AND subject = $3 AND state = 'open'",
			incidents.OrphanUnplaced, "customer.unlinked:"+pspIDOf(t, c.a.alpha, "nmi").UUID().String()+":"+stranger))
		require.Zero(t, c.count(t, "payments", "transaction_id = $2", foreign.TransactionID), "and recorded nowhere")
		require.Equal(t, 1, c.count(t, "payments", "transaction_id <> $2 AND subscription_id IS NOT NULL", before.TransactionID), "the schedule's own charge is its subscription's")

		// The history is read in date windows, never a transaction at a time.
		windows := 0
		for _, form := range c.p.core.Searches()[searches:] {
			require.Empty(t, form.Get("customer_vault_id"), "no vault is searched")
			if form.Get("start_date") != "" && form.Get("end_date") != "" && form.Get("subscription_id") == "" && form.Get("transaction_id") == "" {
				windows++
			}
		}
		require.Positive(t, windows, "the history is read by date window")
		require.Empty(t, c.p.core.Calls(), "no Direct Post and no v5 write")
	})

	t.Run("OR-J60-S49/historical-unlinked-vault-transactions-stay-low-and-quiet-while-live-roster-orphans-stay-high", func(t *testing.T) {
		c := newClaimWorld(t)
		start := c.now.Add(-60 * claimDay)
		m := c.schedule(t, start, c.now.Add(claimDay))
		vault := c.p.core.Vault(m.vault)
		c.p.core.AddScheduleSale(m.schedule, start)
		c.p.core.DeleteSchedule(m.schedule)

		// Unlinked vault A: only a declined historical sale (no money moved).
		declinedVault := c.p.core.AddVault(nmimock.Card{Brand: "visa", Last4: "2222"})
		declinedSale := c.p.core.AddSale(nmimock.Sale{Vault: declinedVault, Amount: "23.00", Currency: "USD", OrderID: "other-brand-declined", At: start.Add(-15 * claimDay), Declined: "202"})

		// Unlinked vault B: a settled historical sale plus a declined attempt,
		// with no live recurring schedule.
		settledVault := c.p.core.AddVault(nmimock.Card{Brand: "visa", Last4: "3333"})
		settledSale := c.p.core.AddSale(nmimock.Sale{Vault: settledVault, Amount: "23.00", Currency: "USD", OrderID: "other-brand-settled", At: start.Add(-12 * claimDay)})
		settledDecline := c.p.core.AddSale(nmimock.Sale{Vault: settledVault, Amount: "23.00", Currency: "USD", OrderID: "other-brand-retry", At: start.Add(-11 * claimDay), Declined: "202"})

		// Unlinked vault C: an active recurring schedule on the live NMI roster
		// plus a settled historical sale.
		liveVault := c.p.core.AddVault(nmimock.Card{Brand: "visa", Last4: "4444"})
		liveSchedule := c.p.core.AddSchedule(nmimock.Schedule{Vault: liveVault, Plan: "weekly", Amount: "10.00", Days: 7,
			Created: c.now.Add(-9 * claimDay), NextBilling: c.now.Add(5 * claimDay), Order: "live-orphan"})
		c.p.core.AddScheduleSale(liveSchedule, c.now.Add(-9*claimDay))

		require.NoError(t, c.p.persist(t.Context()))
		res, err := c.a.alpha.Merchant().Import(t.Context(), billing.DeclaredBilling{AsOf: c.now, DefaultPSP: billing.PSPRef{Key: "nmi"},
			Customers:      []billing.DeclaredCustomer{{Customer: m.customer}},
			PaymentMethods: []billing.DeclaredPaymentMethod{{SourceID: "card-" + m.vault, Customer: m.customer, Rail: "nmi", RailCustomerRef: m.vault, RailMethodRef: vault.BillingID}},
			Subscriptions: []billing.DeclaredSubscription{{SourceID: "legacy-" + m.schedule, Customer: m.customer, Price: c.price, Rail: "nmi",
				RailSubscriptionID: m.schedule, End: &billing.DeclaredEnd{}}},
		})
		require.NoError(t, err)
		require.Empty(t, res.Blocked, "%v", res.Reasons)

		setWritePosture(t, c.a.world, "readonly", c.a.alpha.MerchantID())
		fleet := quietFleet(t, c.a.world)
		psp := pspIDOf(t, c.a.alpha, "nmi").UUID()
		settledSubj := "customer.unlinked:" + psp.String() + ":" + settledVault
		declinedSubj := "customer.unlinked:" + psp.String() + ":" + declinedVault
		liveSubj := "customer.unlinked:" + psp.String() + ":" + liveVault

		eventually(t, func() bool {
			return c.count(t, "incident_items", "type = $2 AND key = $3 AND cleared_at IS NULL", incidents.OrphanUnplaced, "transaction:"+settledSale.TransactionID) == 1 &&
				c.count(t, "incident_items", "type = $2 AND key = $3 AND cleared_at IS NULL", incidents.OrphanUnplaced, "subscription:"+liveSchedule) == 1
		}, 2*time.Minute, 100*time.Millisecond, "history and roster walk both settle their unlinked-vault facts")

		// Declined-only unlinked vault creates no orphan incident or item;
		// vault B keeps only its settled sale and drops its decline.
		require.Zero(t, c.count(t, "incidents", "type = $2 AND subject = $3", incidents.OrphanUnplaced, declinedSubj), "declined-only unlinked vault opens no incident")
		require.Zero(t, c.count(t, "incident_items", "type = $2 AND key = $3", incidents.OrphanUnplaced, "transaction:"+declinedSale.TransactionID))
		require.Zero(t, c.count(t, "incident_items", "type = $2 AND key = $3", incidents.OrphanUnplaced, "transaction:"+settledDecline.TransactionID), "declined attempt on unlinked vault is not kept")

		// Historical transaction-only vault B is low severity and needs no person;
		// live roster schedule vault C is high severity and needs a person.
		var settledSev, liveSev string
		var settledNeeds, liveNeeds bool
		incTable := booksTable(c.a.world, "incidents")
		require.NoError(t, c.a.pool.QueryRow(t.Context(),
			"SELECT severity, needs_person FROM "+incTable+" WHERE merchant_id=$1 AND type=$2 AND subject=$3 AND state='open'",
			c.a.alpha.MerchantID().UUID(), incidents.OrphanUnplaced, settledSubj).Scan(&settledSev, &settledNeeds))
		require.Equal(t, "low", settledSev)
		require.False(t, settledNeeds)

		require.NoError(t, c.a.pool.QueryRow(t.Context(),
			"SELECT severity, needs_person FROM "+incTable+" WHERE merchant_id=$1 AND type=$2 AND subject=$3 AND state='open'",
			c.a.alpha.MerchantID().UUID(), incidents.OrphanUnplaced, liveSubj).Scan(&liveSev, &liveNeeds))
		require.Equal(t, "high", liveSev)
		require.True(t, liveNeeds)

		// Actionable list (needs_person=true) includes the live roster orphan
		// and excludes the historical transaction-only vault; full list orders
		// high before low.
		needing, err := invoke[*billing.ListPage[billing.Incident]](t.Context(), c.a.alpha, "ListIncidents", billing.IncidentListParams{
			Type: incidents.OrphanUnplaced, NeedsPerson: true, PageRequest: billing.PageRequest{Limit: 50},
		})
		require.NoError(t, err)
		require.Len(t, needing.Items, 1)
		require.Equal(t, liveSubj, needing.Items[0].Subject)
		require.Equal(t, "high", needing.Items[0].Severity)

		all, err := invoke[*billing.ListPage[billing.Incident]](t.Context(), c.a.alpha, "ListIncidents", billing.IncidentListParams{
			Type: incidents.OrphanUnplaced, PageRequest: billing.PageRequest{Limit: 50},
		})
		require.NoError(t, err)
		require.Len(t, all.Items, 2)
		require.Equal(t, liveSubj, all.Items[0].Subject, "live roster orphan ranks ahead of historical transaction backfill")
		require.Equal(t, settledSubj, all.Items[1].Subject)

		// Simulate pre-upgrade rows: vault B stuck at high/needs_person with an
		// extra legacy failed transaction item, plus a failed-only legacy vault.
		legacyFailedVault := "legacy-failed-vault-999"
		legacyFailedSubj := "customer.unlinked:" + psp.String() + ":" + legacyFailedVault
		legacyFailedBody := `{"orphan":"transaction","rail":"nmi","ref":"tx_legacy_fail","cause":"` + legacyFailedSubj + `","vault":"` + legacyFailedVault + `","transaction":{"TransactionID":"tx_legacy_fail","Condition":"failed","Actions":[{"ActionType":"sale","Success":"0","Amount":"23.00","Date":"20261001120000"}]}}`
		var settledID uuid.UUID
		require.NoError(t, c.a.pool.QueryRow(t.Context(),
			"UPDATE "+incTable+" SET severity='high', needs_person=true WHERE merchant_id=$1 AND type=$2 AND subject=$3 RETURNING id",
			c.a.alpha.MerchantID().UUID(), incidents.OrphanUnplaced, settledSubj).Scan(&settledID))
		itemTable := booksTable(c.a.world, "incident_items")
		_, err = c.a.pool.Exec(t.Context(),
			"INSERT INTO "+itemTable+" (incident_id, merchant_id, type, key, body, last_seen_at) VALUES ($1, $2, $3, $4, $5::jsonb, now())",
			settledID, c.a.alpha.MerchantID().UUID(), incidents.OrphanUnplaced, "transaction:tx_legacy_fail_on_b", legacyFailedBody)
		require.NoError(t, err)

		var legacyID uuid.UUID
		require.NoError(t, c.a.pool.QueryRow(t.Context(),
			"INSERT INTO "+incTable+" (merchant_id, type, rail, psp_id, subject, severity, state, needs_person) VALUES ($1, $2, 'nmi', $3, $4, 'high', 'open', true) RETURNING id",
			c.a.alpha.MerchantID().UUID(), incidents.OrphanUnplaced, psp, legacyFailedSubj).Scan(&legacyID))
		_, err = c.a.pool.Exec(t.Context(),
			"INSERT INTO "+itemTable+" (incident_id, merchant_id, type, key, body, last_seen_at) VALUES ($1, $2, $3, $4, $5::jsonb, now())",
			legacyID, c.a.alpha.MerchantID().UUID(), incidents.OrphanUnplaced, "transaction:tx_legacy_fail", legacyFailedBody)
		require.NoError(t, err)

		// hold_recheck prunes legacy failed unlinked-vault transactions and
		// downgrades transaction-only unlinked-vault incidents without touching
		// the live roster schedule orphan.
		runRegistered(t, fleet, "openrails.hold_recheck", 1)

		require.Equal(t, 1, c.count(t, "incidents", "id = $2 AND state = 'resolved'", legacyID), "failed-only legacy vault resolves once its failed item prunes")
		require.Equal(t, 1, c.count(t, "incident_items", "incident_id = $2 AND key = 'transaction:tx_legacy_fail_on_b' AND cleared_at IS NOT NULL", settledID), "legacy failed item on vault B clears")
		require.Equal(t, 1, c.count(t, "incident_items", "incident_id = $2 AND key = $3 AND cleared_at IS NULL", settledID, "transaction:"+settledSale.TransactionID), "settled sale on vault B stays kept")
		require.NoError(t, c.a.pool.QueryRow(t.Context(),
			"SELECT severity, needs_person FROM "+incTable+" WHERE id = $1", settledID).Scan(&settledSev, &settledNeeds))
		require.Equal(t, "low", settledSev, "vault B downgrades back to low")
		require.False(t, settledNeeds, "vault B no longer asks a person")
		require.NoError(t, c.a.pool.QueryRow(t.Context(),
			"SELECT severity, needs_person FROM "+incTable+" WHERE merchant_id=$1 AND type=$2 AND subject=$3 AND state='open'",
			c.a.alpha.MerchantID().UUID(), incidents.OrphanUnplaced, liveSubj).Scan(&liveSev, &liveNeeds))
		require.Equal(t, "high", liveSev, "live roster schedule stays high")
		require.True(t, liveNeeds, "live roster schedule still needs a person")
	})
}

// A schedule NMI's history names on a known customer's vault that the import
// did not declare lands from NMI's own record, with its charges.
func TestUndeclaredScheduleLands(t *testing.T) {
	t.Run("OR-J60-S15/a-schedule-the-history-names-on-a-members-vault-lands-from-nmis-record-with-its-charges", func(t *testing.T) {
		c := newClaimWorld(t)
		c.p.core.NameSchedules()
		start := c.now.Add(-120 * claimDay)
		m := c.schedule(t, start, c.now.Add(claimDay))
		vault := c.p.core.Vault(m.vault)
		c.p.core.AddScheduleSale(m.schedule, start)
		c.p.core.DeleteSchedule(m.schedule)
		// The member came back on the same card; legacy recorded only that
		// renewal's approvals, so the import does not declare it.
		again := start.Add(60 * claimDay).Truncate(time.Second)
		later := c.p.core.AddSchedule(nmimock.Schedule{Vault: m.vault, Plan: "weekly", Amount: "10.00", Days: 7, Created: again, NextBilling: again.Add(14 * claimDay)})
		c.p.core.AddScheduleSale(later, again)
		last := c.p.core.AddScheduleSale(later, again.Add(7*claimDay).Truncate(time.Second))
		c.p.core.DeleteSchedule(later)
		require.NoError(t, c.p.persist(t.Context()))
		res, err := c.a.alpha.Merchant().Import(t.Context(), billing.DeclaredBilling{AsOf: c.now, DefaultPSP: billing.PSPRef{Key: "nmi"},
			Customers:      []billing.DeclaredCustomer{{Customer: m.customer}},
			PaymentMethods: []billing.DeclaredPaymentMethod{{SourceID: "card-" + m.vault, Customer: m.customer, Rail: "nmi", RailCustomerRef: m.vault, RailMethodRef: vault.BillingID}},
			Subscriptions: []billing.DeclaredSubscription{{SourceID: "legacy-" + m.schedule, Customer: m.customer, Price: c.price, Rail: "nmi",
				RailSubscriptionID: m.schedule, End: &billing.DeclaredEnd{}}},
		})
		require.NoError(t, err)
		require.Empty(t, res.Blocked, "%v", res.Reasons)

		setWritePosture(t, c.a.world, "readonly", c.a.alpha.MerchantID())
		quietFleet(t, c.a.world)
		eventually(t, func() bool {
			return c.count(t, "subscriptions", "rail_subscription_id = $2", later) == 1
		}, 2*time.Minute, 100*time.Millisecond, "the undeclared schedule lands")
		require.Equal(t, 1, c.count(t, "subscriptions", "rail_subscription_id = $2 AND customer_id = $3 AND status = 'ended' AND price_id IS NOT NULL AND end_reason = 'unknown' AND started_at = $4",
			later, m.customer.UUID(), again.UTC().Truncate(24*time.Hour)), "ended at NMI, its start NMI's, why unknown")
		eventually(t, func() bool {
			return c.count(t, "payments", "subscription_id = (SELECT id FROM "+pgx.Identifier{c.a.schema, "subscriptions"}.Sanitize()+" WHERE merchant_id = $1 AND rail_subscription_id = $2) AND amount = 10000000", later) == 2
		}, time.Minute, 100*time.Millisecond, "both its charges are its payments, $10.00 each")
		require.Equal(t, 1, c.count(t, "subscriptions", "rail_subscription_id = $2 AND ended_at BETWEEN $3 AND $4", later, last.At.Add(-time.Second), last.At.Add(time.Second)),
			"NMI states no end: it ended at its last charge")
		require.Zero(t, c.count(t, "incidents", "type = $2 AND subject = $3", incidents.ProviderUnapplied, reconcile.HistoryUnknownSchedule), "nothing is left unrecorded")
		require.Zero(t, c.count(t, "payments", "subscription_id IS NULL"), "no charge of it is a customer payment")
		require.Empty(t, c.p.core.Calls(), "no Direct Post and no v5 write")
	})
	t.Run("OR-J60-S25/a-live-schedule-the-history-names-holds-its-access-from-when-it-is-recorded", func(t *testing.T) {
		c := newClaimWorld(t)
		c.p.core.NameSchedules()
		start := c.now.Add(-120 * claimDay)
		m := c.schedule(t, start, c.now.Add(claimDay))
		vault := c.p.core.Vault(m.vault)
		c.p.core.AddScheduleSale(m.schedule, start)
		c.p.core.DeleteSchedule(m.schedule)
		// The member came back on the same card to a schedule NMI still bills;
		// the import does not declare it, and no source records when its
		// paid period began.
		again := c.now.Add(-10 * claimDay).Truncate(time.Second)
		later := c.p.core.AddSchedule(nmimock.Schedule{Vault: m.vault, Plan: "weekly", Amount: "10.00", Days: 7, Created: again, NextBilling: c.now.Add(4 * claimDay).Truncate(time.Second)})
		c.p.core.AddScheduleSale(later, again)
		c.p.core.AddScheduleSale(later, again.Add(7*claimDay))
		require.NoError(t, c.p.persist(t.Context()))
		res, err := c.a.alpha.Merchant().Import(t.Context(), billing.DeclaredBilling{AsOf: c.now, DefaultPSP: billing.PSPRef{Key: "nmi"},
			Customers:      []billing.DeclaredCustomer{{Customer: m.customer}},
			PaymentMethods: []billing.DeclaredPaymentMethod{{SourceID: "card-" + m.vault, Customer: m.customer, Rail: "nmi", RailCustomerRef: m.vault, RailMethodRef: vault.BillingID}},
			Subscriptions: []billing.DeclaredSubscription{{SourceID: "legacy-" + m.schedule, Customer: m.customer, Price: c.price, Rail: "nmi",
				RailSubscriptionID: m.schedule, End: &billing.DeclaredEnd{}}},
		})
		require.NoError(t, err)
		require.Empty(t, res.Blocked, "%v", res.Reasons)

		setWritePosture(t, c.a.world, "readonly", c.a.alpha.MerchantID())
		quietFleet(t, c.a.world)
		eventually(t, func() bool {
			return c.count(t, "subscriptions", "rail_subscription_id = $2 AND status = 'active' AND provider_read_at IS NOT NULL", later) == 1
		}, 2*time.Minute, 100*time.Millisecond, "the undeclared live schedule lands")

		// Its window starts from NMI's latest paid renewal in the current
		// cycle rather than fabricating sync time.
		var started time.Time
		require.NoError(t, c.a.pool.QueryRow(t.Context(), "SELECT started_at FROM "+pgx.Identifier{c.a.schema, "subscriptions"}.Sanitize()+" WHERE merchant_id = $1 AND rail_subscription_id = $2",
			c.a.alpha.MerchantID().UUID(), later).Scan(&started), "its subscription states a start")
		require.True(t, started.Equal(again.UTC().Truncate(24*time.Hour)), "its start is NMI's: %s", started)
		expectedPeriodStart := again.Add(7 * claimDay).UTC()
		windows, err := invoke[*billing.ListPage[billing.EntitlementGrant]](t.Context(), c.a.alpha, "ListEntitlementGrants", billing.EntitlementGrantListParams{CustomerIDs: []billing.CustomerID{m.customer}, LiveOnly: true})
		require.NoError(t, err)
		paid := 0
		for _, w := range windows.Items {
			if w.SourceType == billing.EntitlementGrantSourceSubscription {
				paid++
				require.True(t, w.StartsAt.Equal(expectedPeriodStart), "current paid period start comes from NMI's charge (%s), not sync time: %s", expectedPeriodStart, w.StartsAt)
			}
		}
		require.Equal(t, 1, paid)
		require.True(t, entitled(t, c.a.alpha, m.customer, "nmi:member"))
		tenure, err := invoke[*billing.AccessTenure](t.Context(), c.a.alpha, "GetAccessTenure", m.customer, billing.GetAccessTenureParams{Entitlements: []string{"nmi:member"}})
		require.NoError(t, err)
		_, counted := tenure.Seconds["nmi:member"]
		require.True(t, counted, "its tenure counts from when it was recorded")
	})
}

// A live imported subscription that names no card and no schedule terms
// takes both from its NMI read: the vault's card, and NMI's recurring terms.
func TestReadLinksCardAndAcceptsTerms(t *testing.T) {
	t.Run("OR-J60-S19/a-live-imported-subscription-takes-its-vaults-card-and-nmis-terms-from-its-read", func(t *testing.T) {
		c := newClaimWorld(t)
		start := c.now.Add(-20 * claimDay)
		m := c.schedule(t, start, c.now.Add(2*claimDay))
		c.p.core.AddScheduleSale(m.schedule, start)
		// The book names the member's schedule and nothing of its card or terms.
		res := c.post(t, billing.DeclaredBilling{Customers: []billing.DeclaredCustomer{{Customer: m.customer}},
			Subscriptions: []billing.DeclaredSubscription{c.subscription(m, "legacy-"+m.schedule, nil)}})
		require.Empty(t, res.Blocked, "%v", res.Reasons)
		id := uuid.UUID(onlySubscription(t, c.a.alpha, m.customer).ID)
		require.Equal(t, 1, c.count(t, "subscriptions", "id = $2 AND payment_method_id IS NULL", id))
		require.Zero(t, c.count(t, "subscriptions", "id = $2 AND terms_source IS NOT NULL", id))

		setWritePosture(t, c.a.world, "readonly", c.a.alpha.MerchantID())
		quietFleet(t, c.a.world)
		eventually(t, func() bool {
			return c.count(t, "subscriptions", "id = $2 AND payment_method_id IS NOT NULL", id) == 1
		}, 2*time.Minute, 100*time.Millisecond, "the read links the card the schedule bills")
		require.Equal(t, 1, c.count(t, "payment_methods", "customer_id = $2 AND rail_customer_ref = $3 AND card_last4 = '4242' AND id = (SELECT payment_method_id FROM "+
			pgx.Identifier{c.a.schema, "subscriptions"}.Sanitize()+" WHERE merchant_id = $1 AND id = $4)", m.customer.UUID(), m.vault, id), "the vault's card, as NMI holds it")
		eventually(t, func() bool {
			return c.count(t, "subscriptions", "id = $2 AND terms_source IS NOT NULL", id) == 1
		}, time.Minute, 100*time.Millisecond, "NMI's recurring terms are accepted")
		require.Empty(t, c.p.core.Calls(), "no Direct Post and no v5 write")
	})
	t.Run("OR-J60-S58/an-agreement-write-failure-rolls-back-the-card-and-keeps-the-full-read-due", func(t *testing.T) {
		c := newClaimWorld(t)
		start := c.now.Add(-5 * claimDay)
		m := c.schedule(t, start, c.now.Add(2*claimDay))
		sale := c.p.core.AddScheduleSale(m.schedule, start)
		book := c.post(t, billing.DeclaredBilling{Customers: []billing.DeclaredCustomer{{Customer: m.customer}},
			Subscriptions: []billing.DeclaredSubscription{c.subscription(m, "legacy-"+m.schedule, nil)}})
		require.Empty(t, book.Blocked, "%v", book.Reasons)
		id := onlySubscription(t, c.a.alpha, m.customer).ID.UUID()
		mid := c.a.alpha.MerchantID()
		psp := pspIDOf(t, c.a.alpha, "nmi").UUID()
		mandates := pgx.Identifier{c.a.schema, "mandates"}.Sanitize()
		fn := pgx.Identifier{c.a.schema, "refuse_read_agreement"}.Sanitize()
		_, err := c.a.pool.Exec(t.Context(), "CREATE FUNCTION "+fn+"() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'critical agreement write failure'; END $$; "+
			"CREATE TRIGGER refuse_read_agreement BEFORE INSERT ON "+mandates+" FOR EACH ROW EXECUTE FUNCTION "+fn+"()")
		require.NoError(t, err)
		_, err = c.a.pool.Exec(t.Context(), "UPDATE "+pgx.Identifier{c.a.schema, "psp_reads"}.Sanitize()+" SET attempts = 9 WHERE merchant_id = $1 AND subscription_id = $2", mid.UUID(), id)
		require.NoError(t, err)

		v := worldVerifier(c.a.world)
		_, err = v.ReadQueued(t.Context(), mid, psp)
		require.NoError(t, err)
		require.Equal(t, 1, c.count(t, "psp_reads", "subscription_id = $2 AND 'import' = ANY(reasons) AND attempts = 10 AND last_error LIKE '%critical agreement write failure%'", id))
		require.Equal(t, 1, c.count(t, "subscriptions", "id = $2 AND payment_method_id IS NULL AND provider_read_at IS NULL", id))
		require.Zero(t, c.count(t, "payment_methods", "rail_customer_ref = $2", m.vault))

		_, err = c.a.pool.Exec(t.Context(), "DROP TRIGGER refuse_read_agreement ON "+mandates)
		require.NoError(t, err)
		c.a.clock.Advance(24 * time.Hour)
		_, err = v.ReadQueued(t.Context(), mid, psp)
		require.NoError(t, err)
		require.Equal(t, 1, c.count(t, "subscriptions", "id = $2 AND payment_method_id IS NOT NULL AND provider_read_at IS NOT NULL", id))
		require.Zero(t, c.count(t, "psp_reads", "subscription_id = $2 AND 'import' = ANY(reasons)", id))
		require.Equal(t, 1, c.count(t, "payment_methods", "rail_customer_ref = $2", m.vault))
		require.Equal(t, 1, c.count(t, "mandates", "subscription_id = $2 AND initial_transaction_id = $3", id, sale.TransactionID))
	})
	t.Run("OR-J60-S56/a-receipt-replayed-when-nmis-terms-are-accepted-records-its-approved-attempt", func(t *testing.T) {
		c := newClaimWorld(t)
		start := c.now.Add(-20 * claimDay)
		m := c.schedule(t, start, c.now.Add(2*claimDay))
		c.p.core.AddScheduleSale(m.schedule, start)
		declared := c.subscription(m, "legacy-"+m.schedule, nil)
		declared.StartedAt = &start
		res := c.post(t, billing.DeclaredBilling{Customers: []billing.DeclaredCustomer{{Customer: m.customer}},
			Subscriptions: []billing.DeclaredSubscription{declared}})
		require.Empty(t, res.Blocked, "%v", res.Reasons)
		sub := onlySubscription(t, c.a.alpha, m.customer)
		id := uuid.UUID(sub.ID)
		require.Zero(t, c.count(t, "subscriptions", "id = $2 AND terms_source IS NOT NULL", id))

		sale := c.p.core.AddScheduleSale(m.schedule, start.Add(7*claimDay))
		require.NoError(t, c.p.persist(t.Context()))

		mid := c.a.alpha.MerchantID()
		rt := internalengine.Graph(c.a.world.engine).Runtime
		require.NoError(t, rt.DB.RunInMerchantConn(merchant.WithID(t.Context(), mid), func(ctx context.Context) error {
			current, err := subscriptions.NewSubscriptionRepo(rt.DB).GetByID(ctx, id)
			if err != nil {
				return err
			}
			// The receipt arrives at the apparent renewal boundary without a
			// billed currency. The attempt must wait for the complete read.
			current.CurrentPeriodEndsAt = &sale.At
			_, err = reconcile.BackfillSubscriptionPayments(ctx, rt.DB, current, []reconcile.RemoteTransaction{{
				TransactionID: sale.TransactionID, SubscriptionID: m.schedule, Type: reconcile.TransactionTypeSale,
				Success: true, OccurredAt: sale.At,
			}}, c.now, 180*claimDay)
			var unplaced *reconcile.UnresolvedReceiptError
			require.ErrorAs(t, err, &unplaced)
			require.Equal(t, sale.TransactionID, unplaced.TransactionID)
			return nil
		}))
		require.Zero(t, c.count(t, "payment_attempts", "transaction_id = $2", sale.TransactionID))

		verifier := worldVerifier(c.a.world)
		refresh := &riverjobs.ProviderRefreshWorker{
			Rails: rt.Rails, DB: rt.DB, Config: rt.Config, Clock: c.a.world.clock,
			Merchants: rt.Merchants, DeferDelete: rt.DeferredDeletes, Contacts: rt.Contacts,
			Verifier: verifier, Log: slog.Default(),
		}
		job := &river.Job[riverjobs.ProviderRefreshRequestArgs]{
			JobRow: &rivertype.JobRow{},
			Args:   riverjobs.ProviderRefreshRequestArgs{MerchantID: mid.UUID()},
		}
		refreshed := false
		for range 60 {
			err := refresh.Work(t.Context(), job)
			var snooze *rivertype.JobSnoozeError
			if !errors.As(err, &snooze) {
				require.NoError(t, err)
				refreshed = true
				break
			}
		}
		require.True(t, refreshed, "the provider refresh still snoozes after 60 runs")

		require.Equal(t, 1, c.count(t, "subscriptions", "id = $2 AND terms_source IS NOT NULL", id))
		require.Zero(t, c.count(t, "incidents", "type = $2 AND subject = $3 AND state = 'open'", incidents.PullBillUnresolved, "receipt:"+sale.TransactionID))
		require.Equal(t, 1, c.count(t, "payments", "transaction_id = $2", sale.TransactionID))
		require.Equal(t, 1, c.count(t, "payment_attempts", "transaction_id = $2 AND outcome = 'approved' AND invoice_id IS NOT NULL AND payment_id IS NOT NULL", sale.TransactionID))
	})
}

// The first read of an imported live NMI subscription decides it from NMI's
// record: active in the period NMI's live schedule is in when its last
// attempt was approved, resumed on that period when it was declined, ended
// when NMI deleted its schedule. Each charge is a payment of the cycle it
// began.
func TestFirstRead(t *testing.T) {
	t.Run("OR-J60-S23/a-first-read-dates-a-live-import-from-nmis-schedule-and-its-charges-pay-their-cycles", func(t *testing.T) {
		c := newClaimWorld(t)
		// $10.00 every 45 days, on the membership's product.
		c.p.core.AddPlan(nmimock.Plan{ID: "every45", Name: "Every 45 days", Amount: "10.00", Days: 45})
		weekly, err := invoke[*billing.Price](t.Context(), c.a.alpha, "GetPrice", c.price)
		require.NoError(t, err)
		price, err := invoke[*billing.Price](t.Context(), c.a.alpha, "CreateProviderPrice", billing.CreateProviderPriceParams{ProductID: weekly.ProductID, Key: "nmi-every45", PSP: "nmi", PlanID: "every45", Currency: "USD"})
		require.NoError(t, err)
		// NMI states dates: every instant is a day's start.
		const cycle = 45 * claimDay
		day := c.now.Truncate(claimDay)
		started, next := day.Add(-130*claimDay), day.Add(5*claimDay)
		var book billing.DeclaredBilling
		member := func(name string) claimed {
			vault := c.p.core.AddVault(nmimock.Card{Brand: "visa", Last4: "4242"})
			id := c.p.core.AddSchedule(nmimock.Schedule{Vault: vault, Plan: "every45", Amount: "10.00", Days: 45, Created: started, NextBilling: next, Order: "legacy-" + name})
			m := claimed{customer: billing.CustomerID(uuid.New()), schedule: id, vault: vault, start: started}
			book.Customers = append(book.Customers, billing.DeclaredCustomer{Customer: m.customer})
			book.Subscriptions = append(book.Subscriptions, billing.DeclaredSubscription{SourceID: "legacy-" + name, Customer: m.customer, Price: price.ID, Rail: "nmi", RailSubscriptionID: id})
			return m
		}
		// Ann paid every cycle, the last 40 days ago; Bea's last renewal was
		// declined; NMI records no attempt of Cal's.
		ann, bea, cal := member("ann"), member("bea"), member("cal")
		var paid []nmimock.Sale
		for n := range 3 {
			paid = append(paid, c.p.core.AddScheduleSale(ann.schedule, started.Add(time.Duration(n)*cycle)))
		}
		c.p.core.AddScheduleSale(bea.schedule, started)
		c.p.core.AddScheduleSale(bea.schedule, started.Add(cycle))
		declined := c.p.core.AddScheduleSale(bea.schedule, started.Add(2*cycle))
		c.p.core.EditSale(declined.TransactionID, func(s *nmimock.Sale) { s.Declined = "202" })
		res := c.post(t, book)
		require.Empty(t, res.Blocked, "%v", res.Reasons)

		setWritePosture(t, c.a.world, "readonly", c.a.alpha.MerchantID())
		c.readAll(t, ann, bea, cal)
		eventually(t, func() bool { return c.count(t, "psp_reads", "reasons <> '{unverified}'") == 0 }, time.Minute, 100*time.Millisecond, "each read is decided")

		// Ann is active from NMI's start, in the period NMI's schedule is in:
		// its next charge less one cycle, to that charge.
		annID := onlySubscription(t, c.a.alpha, ann.customer).ID.UUID()
		current := started.Add(2 * cycle)
		require.Equal(t, 1, c.count(t, "subscriptions", "id = $2 AND status = 'active' AND provider_read_at IS NOT NULL AND started_at = $3 AND current_period_starts_at = $4 AND current_period_ends_at = $5",
			annID, started, current, next), "%+v", c.stored(t, ann))
		// Her access is held from the period's start; the product grants its
		// key only from when it was created, now.
		annGrants, err := invoke[*billing.ListPage[billing.EntitlementGrant]](t.Context(), c.a.alpha, "ListEntitlementGrants", billing.EntitlementGrantListParams{CustomerIDs: []billing.CustomerID{ann.customer}})
		require.NoError(t, err)
		annMatches := 0
		wantAnnSource := billing.SubscriptionID(annID).String()
		for _, g := range annGrants.Items {
			if g.SourceType == billing.EntitlementGrantSourceSubscription && g.SourceID == wantAnnSource &&
				g.StartsAt.Equal(current) && (g.EndsAt == nil || !g.EndsAt.Before(next)) && g.RevokedAt == nil {
				annMatches++
			}
		}
		require.Equal(t, 1, annMatches, "her access window is the period NMI's schedule is in")
		for _, at := range []time.Time{c.now, next.Add(-time.Hour)} {
			got, err := c.a.alpha.Entitlements().Check(t.Context(), billing.CheckEntitlementsParams{CustomerID: ann.customer, Entitlements: []string{"nmi:member"}, At: at})
			require.NoError(t, err)
			require.True(t, got.Entitlements["nmi:member"], "entitled through the period at %s", at)
		}
		require.Equal(t, 1, c.count(t, "subscriptions", "id = $2 AND terms_due_at = $3", annID, next), "NMI's terms are accepted from its next charge")
		// Each of her charges is a payment of the cycle it began, $10.00 exactly.
		invoices := pgx.Identifier{c.a.schema, "invoices"}.Sanitize()
		for n, sale := range paid {
			from := started.Add(time.Duration(n) * cycle)
			require.Equal(t, 1, c.count(t, "payments", "transaction_id = $2 AND subscription_id = $3 AND reversal_kind IS NULL AND amount = 10000000 AND currency = 'USD'"+
				" AND invoice_id IN (SELECT id FROM "+invoices+" WHERE merchant_id = $1 AND period_starts_at = $4 AND period_ends_at = $5)", sale.TransactionID, annID, from, from.Add(cycle)),
				"charge %d pays [%s, %s)", n, from, from.Add(cycle))
		}

		// Bea's declined renewal is collected again on that period, her access
		// kept through the case; her approved charges are payments.
		beaID := onlySubscription(t, c.a.alpha, bea.customer).ID.UUID()
		require.Equal(t, 1, c.count(t, "subscriptions", "id = $2 AND status = 'past_due' AND current_period_ends_at = $3", beaID, current),
			"%+v", c.stored(t, bea))
		require.Equal(t, 1, c.count(t, "invoices", "subscription_id = $2 AND period_starts_at = $3 AND status = 'open' AND dunning_resumed_at IS NOT NULL", beaID, current),
			"the resumed case is on its cycle's invoice")
		require.True(t, entitled(t, c.a.alpha, bea.customer, "nmi:member"), "dunning keeps her access")
		require.Equal(t, 2, c.count(t, "payments", "subscription_id = $2 AND reversal_kind IS NULL", beaID), "a decline is no payment")

		// Nothing proves a period of Cal's: read, he waits unconfirmed.
		k := c.stored(t, cal)
		require.Equal(t, "active", k.Status)
		require.Equal(t, "unconfirmed", k.SyncStatus)
		require.Nil(t, k.PeriodEnd)
		require.NotNil(t, k.Read)
		require.Empty(t, c.p.core.Calls(), "no Direct Post and no v5 write")
	})
	t.Run("OR-J60-S24/a-first-read-ends-an-import-whose-schedule-nmi-deleted-and-records-its-charges", func(t *testing.T) {
		c := newClaimWorld(t)
		start := c.now.Truncate(claimDay).Add(-60 * claimDay)
		m := c.schedule(t, start, start.Add(21*claimDay))
		var charges []nmimock.Sale
		for week := range 3 {
			charges = append(charges, c.p.core.AddScheduleSale(m.schedule, start.Add(time.Duration(week)*7*claimDay)))
		}
		c.p.core.DeleteSchedule(m.schedule)
		// The source never learned NMI ended her schedule: it holds her live.
		res := c.post(t, billing.DeclaredBilling{Customers: []billing.DeclaredCustomer{{Customer: m.customer}},
			Subscriptions: []billing.DeclaredSubscription{c.subscription(m, "legacy-"+m.schedule, nil)}})
		require.Empty(t, res.Blocked, "%v", res.Reasons)

		setWritePosture(t, c.a.world, "limited", c.a.alpha.MerchantID())
		armDestructive(t, c.a, true)
		c.readAll(t, m)
		eventually(t, func() bool { return c.stored(t, m).Status == "ended" }, time.Minute, 100*time.Millisecond, "NMI deleted her schedule")
		require.Equal(t, "provider_ended", c.stored(t, m).EndReason, "ended on NMI's word")
		require.False(t, entitled(t, c.a.alpha, m.customer, "nmi:member"), "her access ends with it")
		id := onlySubscription(t, c.a.alpha, m.customer).ID.UUID()
		invoices := pgx.Identifier{c.a.schema, "invoices"}.Sanitize()
		for _, sale := range charges {
			require.Equal(t, 1, c.count(t, "payments", "transaction_id = $2 AND subscription_id = $3 AND reversal_kind IS NULL AND amount = 10000000"+
				" AND invoice_id IN (SELECT id FROM "+invoices+" WHERE merchant_id = $1 AND period_starts_at = $4 AND period_ends_at = $5)", sale.TransactionID, id, sale.At, sale.At.Add(7*claimDay)),
				"%s pays the week it began", sale.TransactionID)
		}
		require.Empty(t, c.p.core.Calls(), "NMI ended it: nothing is written to NMI")
	})
}

// Once a day each armed NMI PSP's new transactions are read forward from its
// mark in date windows and recorded, writing nothing to NMI.
func TestDailyTransactionsRead(t *testing.T) {
	t.Run("OR-J60-S21/the-daily-read-records-a-renewal-nmi-took-since-the-last-read", func(t *testing.T) {
		c := newClaimWorld(t)
		start := c.now.Add(-20 * claimDay)
		m := c.schedule(t, start, c.now.Add(2*claimDay))
		res := c.post(t, billing.DeclaredBilling{Customers: []billing.DeclaredCustomer{{Customer: m.customer}},
			Subscriptions: []billing.DeclaredSubscription{c.subscription(m, "legacy-"+m.schedule, nil)}})
		require.Empty(t, res.Blocked, "%v", res.Reasons)
		id := uuid.UUID(onlySubscription(t, c.a.alpha, m.customer).ID)

		setWritePosture(t, c.a.world, "readonly", c.a.alpha.MerchantID())
		fleet := quietFleet(t, c.a.world)
		eventually(t, func() bool {
			return c.count(t, "psp_sync_state", "transactions_watermark_at IS NOT NULL") == 1
		}, 2*time.Minute, 100*time.Millisecond, "the bootstrap marks where the daily read begins")

		// NMI renews the member after the read began.
		c.a.clock.Advance(2 * time.Hour)
		renewal := c.p.core.AddScheduleSale(m.schedule, c.a.clock.Now().Add(-time.Hour).Truncate(time.Second))
		require.NoError(t, c.p.persist(t.Context()))
		searches := len(c.p.core.Searches())
		runRegistered(t, fleet, "openrails.psp_transactions", 1)
		settle(t, fleet, "openrails.psp_transactions")
		eventually(t, func() bool {
			return c.count(t, "payments", "transaction_id = $2 AND subscription_id = $3 AND amount = 10000000 AND reversal_kind IS NULL", renewal.TransactionID, id) == 1
		}, time.Minute, 100*time.Millisecond, "the renewal is the member's payment, $10.00 exactly")

		for _, form := range c.p.core.Searches()[searches:] {
			require.Empty(t, form.Get("customer_vault_id"), "no vault is searched")
			require.NotEmpty(t, form.Get("start_date"), "the read is a date window from its mark")
		}
		require.Empty(t, c.p.core.Calls(), "no Direct Post and no v5 write")
	})
}

// recordOf matches NMI's v5 read of schedule's own record.
func recordOf(schedule string) func(*http.Request) bool {
	return func(r *http.Request) bool {
		return r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/subscriptions/"+schedule)
	}
}

// A read waiting out NMI's rate-limit backoff in process ends with its job's
// context: the fleet stops within its timeout and the read stays due.
func TestReadShutdown(t *testing.T) {
	t.Run("OR-J60-S40/a-read-waiting-out-nmis-backoff-ends-with-its-job-and-the-fleet-stops-in-time", func(t *testing.T) {
		c := newClaimWorld(t)
		start := c.now.Add(-20 * claimDay)
		m := c.schedule(t, start, c.now.Add(2*claimDay))
		c.p.core.AddScheduleSale(m.schedule, start)
		// The fleet runs before the book lands, the PSP's catch-up done: the
		// book's run is the PSP's one reads job.
		fleet := quietFleet(t, c.a.world)
		catchUpsSettled(t, fleet)

		// NMI answers the schedule's record with a 429 naming 25 seconds,
		// within the read wait: the read waits it out in process.
		c.p.core.TooManyRequests(recordOf(m.schedule), 1, 25*time.Second)
		mark := len(c.p.core.Arrivals())
		res := c.post(t, billing.DeclaredBilling{Customers: []billing.DeclaredCustomer{{Customer: m.customer}},
			Subscriptions: []billing.DeclaredSubscription{c.subscription(m, "legacy-"+m.schedule, nil)}})
		require.Empty(t, res.Blocked, "%v", res.Reasons)
		id := uuid.UUID(onlySubscription(t, c.a.alpha, m.customer).ID)
		eventually(t, func() bool {
			return slices.ContainsFunc(c.p.core.Arrivals()[mark:], func(a nmimock.Arrival) bool { return a.Fault })
		}, time.Minute, 20*time.Millisecond, "the reads job asks NMI for the schedule's record")
		// The 429 reaches the read, which backs the account off and waits. The
		// landing's unverified notice may wake the job once it runs: that
		// follow-up run (After != 0) only checks, each second, that this one reads.
		time.Sleep(time.Second)
		running, err := fleet.JobList(t.Context(), river.NewJobListParams().Kinds("openrails.psp_reads").States(rivertype.JobStateRunning))
		require.NoError(t, err)
		held := 0
		for _, job := range running.Jobs {
			var args jobargs.PSPReadsArgs
			require.NoError(t, json.Unmarshal(job.EncodedArgs, &args))
			if args.After == 0 {
				held++
			}
		}
		require.Equal(t, 1, held, "the reads job is held in the backoff")

		stop, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		require.NoError(t, fleet.StopAndCancel(stop), "the held read ends with its job's context, long before the backoff does")
		require.Nil(t, c.stored(t, m).Read, "nothing was read")
		require.Equal(t, 1, c.count(t, "psp_reads", "subscription_id = $2 AND 'import' = ANY(reasons) AND attempts = 0 AND last_error IS NULL", id), "a shutdown is no failed read: the row stays due")
	})
}

// One run reads a PSP at a time: a run of its reads job that begins while
// another reads waits for it, though its job was queued first.
func TestOneReadsRun(t *testing.T) {
	t.Run("OR-J60-S43/a-reads-run-that-begins-while-another-reads-the-psp-waits-for-it", func(t *testing.T) {
		c := newClaimWorld(t)
		m := c.schedule(t, c.now.Add(-20*claimDay), c.now.Add(2*claimDay))
		fleet := quietFleet(t, c.a.world)
		catchUpsSettled(t, fleet)
		// A run queued again, with no other waiting, sleeps as the PSP's job
		// until a later row is due.
		asleep, err := fleet.Insert(t.Context(), jobargs.PSPReadsArgs{MerchantID: c.a.alpha.MerchantID().UUID(), PSPID: pspIDOf(t, c.a.alpha, "nmi").UUID(), After: 1},
			&river.InsertOpts{ScheduledAt: riverNow(fleet).Add(time.Hour)})
		require.NoError(t, err)

		// The book's run, queued after it, asks NMI for the schedule's record,
		// which NMI holds.
		held := c.p.core.Hold(recordOf(m.schedule), nmimock.HoldRequest)
		t.Cleanup(held.Release)
		mark := len(c.p.core.Arrivals())
		res := c.post(t, billing.DeclaredBilling{Customers: []billing.DeclaredCustomer{{Customer: m.customer}},
			Subscriptions: []billing.DeclaredSubscription{c.subscription(m, "legacy-"+m.schedule, nil)}})
		require.Empty(t, res.Blocked, "%v", res.Reasons)
		select {
		case <-held.Arrived():
		case <-time.After(time.Minute):
			t.Fatal("the book's run asks NMI for the schedule's record")
		}

		// The sleeping run wakes while the book's run reads: it waits.
		_, err = fleet.JobRetry(t.Context(), asleep.Job.ID)
		require.NoError(t, err)
		eventually(t, func() bool {
			job, err := fleet.JobGet(t.Context(), asleep.Job.ID)
			var meta struct {
				Snoozes int64 `json:"snoozes"`
			}
			return err == nil && json.Unmarshal(job.Metadata, &meta) == nil && meta.Snoozes > 0
		}, 30*time.Second, 20*time.Millisecond, "the run that begins while another reads waits for it")
		records := 0
		for _, a := range c.p.core.Arrivals()[mark:] {
			if a.Method == http.MethodGet && strings.HasSuffix(a.Path, "/subscriptions/"+m.schedule) {
				records++
			}
		}
		require.Equal(t, 1, records, "NMI is asked for the record by the run reading alone")

		held.Release()
		eventually(t, func() bool { return c.stored(t, m).Read != nil }, time.Minute, 50*time.Millisecond, "the book's run reads the schedule")
	})
}

func TestUnacceptedImportedNMISchedules(t *testing.T) {
	t.Run("OR-J60-S50/imported-paused-and-readonly-ended-nmi-schedules-record-history-without-unresolved-bills", func(t *testing.T) {
		c := newClaimWorld(t)
		start := c.now.Add(-90 * claimDay).Truncate(time.Second)
		midSale := start.Add(7 * claimDay)
		recentSale := c.now.Add(-2 * claimDay).Truncate(time.Second)
		futureNext := c.now.Add(14 * claimDay).Truncate(time.Second)

		// 1. Deleted schedule imported as live under readonly posture.
		ended := c.schedule(t, start, futureNext)
		c.p.core.AddScheduleSale(ended.schedule, start)
		c.p.core.AddScheduleSale(ended.schedule, midSale)
		c.p.core.DeleteSchedule(ended.schedule)

		// 2. Externally paused schedule with two old approved sales (paid_through <= now).
		pausedPaid := c.schedule(t, start, futureNext)
		c.p.core.AddScheduleSale(pausedPaid.schedule, start)
		c.p.core.AddScheduleSale(pausedPaid.schedule, midSale)
		c.p.core.EditSchedule(pausedPaid.schedule, func(s *nmimock.Schedule) { s.Paused = true })

		// 3. Externally paused schedule whose last attempt was a decline (paid_through <= now).
		pausedDeclined := c.schedule(t, start, futureNext)
		c.p.core.AddScheduleSale(pausedDeclined.schedule, start)
		c.p.core.AddSale(nmimock.Sale{
			Vault: pausedDeclined.vault, ScheduleID: pausedDeclined.schedule, Amount: "10.00",
			Declined: "202", DeclineText: "Insufficient funds", At: midSale,
		})
		c.p.core.EditSchedule(pausedDeclined.schedule, func(s *nmimock.Schedule) { s.Paused = true })

		// 4. Externally paused schedule with a recent approved sale (paid_through > now)
		// and a meaningless rolling future next_billing_at.
		pausedRecent := c.schedule(t, recentSale, futureNext)
		c.p.core.AddScheduleSale(pausedRecent.schedule, recentSale)
		c.p.core.EditSchedule(pausedRecent.schedule, func(s *nmimock.Schedule) { s.Paused = true })

		book := billing.DeclaredBilling{
			Customers: []billing.DeclaredCustomer{
				{Customer: ended.customer},
				{Customer: pausedPaid.customer},
				{Customer: pausedDeclined.customer},
				{Customer: pausedRecent.customer},
			},
			Subscriptions: []billing.DeclaredSubscription{
				c.subscription(ended, "legacy-"+ended.schedule, nil),
				c.subscription(pausedPaid, "legacy-"+pausedPaid.schedule, nil),
				c.subscription(pausedDeclined, "legacy-"+pausedDeclined.schedule, nil),
				c.subscription(pausedRecent, "legacy-"+pausedRecent.schedule, nil),
			},
		}
		res := c.post(t, book)
		require.Empty(t, res.Blocked, "%v", res.Reasons)

		setWritePosture(t, c.a.world, "readonly", c.a.alpha.MerchantID())
		require.NoError(t, c.p.persist(t.Context()))

		mid := c.a.alpha.MerchantID()
		psp := pspIDOf(t, c.a.alpha, "nmi").UUID()
		verifier := worldVerifier(c.a.world)
		drainReads(t, verifier, mid, psp)

		endedSub := onlySubscription(t, c.a.alpha, ended.customer)
		pausedPaidSub := onlySubscription(t, c.a.alpha, pausedPaid.customer)
		pausedDeclinedSub := onlySubscription(t, c.a.alpha, pausedDeclined.customer)
		pausedRecentSub := onlySubscription(t, c.a.alpha, pausedRecent.customer)

		// Under readonly posture and destructive_armed=false, the verified
		// deleted schedule ends locally immediately (zero billing.actions rows),
		// its two historical sales are recorded, and zero pull.bill.unresolved open.
		require.Equal(t, billing.SubscriptionEnded, endedSub.Status)
		require.Zero(t, c.count(t, "actions", "subscription_id = $2", endedSub.ID.UUID()))
		require.Equal(t, 2, c.count(t, "payments", "subscription_id = $2 AND reversal_kind IS NULL", endedSub.ID.UUID()))

		// Owner decision (2026-12-12): externally paused schedules with
		// paid_through <= now reconcile cleanly to ended (provider_ended) at
		// their settled paid_through, record their pre-pause sales as history,
		// queue provider_cancel cleanup (held under readonly), and clear psp_reads.
		require.Equal(t, billing.SubscriptionEnded, pausedPaidSub.Status)
		require.Nil(t, pausedPaidSub.DunningState)
		require.NotNil(t, pausedPaidSub.EndReason)
		require.Equal(t, billing.EndReasonProviderEnded, *pausedPaidSub.EndReason)
		require.NotNil(t, pausedPaidSub.EndedAt)
		require.True(t, midSale.Add(7*claimDay).Equal(*pausedPaidSub.EndedAt), "got %s want %s", *pausedPaidSub.EndedAt, midSale.Add(7*claimDay))
		require.Equal(t, "verified", subscriptionReadState(t, c.a.world, pausedPaidSub.ID))
		require.Equal(t, 2, c.count(t, "payments", "subscription_id = $2 AND reversal_kind IS NULL", pausedPaidSub.ID.UUID()))
		require.Equal(t, 1, c.count(t, "actions", "subscription_id = $2 AND intent_type = 'provider_cancel'", pausedPaidSub.ID.UUID()))

		require.Equal(t, billing.SubscriptionEnded, pausedDeclinedSub.Status)
		require.Nil(t, pausedDeclinedSub.DunningState)
		require.NotNil(t, pausedDeclinedSub.EndReason)
		require.Equal(t, billing.EndReasonProviderEnded, *pausedDeclinedSub.EndReason)
		require.NotNil(t, pausedDeclinedSub.EndedAt)
		require.True(t, start.Add(7*claimDay).Equal(*pausedDeclinedSub.EndedAt), "got %s want %s", *pausedDeclinedSub.EndedAt, start.Add(7*claimDay))
		require.Equal(t, "verified", subscriptionReadState(t, c.a.world, pausedDeclinedSub.ID))
		require.Equal(t, 1, c.count(t, "payments", "subscription_id = $2 AND reversal_kind IS NULL", pausedDeclinedSub.ID.UUID()))
		require.Equal(t, 1, c.count(t, "actions", "subscription_id = $2 AND intent_type = 'provider_cancel'", pausedDeclinedSub.ID.UUID()))

		// Externally paused schedule with paid_through > now stays active with
		// cancel_at_period_end through settled paid_through (ignoring rolling
		// futureNext) and queues provider_cancel cleanup.
		require.Equal(t, billing.SubscriptionActive, pausedRecentSub.Status)
		require.True(t, pausedRecentSub.CancelAtPeriodEnd)
		require.NotNil(t, pausedRecentSub.EndReason)
		require.Equal(t, billing.EndReasonProviderEnded, *pausedRecentSub.EndReason)
		require.NotNil(t, pausedRecentSub.CurrentPeriodStartsAt)
		require.True(t, recentSale.Equal(*pausedRecentSub.CurrentPeriodStartsAt))
		require.NotNil(t, pausedRecentSub.CurrentPeriodEndsAt)
		wantRecentEnd := recentSale.Add(7 * claimDay)
		require.True(t, wantRecentEnd.Equal(*pausedRecentSub.CurrentPeriodEndsAt), "must use paid_through %s, not rolling %s (got %s)", wantRecentEnd, futureNext, *pausedRecentSub.CurrentPeriodEndsAt)
		require.Equal(t, "verified", subscriptionReadState(t, c.a.world, pausedRecentSub.ID))
		require.Equal(t, 1, c.count(t, "actions", "subscription_id = $2 AND intent_type = 'provider_cancel'", pausedRecentSub.ID.UUID()))

		require.Zero(t, c.count(t, "incident_items", "type = $2 AND cleared_at IS NULL AND body->>'reason' = 'the provider''s schedule is paused'", incidents.SubscriptionTerms),
			"reconciled paused schedules must not leave unproven:paused findings open")
		require.Zero(t, c.count(t, "incidents", "type = $2 AND state = 'open'", incidents.PullBillUnresolved), "no pull.bill.unresolved during full read")
		require.Zero(t, c.count(t, "incident_items", "type = $2 AND cleared_at IS NULL", incidents.ProviderUnapplied), "paused schedules must not become psp_read_unreadable")

		// Deeper psp_history backfill seeing another historical sale on the
		// readonly-ended and paused schedules must record them cleanly with
		// zero unresolved bills.
		laterHistory := midSale.Add(7 * claimDay)
		c.p.core.AddScheduleSale(ended.schedule, laterHistory)
		c.p.core.AddScheduleSale(pausedPaid.schedule, laterHistory)
		require.NoError(t, c.p.persist(t.Context()))
		readHistory(t, verifier, mid, psp)
		require.Equal(t, 3, c.count(t, "payments", "subscription_id = $2 AND reversal_kind IS NULL", endedSub.ID.UUID()), "psp_history places historical sale on readonly-ended schedule")
		require.Equal(t, 3, c.count(t, "payments", "subscription_id = $2 AND reversal_kind IS NULL", pausedPaidSub.ID.UUID()), "psp_history places historical sale on paused schedule")
		require.Zero(t, c.count(t, "incidents", "type = $2 AND state = 'open'", incidents.PullBillUnresolved), "no pull.bill.unresolved during psp_history")
	})
}

// A PSP's stale episode ends only once every live subscription's read has
// settled: a read that failed to record, due or not, holds it open.
func TestReadCompletion(t *testing.T) {
	t.Run("OR-J60-S59/a-hot-window-settlement-failure-keeps-the-episode-open-until-its-read-settles", func(t *testing.T) {
		c := newClaimWorld(t)
		start := c.now.Add(-20 * claimDay)
		m := c.schedule(t, start, c.now.Add(2*claimDay))
		for i := range 3 {
			c.p.core.AddScheduleSale(m.schedule, start.Add(time.Duration(i)*7*claimDay))
		}
		declared := c.subscription(m, "legacy-"+m.schedule, nil)
		declared.StartedAt = &start
		book := c.post(t, billing.DeclaredBilling{Customers: []billing.DeclaredCustomer{{Customer: m.customer}},
			Subscriptions: []billing.DeclaredSubscription{declared}})
		require.Empty(t, book.Blocked, "%v", book.Reasons)
		id := onlySubscription(t, c.a.alpha, m.customer).ID.UUID()
		mid, psp := c.a.alpha.MerchantID(), pspIDOf(t, c.a.alpha, "nmi").UUID()
		subs := pgx.Identifier{c.a.schema, "subscriptions"}.Sanitize()
		// Read and verified, its period is left to the hot window's history,
		// as a bootstrap's streamed read leaves it; that settlement fails.
		v := worldVerifier(c.a.world)
		_, err := v.ReadQueued(t.Context(), mid, psp)
		require.NoError(t, err)
		_, err = c.a.pool.Exec(t.Context(), "UPDATE "+subs+" SET current_period_starts_at = NULL, current_period_ends_at = NULL WHERE merchant_id = $1 AND id = $2", mid.UUID(), id)
		require.NoError(t, err)
		fn := pgx.Identifier{c.a.schema, "refuse_hot_window_period"}.Sanitize()
		_, err = c.a.pool.Exec(t.Context(), "CREATE FUNCTION "+fn+"() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN "+
			"IF OLD.current_period_ends_at IS NULL AND NEW.current_period_ends_at IS NOT NULL THEN RAISE EXCEPTION 'critical settlement failure'; END IF; RETURN NEW; END $$; "+
			"CREATE TRIGGER refuse_hot_window_period BEFORE UPDATE ON "+subs+" FOR EACH ROW EXECUTE FUNCTION "+fn+"()")
		require.NoError(t, err)

		readHistory(t, v, mid, psp)
		require.NoError(t, v.CatchUp(t.Context(), mid, psp))
		require.False(t, pspFreshness(t, c.a.alpha, "nmi").Current, "the episode stays open while the subscription is unsettled")
		require.Equal(t, 1, c.count(t, "subscriptions", "id = $2 AND current_period_ends_at IS NULL", id))
		require.Equal(t, 1, c.count(t, "psp_reads", "subscription_id = $2 AND last_error LIKE '%critical settlement failure%'", id), "the failure waits on the read queue")

		_, err = c.a.pool.Exec(t.Context(), "DROP TRIGGER refuse_hot_window_period ON "+subs)
		require.NoError(t, err)
		c.a.clock.Advance(2 * time.Hour)
		_, err = v.ReadQueued(t.Context(), mid, psp)
		require.NoError(t, err)
		require.Zero(t, c.count(t, "psp_reads", "subscription_id = $2", id), "its read settles it")
		require.Equal(t, 1, c.count(t, "subscriptions", "id = $2 AND current_period_ends_at IS NOT NULL", id))
		require.NoError(t, v.CatchUp(t.Context(), mid, psp))
		f := pspFreshness(t, c.a.alpha, "nmi")
		require.True(t, f.Current, "the episode ends once its reads settle")
		require.NotNil(t, f.CatchUp)
	})
	t.Run("OR-J60-S62/a-hot-window-row-left-unsettled-after-history-is-read-in-full-and-the-episode-ends-once", func(t *testing.T) {
		c := newClaimWorld(t)
		start := c.now.Add(-20 * claimDay)
		members := make([]claimed, 2)
		declared := make([]billing.DeclaredSubscription, 2)
		customers := make([]billing.DeclaredCustomer, 2)
		for i := range members {
			members[i] = c.schedule(t, start, c.now.Add(2*claimDay))
			for k := range 3 {
				c.p.core.AddScheduleSale(members[i].schedule, start.Add(time.Duration(k)*7*claimDay))
			}
			declared[i] = c.subscription(members[i], "legacy-"+members[i].schedule, nil)
			declared[i].StartedAt = &start
			customers[i] = billing.DeclaredCustomer{Customer: members[i].customer}
		}
		book := c.post(t, billing.DeclaredBilling{Customers: customers, Subscriptions: declared})
		require.Empty(t, book.Blocked, "%v", book.Reasons)
		first := onlySubscription(t, c.a.alpha, members[0].customer).ID.UUID()
		second := onlySubscription(t, c.a.alpha, members[1].customer).ID.UUID()
		mid, psp := c.a.alpha.MerchantID(), pspIDOf(t, c.a.alpha, "nmi").UUID()
		subs, reads := pgx.Identifier{c.a.schema, "subscriptions"}.Sanitize(), pgx.Identifier{c.a.schema, "psp_reads"}.Sanitize()
		// The second member's read waits, holding the episode open while the
		// first is read and the PSP's history read to its end.
		_, err := c.a.pool.Exec(t.Context(), "UPDATE "+reads+" SET due_at = $2 WHERE merchant_id = $1 AND subscription_id = $3", mid.UUID(), c.now.Add(3*time.Hour), second)
		require.NoError(t, err)
		v := worldVerifier(c.a.world)
		_, err = v.ReadQueued(t.Context(), mid, psp)
		require.NoError(t, err)
		readHistory(t, v, mid, psp)
		require.False(t, pspFreshness(t, c.a.alpha, "nmi").Current)

		// Past the history, the first member is left without its period.
		_, err = c.a.pool.Exec(t.Context(), "UPDATE "+subs+" SET current_period_starts_at = NULL, current_period_ends_at = NULL WHERE merchant_id = $1 AND id = $2", mid.UUID(), first)
		require.NoError(t, err)
		c.a.clock.Advance(4 * time.Hour)
		_, err = v.ReadQueued(t.Context(), mid, psp)
		require.NoError(t, err)
		require.Zero(t, c.count(t, "psp_reads", "subscription_id = $2", second), "the second member is read")

		require.NoError(t, v.CatchUp(t.Context(), mid, psp))
		require.False(t, pspFreshness(t, c.a.alpha, "nmi").Current, "an unsettled live subscription holds the episode open")
		require.Equal(t, 1, c.count(t, "psp_reads", "subscription_id = $2 AND 'import' = ANY(reasons)", first), "the catch-up queues its full read")
		_, err = v.ReadQueued(t.Context(), mid, psp)
		require.NoError(t, err)
		require.Equal(t, 1, c.count(t, "subscriptions", "id = $2 AND current_period_ends_at IS NOT NULL", first), "its read settles it")
		require.NoError(t, v.CatchUp(t.Context(), mid, psp))
		f := pspFreshness(t, c.a.alpha, "nmi")
		require.True(t, f.Current, "the episode ends")
		require.NotNil(t, f.CatchUp)
		through := f.CatchUp.Through
		c.a.clock.Advance(time.Hour)
		require.NoError(t, v.CatchUp(t.Context(), mid, psp))
		require.True(t, pspFreshness(t, c.a.alpha, "nmi").CatchUp.Through.Equal(through), "it ends once")
	})
	t.Run("OR-J60-S60/a-read-whose-recording-keeps-failing-raises-its-finding-and-keeps-the-psp-stale", func(t *testing.T) {
		c := newClaimWorld(t)
		start := c.now.Add(-5 * claimDay)
		m := c.schedule(t, start, c.now.Add(2*claimDay))
		c.p.core.AddScheduleSale(m.schedule, start)
		book := c.post(t, billing.DeclaredBilling{Customers: []billing.DeclaredCustomer{{Customer: m.customer}},
			Subscriptions: []billing.DeclaredSubscription{c.subscription(m, "legacy-"+m.schedule, nil)}})
		require.Empty(t, book.Blocked, "%v", book.Reasons)
		id := onlySubscription(t, c.a.alpha, m.customer).ID.UUID()
		mid, psp := c.a.alpha.MerchantID(), pspIDOf(t, c.a.alpha, "nmi").UUID()
		mandates := pgx.Identifier{c.a.schema, "mandates"}.Sanitize()
		fn := pgx.Identifier{c.a.schema, "refuse_read_agreement"}.Sanitize()
		_, err := c.a.pool.Exec(t.Context(), "CREATE FUNCTION "+fn+"() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'critical agreement write failure'; END $$; "+
			"CREATE TRIGGER refuse_read_agreement BEFORE INSERT ON "+mandates+" FOR EACH ROW EXECUTE FUNCTION "+fn+"()")
		require.NoError(t, err)
		_, err = c.a.pool.Exec(t.Context(), "UPDATE "+pgx.Identifier{c.a.schema, "psp_reads"}.Sanitize()+" SET attempts = 9 WHERE merchant_id = $1 AND subscription_id = $2", mid.UUID(), id)
		require.NoError(t, err)

		v := worldVerifier(c.a.world)
		_, err = v.ReadQueued(t.Context(), mid, psp)
		require.NoError(t, err)
		require.Equal(t, 1, c.count(t, "psp_reads", "subscription_id = $2 AND attempts = 10 AND last_error LIKE '%critical agreement write failure%'", id), "the read stays queued")
		require.Equal(t, 1, c.count(t, "incident_items", "type = $2 AND key = $3 AND cleared_at IS NULL", incidents.ProviderUnapplied, "subscription:"+id.String()), "its attempts exhausted, the finding is raised")
		require.NoError(t, v.CatchUp(t.Context(), mid, psp))
		require.False(t, pspFreshness(t, c.a.alpha, "nmi").Current, "a read not recorded keeps its PSP stale")

		_, err = c.a.pool.Exec(t.Context(), "DROP TRIGGER refuse_read_agreement ON "+mandates)
		require.NoError(t, err)
		c.a.clock.Advance(25 * time.Hour)
		_, err = v.ReadQueued(t.Context(), mid, psp)
		require.NoError(t, err)
		require.Zero(t, c.count(t, "psp_reads", "subscription_id = $2 AND 'import' = ANY(reasons)", id), "the retry records the read")
		require.Zero(t, c.count(t, "incident_items", "type = $2 AND key = $3 AND cleared_at IS NULL", incidents.ProviderUnapplied, "subscription:"+id.String()), "the recorded read resolves its finding")
	})
	t.Run("OR-J60-S61/a-full-read-whose-decision-fails-leaves-no-read-mark-and-no-caught-up-psp", func(t *testing.T) {
		c := newClaimWorld(t)
		start := c.now.Add(-20 * claimDay)
		m := c.schedule(t, start, c.now.Add(2*claimDay))
		for i := range 3 {
			c.p.core.AddScheduleSale(m.schedule, start.Add(time.Duration(i)*7*claimDay))
		}
		book := c.post(t, billing.DeclaredBilling{Customers: []billing.DeclaredCustomer{{Customer: m.customer}},
			Subscriptions: []billing.DeclaredSubscription{c.subscription(m, "legacy-"+m.schedule, nil)}})
		require.Empty(t, book.Blocked, "%v", book.Reasons)
		id := onlySubscription(t, c.a.alpha, m.customer).ID.UUID()
		mid, psp := c.a.alpha.MerchantID(), pspIDOf(t, c.a.alpha, "nmi").UUID()
		subs := pgx.Identifier{c.a.schema, "subscriptions"}.Sanitize()
		fn := pgx.Identifier{c.a.schema, "refuse_decided_period"}.Sanitize()
		_, err := c.a.pool.Exec(t.Context(), "CREATE FUNCTION "+fn+"() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN "+
			"IF OLD.current_period_ends_at IS NULL AND NEW.current_period_ends_at IS NOT NULL THEN RAISE EXCEPTION 'critical decision failure'; END IF; RETURN NEW; END $$; "+
			"CREATE TRIGGER refuse_decided_period BEFORE UPDATE ON "+subs+" FOR EACH ROW EXECUTE FUNCTION "+fn+"()")
		require.NoError(t, err)

		v := worldVerifier(c.a.world)
		_, err = v.ReadQueued(t.Context(), mid, psp)
		require.NoError(t, err)
		require.Equal(t, 1, c.count(t, "subscriptions", "id = $2 AND provider_read_at IS NULL", id), "a decision that failed leaves no read mark")
		require.Equal(t, 1, c.count(t, "psp_reads", "subscription_id = $2 AND 'import' = ANY(reasons) AND last_error LIKE '%critical decision failure%'", id))
		require.NoError(t, v.CatchUp(t.Context(), mid, psp))
		require.False(t, pspFreshness(t, c.a.alpha, "nmi").Current, "its read, waiting out its backoff, holds the episode open")

		_, err = c.a.pool.Exec(t.Context(), "DROP TRIGGER refuse_decided_period ON "+subs)
		require.NoError(t, err)
		c.a.clock.Advance(2 * time.Hour)
		_, err = v.ReadQueued(t.Context(), mid, psp)
		require.NoError(t, err)
		require.Equal(t, 1, c.count(t, "subscriptions", "id = $2 AND provider_read_at IS NOT NULL AND current_period_ends_at IS NOT NULL", id), "the retry decides and marks it")
		require.Zero(t, c.count(t, "psp_reads", "subscription_id = $2 AND 'import' = ANY(reasons)", id))
		require.NoError(t, v.CatchUp(t.Context(), mid, psp))
		require.True(t, pspFreshness(t, c.a.alpha, "nmi").Current, "the episode ends once the retry settles")
	})
}
