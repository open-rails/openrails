//go:build integration

package critical_test

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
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
		const members = 120
		start := c.now.Add(-60 * claimDay)
		book := billing.DeclaredBilling{}
		var ms []claimed
		for i := range members {
			m := c.schedule(t, start, c.now.Add(claimDay))
			c.p.core.AddScheduleSale(m.schedule, start)
			c.p.core.AddScheduleSale(m.schedule, start.Add(time.Duration(1+i%5)*7*claimDay).Truncate(time.Second))
			c.p.core.DeleteSchedule(m.schedule)
			ms = append(ms, m)
			book.Customers = append(book.Customers, billing.DeclaredCustomer{Customer: m.customer})
			// The source recorded that it ended, not when.
			book.Subscriptions = append(book.Subscriptions, c.subscription(m, "legacy-"+m.schedule, &billing.DeclaredEnd{}))
		}
		res := c.post(t, book)
		require.Empty(t, res.Blocked, "%v", res.Reasons)
		require.Equal(t, members, c.count(t, "subscriptions", "status = 'canceled' AND ended_at IS NULL"), "each end lands undated")
		require.Equal(t, members, c.count(t, "psp_reads", "true"), "each is queued for its read")

		setWritePosture(t, c.a.world, "readonly", c.a.alpha.MerchantID())
		reads, searches := c.p.core.Reads(), len(c.p.core.Searches())
		c.readAll(t, ms...)

		for _, m := range ms {
			s := c.stored(t, m)
			require.NotNil(t, s.Started, "NMI's record states its start")
			require.WithinDuration(t, start, *s.Started, claimDay, "schedule %s", m.schedule)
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
		require.Equal(t, 3, batched, "120 schedules are three searches")
		after := c.p.core.Reads()
		require.Equal(t, members, after["v5:subscriptions/{id}"]-reads["v5:subscriptions/{id}"], "each schedule's record is read once")
		require.Zero(t, after["v5:customers/{id}"]-reads["v5:customers/{id}"], "no vault is read alone: the bootstrap pages the vault roster")
		pages := after["v5:customers"] - reads["v5:customers"]
		require.True(t, pages >= 2 && pages <= 3, "the roster is paged once, 100 vaults a page: %d pages", pages)
		require.Equal(t, members, c.count(t, "subscriptions", "payment_method_id IS NOT NULL"), "each subscription takes the card its vault bills")
		require.Equal(t, members, c.count(t, "payment_methods", "card_exp_month IS NOT NULL AND card_exp_year IS NOT NULL"), "with its expiry, as NMI holds it")

		// Read-only: nothing reached NMI but reads, and nothing waits to.
		require.Empty(t, c.p.core.Calls(), "no Direct Post and no v5 write")
		require.Zero(t, c.count(t, "provider_intents", "true"), "no provider write, the account updater's included, is queued")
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
				RailSubscriptionID: m.schedule, End: &billing.DeclaredEnd{At: end, CancelType: billing.CancelTypeUser, CanceledAt: &canceled}})
		}
		// Cal and Dan are live on the same price, NMI billing them $12.00 a
		// week too: one cause.
		joined, paid := c.now.Add(-10*claimDay).Truncate(time.Second), c.now.Add(4*claimDay).Truncate(time.Second)
		for _, who := range []string{"cal", "dan"} {
			vault := c.p.core.AddVault(nmimock.Card{Brand: "visa", Last4: "4242"})
			id := c.p.core.AddSchedule(nmimock.Schedule{Vault: vault, Plan: "weekly", Amount: "12.00", Days: 7, Created: joined, NextBilling: paid, Order: "legacy-" + vault})
			c.p.core.AddScheduleSale(id, joined)
			c.p.core.AddScheduleSale(id, joined.Add(7*claimDay))
			customer := billing.CustomerID(uuid.New())
			book.Customers = append(book.Customers, billing.DeclaredCustomer{Customer: customer})
			book.Subscriptions = append(book.Subscriptions, billing.DeclaredSubscription{SourceID: "legacy-" + who, Customer: customer, Price: c.price, Rail: "nmi",
				RailSubscriptionID: id})
		}
		res := c.post(t, book)
		require.Empty(t, res.Blocked, "%v", res.Reasons)

		fleet := quietFleet(t, c.a.world)
		wakeJobs(t, fleet, "openrails.psp_reads")
		require.Eventually(t, func() bool {
			return c.count(t, "payments", "status = 'succeeded'") >= 6 && c.count(t, "psp_reads", "true") == 0
		}, 2*time.Minute, 100*time.Millisecond, "each ended schedule's three charges are read and every read settled")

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
		// An operator is told once that the price's live subscriptions are
		// billed otherwise: one finding for the cause, counting both; an ended
		// one's history and Bea's agreeing terms raise none.
		require.Equal(t, 1, c.count(t, "reconciliation_findings", "finding_type = 'life.subscription.price_mismatch'"), "one finding per cause, never one per subscription")
		require.Equal(t, 1, c.count(t, "reconciliation_findings", "finding_type = 'life.subscription.price_mismatch' AND resolved_at IS NULL AND subject_key LIKE 'price:%:12000000:USD:168H'"+
			" AND evidence->>'subscriptions' = '2' AND evidence->'provider'->>'amount' = '12000000' AND evidence->'price'->>'amount' = '10000000' AND recommended_action LIKE '2 subscriptions on %'"))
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
		require.Zero(t, mrrOf(t, c.a.alpha, sub.ID).Amount, "no start, no MRR")
		require.Zero(t, c.count(t, "mrr_movements", "customer_id = $2", m.customer.UUID()), "no movement")
		require.Zero(t, c.count(t, "mrr_movement_lines", "subscription_id = $2", sub.ID.UUID()), "no line")

		// NMI's read states its start: it enters there, new, at what NMI
		// charges, its history written from the read.
		fleet := quietFleet(t, c.a.world)
		wakeJobs(t, fleet, "openrails.psp_reads")
		require.Eventually(t, func() bool {
			return c.stored(t, m).Read != nil && c.count(t, "psp_reads", "true") == 0
		}, 2*time.Minute, 100*time.Millisecond, "its read settles it and writes its history")
		require.NotNil(t, c.stored(t, m).Started, "NMI's record states its start")
		kinds := c.movementKinds(t, m.customer)
		require.Equal(t, []string{"new"}, kindsOf(kinds))
		require.WithinDuration(t, start, kinds["new"], time.Second, "new at the schedule's start")
		require.Equal(t, 1, c.count(t, "mrr_movement_lines", "subscription_id = $2 AND cause = 'subscribed' AND mrr_before = 0 AND mrr_after = $3",
			sub.ID.UUID(), weeklyTenMRR))
		require.Zero(t, c.count(t, "mrr_movement_lines", "subscription_id = $2 AND NOT imported", sub.ID.UUID()), "nothing dated at the read")
		require.EqualValues(t, weeklyTenMRR, mrrOf(t, c.a.alpha, sub.ID).Amount)
	})
}

// After an import's subscriptions are read, the PSP's history is read back
// once in date windows and each charge placed by NMI's attachment rule.
func TestPSPHistoryRead(t *testing.T) {
	t.Run("OR-J60-S18/a-charge-no-subscription-holds-is-its-customers-payment-and-one-on-an-unknown-vault-is-recorded-nowhere", func(t *testing.T) {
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
		res, err := c.a.alpha.ImportBilling(t.Context(), billing.DeclaredBilling{AsOf: c.now, DefaultPSP: billing.PSPRef{Key: "nmi"},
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
		require.Eventually(t, func() bool {
			return c.count(t, "payments", "transaction_id = $2 AND subscription_id IS NULL AND customer_id = $3 AND amount = 4000000 AND status = 'succeeded'",
				before.TransactionID, m.customer.UUID()) == 1
		}, 2*time.Minute, 100*time.Millisecond, "the sale no subscription spans is its customer's payment, $4.00 exactly")
		require.Equal(t, 1, c.count(t, "reconciliation_findings", "finding_type = 'life.history.unplaced' AND subject_key = $2", "transaction:"+before.TransactionID))
		require.Eventually(t, func() bool {
			return c.count(t, "reconciliation_findings", "finding_type = 'life.history.unplaced' AND subject_key = $2", "transaction:"+foreign.TransactionID) == 1
		}, time.Minute, 100*time.Millisecond, "a charge on a vault no customer holds is a finding")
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
		res, err := c.a.alpha.ImportBilling(t.Context(), billing.DeclaredBilling{AsOf: c.now, DefaultPSP: billing.PSPRef{Key: "nmi"},
			Customers:      []billing.DeclaredCustomer{{Customer: m.customer}},
			PaymentMethods: []billing.DeclaredPaymentMethod{{SourceID: "card-" + m.vault, Customer: m.customer, Rail: "nmi", RailCustomerRef: m.vault, RailMethodRef: vault.BillingID}},
			Subscriptions: []billing.DeclaredSubscription{{SourceID: "legacy-" + m.schedule, Customer: m.customer, Price: c.price, Rail: "nmi",
				RailSubscriptionID: m.schedule, End: &billing.DeclaredEnd{}}},
		})
		require.NoError(t, err)
		require.Empty(t, res.Blocked, "%v", res.Reasons)

		setWritePosture(t, c.a.world, "readonly", c.a.alpha.MerchantID())
		quietFleet(t, c.a.world)
		require.Eventually(t, func() bool {
			return c.count(t, "subscriptions", "rail_subscription_id = $2", later) == 1
		}, 2*time.Minute, 100*time.Millisecond, "the undeclared schedule lands")
		require.Equal(t, 1, c.count(t, "subscriptions", "rail_subscription_id = $2 AND customer_id = $3 AND status = 'canceled' AND price_id IS NOT NULL AND ended_at IS NULL AND started_at = $4",
			later, m.customer.UUID(), again.UTC().Truncate(24*time.Hour)), "ended at NMI, its start NMI's, its end unknown")
		require.Eventually(t, func() bool {
			return c.count(t, "payments", "subscription_id = (SELECT id FROM "+pgx.Identifier{c.a.schema, "subscriptions"}.Sanitize()+" WHERE merchant_id = $1 AND rail_subscription_id = $2) AND amount = 10000000", later) == 2
		}, time.Minute, 100*time.Millisecond, "both its charges are its payments, $10.00 each")
		require.Equal(t, 1, c.count(t, "subscriptions", "rail_subscription_id = $2 AND last_seen_at BETWEEN $3 AND $4", later, last.At.Add(-time.Second), last.At.Add(time.Second)),
			"it was live until at least its last charge")
		require.Zero(t, c.count(t, "reconciliation_findings", "finding_type = 'life.history.unknown_schedule'"), "nothing is left unrecorded")
		require.Zero(t, c.count(t, "payments", "subscription_id IS NULL"), "no charge of it is a customer payment")
		require.Empty(t, c.p.core.Calls(), "no Direct Post and no v5 write")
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
		require.Zero(t, c.count(t, "provider_schedules", "subscription_id = $2", id))

		setWritePosture(t, c.a.world, "readonly", c.a.alpha.MerchantID())
		quietFleet(t, c.a.world)
		require.Eventually(t, func() bool {
			return c.count(t, "subscriptions", "id = $2 AND payment_method_id IS NOT NULL", id) == 1
		}, 2*time.Minute, 100*time.Millisecond, "the read links the card the schedule bills")
		require.Equal(t, 1, c.count(t, "payment_methods", "customer_id = $2 AND rail_customer_ref = $3 AND card_last4 = '4242' AND id = (SELECT payment_method_id FROM "+
			pgx.Identifier{c.a.schema, "subscriptions"}.Sanitize()+" WHERE merchant_id = $1 AND id = $4)", m.customer.UUID(), m.vault, id), "the vault's card, as NMI holds it")
		require.Eventually(t, func() bool {
			return c.count(t, "provider_schedules", "subscription_id = $2", id) == 1
		}, time.Minute, 100*time.Millisecond, "NMI's recurring terms are accepted")
		require.Empty(t, c.p.core.Calls(), "no Direct Post and no v5 write")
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
		require.Eventually(t, func() bool {
			return c.count(t, "psp_refresh_watermarks", "event_domain = 'transactions'") == 1
		}, 2*time.Minute, 100*time.Millisecond, "the bootstrap marks where the daily read begins")

		// NMI renews the member after the read began.
		advanceTo(c.a.world, c.a.clock.Now().Add(2*time.Hour))
		renewal := c.p.core.AddScheduleSale(m.schedule, c.a.clock.Now().Add(-time.Hour).Truncate(time.Second))
		require.NoError(t, c.p.persist(t.Context()))
		searches := len(c.p.core.Searches())
		runRegistered(t, fleet, "openrails.psp_transactions", 1)
		require.Eventually(t, func() bool {
			return c.count(t, "payments", "transaction_id = $2 AND subscription_id = $3 AND amount = 10000000 AND status = 'succeeded'", renewal.TransactionID, id) == 1
		}, time.Minute, 100*time.Millisecond, "the renewal is the member's payment, $10.00 exactly")

		for _, form := range c.p.core.Searches()[searches:] {
			require.Empty(t, form.Get("customer_vault_id"), "no vault is searched")
			require.NotEmpty(t, form.Get("start_date"), "the read is a date window from its mark")
		}
		require.Empty(t, c.p.core.Calls(), "no Direct Post and no v5 write")
	})
}

// A read waiting out NMI's rate-limit backoff in process ends with its job's
// context: the fleet stops within its timeout and the read stays due.
func TestReadShutdown(t *testing.T) {
	t.Run("OR-J60-S40/a-read-waiting-out-nmis-backoff-ends-with-its-job-and-the-fleet-stops-in-time", func(t *testing.T) {
		c := newClaimWorld(t)
		start := c.now.Add(-20 * claimDay)
		m := c.schedule(t, start, c.now.Add(2*claimDay))
		c.p.core.AddScheduleSale(m.schedule, start)
		res := c.post(t, billing.DeclaredBilling{Customers: []billing.DeclaredCustomer{{Customer: m.customer}},
			Subscriptions: []billing.DeclaredSubscription{c.subscription(m, "legacy-"+m.schedule, nil)}})
		require.Empty(t, res.Blocked, "%v", res.Reasons)
		id := uuid.UUID(onlySubscription(t, c.a.alpha, m.customer).ID)

		// NMI answers the schedule's record with a 429 naming 25 seconds,
		// within the read wait: the read waits it out in process.
		record := func(r *http.Request) bool {
			return r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/subscriptions/"+m.schedule)
		}
		c.p.core.TooManyRequests(record, 1, 25*time.Second)
		mark := len(c.p.core.Arrivals())
		fleet := quietFleet(t, c.a.world)
		wakeJobs(t, fleet, "openrails.psp_reads")
		require.Eventually(t, func() bool {
			return slices.ContainsFunc(c.p.core.Arrivals()[mark:], func(a nmimock.Arrival) bool { return a.Fault })
		}, time.Minute, 20*time.Millisecond, "the reads job asks NMI for the schedule's record")
		// The 429 reaches the read, which backs the account off and waits.
		time.Sleep(time.Second)
		running, err := fleet.JobList(t.Context(), river.NewJobListParams().Kinds("openrails.psp_reads").States(rivertype.JobStateRunning))
		require.NoError(t, err)
		require.Len(t, running.Jobs, 1, "the reads job is held in the backoff")

		stop, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		require.NoError(t, fleet.StopAndCancel(stop), "the held read ends with its job's context, long before the backoff does")
		require.Nil(t, c.stored(t, m).Read, "nothing was read")
		require.Equal(t, 1, c.count(t, "psp_reads", "subscription_id = $2 AND attempts = 0 AND last_error IS NULL", id), "a shutdown is no failed read: the row stays due")
	})
}
