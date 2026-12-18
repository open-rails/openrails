//go:build integration

package critical_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/ccbillmock"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/nmimock"
	"github.com/open-rails/openrails/internal/reconcile/converge"
	"github.com/open-rails/openrails/internal/stripemock"
)

// claimWorld is a merchant importing a book of weekly NMI schedules.
type claimWorld struct {
	a     *authorityWorld
	p     *nmiJournal
	price billing.PriceID
	now   time.Time
}

const claimDay = 24 * time.Hour

func newClaimWorld(t *testing.T, configure ...func(*world)) *claimWorld {
	t.Helper()
	a, p := newNMIWorld(t, configure...)
	p.core.AddPlan(nmimock.Plan{ID: "weekly", Name: "Weekly", Amount: "10.00", Days: 7})
	product, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: "nmi-membership", DisplayName: "NMI membership", Entitlements: []string{"nmi:member"}})
	require.NoError(t, err)
	price, err := invoke[*billing.Price](t.Context(), a.alpha, "CreateProviderPrice", billing.CreateProviderPriceParams{ProductID: product.ID, Key: "nmi-weekly", PSP: "nmi", PlanID: "weekly", Currency: "USD"})
	require.NoError(t, err)
	return &claimWorld{a: a, p: p, price: price.ID, now: a.clock.Now()}
}

// claimed is one member on an NMI schedule started at start.
type claimed struct {
	customer billing.CustomerID
	schedule string
	vault    string
	start    time.Time
	end      time.Time
}

// schedule seeds the member's NMI schedule, first billing at next.
func (c *claimWorld) schedule(t *testing.T, start, next time.Time) claimed {
	t.Helper()
	vault := c.p.core.AddVault(nmimock.Card{Brand: "visa", Last4: "4242"})
	id := c.p.core.AddSchedule(nmimock.Schedule{Vault: vault, Plan: "weekly", Amount: "10.00", Days: 7, Created: start, NextBilling: next, Order: "legacy-" + vault})
	return claimed{customer: billing.CustomerID(uuid.New()), schedule: id, vault: vault, start: start, end: start.Add(7 * claimDay)}
}

// count counts rows of table matching where for alpha.
func (c *claimWorld) count(t *testing.T, table, where string, args ...any) int {
	t.Helper()
	var n int
	require.NoError(t, c.a.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+pgx.Identifier{c.a.schema, table}.Sanitize()+" WHERE merchant_id = $1 AND "+where,
		append([]any{c.a.alpha.MerchantID().UUID()}, args...)...).Scan(&n))
	return n
}

// openItems counts an incident's open items, in a query of incidents.
func (c *claimWorld) openItems() string {
	return "(SELECT count(*) FROM " + pgx.Identifier{c.a.schema, "incident_items"}.Sanitize() +
		" i WHERE i.incident_id = incidents.id AND i.cleared_at IS NULL)::int"
}

// subscription is one book row on the member's schedule.
func (c *claimWorld) subscription(m claimed, source string, end *billing.DeclaredEnd) billing.DeclaredSubscription {
	return billing.DeclaredSubscription{SourceID: source, Customer: m.customer, Price: c.price, Rail: "nmi", RailSubscriptionID: m.schedule, End: end}
}

// post lands a book of rows at the world's now.
func (c *claimWorld) post(t *testing.T, book billing.DeclaredBilling) *billing.BillingImportResult {
	t.Helper()
	book.AsOf, book.DefaultPSP = c.now, billing.PSPRef{Key: "nmi"}
	require.NoError(t, c.p.persist(t.Context()))
	res, err := c.a.alpha.Merchant().Import(t.Context(), book)
	require.NoError(t, err)
	return res
}

// stored is what OpenRails records of the member's subscription.
type stored struct {
	Status, EndReason, SyncStatus             string
	CancelAtPeriodEnd                         bool
	DunningState                              *string
	Started, Ended, Canceled, PeriodEnd, Read *time.Time
	RowVersion                                int64
	UpdatedAt                                 time.Time
}

func (c *claimWorld) stored(t *testing.T, m claimed) stored {
	t.Helper()
	var s stored
	var endReason *string
	require.NoError(t, c.a.pool.QueryRow(t.Context(), `
		SELECT s.status, s.cancel_at_period_end,
			`+pgx.Identifier{c.a.schema, "derive_dunning_state"}.Sanitize()+`(
				s.status, s.collection_policy, dc.id IS NOT NULL,
				dc.dunning_wait, dc.dunning_resumed_at, dc.dunning_declines, dc.dunning_transient_declines
			),
			CASE
				WHEN pr.subscription_id IS NOT NULL AND pr.last_read_at IS NOT NULL AND pr.last_error IS NULL THEN 'unconfirmed'
				WHEN pr.subscription_id IS NOT NULL OR (s.status <> 'ended' AND s.collection_policy <> 'engine' AND s.provider_read_at IS NULL AND s.current_period_ends_at IS NULL) THEN 'unverified'
				ELSE 'verified'
			END,
			s.end_reason, s.started_at, s.ended_at, s.canceled_at, s.current_period_ends_at, s.provider_read_at, s.row_version, s.updated_at
		FROM `+pgx.Identifier{c.a.schema, "subscriptions"}.Sanitize()+` s
		LEFT JOIN LATERAL (
			SELECT i.id, i.dunning_wait, i.dunning_resumed_at, i.dunning_declines, i.dunning_transient_declines
			  FROM `+pgx.Identifier{c.a.schema, "invoices"}.Sanitize()+` i
			 WHERE s.status = 'past_due'
			   AND i.merchant_id = s.merchant_id AND i.subscription_id = s.id
			   AND i.origin = 'subscription' AND i.subscription_bill_kind = 'renewal'
			   AND i.collection_owner = s.collection_policy
			   AND i.period_starts_at = s.current_period_ends_at AND i.status = 'open'
			 ORDER BY i.created_at, i.id LIMIT 1
		) dc ON true
		LEFT JOIN `+pgx.Identifier{c.a.schema, "psp_reads"}.Sanitize()+` pr
		  ON pr.merchant_id = s.merchant_id AND pr.subscription_id = s.id AND 'unverified' = ANY(pr.reasons)
		WHERE s.merchant_id = $1 AND s.rail_subscription_id = $2`,
		c.a.alpha.MerchantID().UUID(), m.schedule).Scan(&s.Status, &s.CancelAtPeriodEnd, &s.DunningState, &s.SyncStatus, &endReason, &s.Started, &s.Ended, &s.Canceled, &s.PeriodEnd, &s.Read, &s.RowVersion, &s.UpdatedAt))
	if endReason != nil {
		s.EndReason = *endReason
	}
	return s
}

// record is a source id's import record: its state, the run that last wrote
// it, and when.
type record struct {
	State   string
	Import  uuid.UUID
	Updated time.Time
}

func (c *claimWorld) record(t *testing.T, kind, source string) record {
	t.Helper()
	var r record
	require.NoError(t, c.a.pool.QueryRow(t.Context(), "SELECT state, import_id, updated_at FROM "+pgx.Identifier{c.a.schema, "import_records"}.Sanitize()+
		" WHERE merchant_id = $1 AND kind = $2 AND source_id = $3", c.a.alpha.MerchantID().UUID(), kind, source).Scan(&r.State, &r.Import, &r.Updated))
	return r
}

func (c *claimWorld) scheduleRecord(t *testing.T, schedule string) record {
	t.Helper()
	var source string
	require.NoError(t, c.a.pool.QueryRow(t.Context(), "SELECT psp_id::text || ':' || rail_subscription_key FROM "+
		pgx.Identifier{c.a.schema, "subscriptions"}.Sanitize()+" WHERE merchant_id = $1 AND rail_subscription_id = $2",
		c.a.alpha.MerchantID().UUID(), schedule).Scan(&source))
	return c.record(t, "subscription", source)
}

// readAll runs the queued provider reads until each subscription is settled
// on its schedule (one named by a charge finds it first) and its read is off
// the queue: what the read decided, its charges included, is written by then.
func (c *claimWorld) readAll(t *testing.T, ms ...claimed) *river.Client[pgx.Tx] {
	t.Helper()
	fleet := quietFleet(t, c.a.world)
	subscriptions := pgx.Identifier{c.a.schema, "subscriptions"}.Sanitize()
	eventually(t, func() bool {
		wakeJobs(t, fleet, "openrails.psp_reads")
		for _, m := range ms {
			if c.count(t, "subscriptions", "rail_subscription_id = $2 AND provider_read_at IS NOT NULL", m.schedule) == 0 ||
				c.count(t, "psp_reads", "reasons <> '{unverified}' AND subscription_id IN (SELECT s.id FROM "+subscriptions+" s WHERE s.merchant_id = $1 AND s.rail_subscription_id = $2)", m.schedule) > 0 {
				return false
			}
		}
		return true
	}, 3*time.Minute, 100*time.Millisecond, "a read of NMI settles each imported subscription")
	return fleet
}

// settleBookReadJobs waits for the import's roster walk and the jobs it
// hands off to finish before the scenario changes its provider or clock.
func settleBookReadJobs(t *testing.T, fleet *river.Client[pgx.Tx]) {
	t.Helper()
	readsIdle(t, fleet)
	settle(t, fleet, "openrails.psp_history", "openrails.psp_catch_up", "openrails.psp_transactions", "openrails.merchant_due", "openrails.customer_converge")
}

// noMoney: an import books no payment, invoice, balance movement or
// provider write.
func (c *claimWorld) noMoney(t *testing.T) {
	t.Helper()
	for _, table := range []string{"payments", "invoices", "credit_transactions", "actions"} {
		require.Zero(t, c.count(t, table, "true"), "an import writes no %s", table)
	}
	require.Empty(t, c.p.core.Calls(), "nothing is written to NMI")
}

func TestImportBook(t *testing.T) {
	t.Run("OR-J61-S36/preview-reports-the-apply-and-rolls-back-every-row", func(t *testing.T) {
		c := newClaimWorld(t)
		live := c.schedule(t, c.now.Add(-claimDay), c.now.Add(claimDay))
		valid := c.subscription(live, "live", nil)
		blocked := c.subscription(live, "unknown-price", nil)
		blocked.RailSubscriptionID = "8000990001"
		missing, err := billing.NewPriceID("nmi-membership", "unmapped", 1)
		require.NoError(t, err)
		blocked.Price = missing
		book := billing.DeclaredBilling{
			AsOf: c.now, DefaultPSP: billing.PSPRef{Key: "nmi"},
			Subscriptions: []billing.DeclaredSubscription{valid, blocked},
		}
		snapshot := func() map[string]int {
			t.Helper()
			counts := map[string]int{}
			for _, table := range []string{
				"customers", "subscriptions", "product_access", "imports", "import_records",
				"psp_reads", "incidents", "incident_items", "eventlog_events",
				"invoice_lines", "payments", "actions",
			} {
				counts[table] = c.count(t, table, "true")
			}
			var jobs int
			require.NoError(t, c.a.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+
				pgx.Identifier{c.a.schema + "_river", "river_job"}.Sanitize()).Scan(&jobs))
			counts["river_job"] = jobs
			return counts
		}
		preview := func() billing.BillingImportResult {
			t.Helper()
			status, raw := c.a.request(t, http.MethodPost, "/v1/billing-import/preview", c.a.alphaKey.Secret, book)
			require.Equal(t, http.StatusOK, status, string(raw))
			var result billing.BillingImportResult
			require.NoError(t, json.Unmarshal(raw, &result))
			return result
		}

		before := snapshot()
		result := preview()
		require.Equal(t, []string{"live"}, result.Imported)
		require.Equal(t, []string{"unknown-price"}, result.Blocked)
		require.Equal(t, before, snapshot())
		require.Empty(t, c.p.core.Calls())

		applied := c.post(t, book)
		require.Equal(t, result, *applied)
		require.Equal(t, before["subscriptions"]+1, c.count(t, "subscriptions", "true"))
		require.Greater(t, c.count(t, "psp_reads", "true"), before["psp_reads"])
		after := snapshot()
		require.Equal(t, []string{"live"}, preview().Skipped)
		require.Equal(t, after, snapshot())
	})
	t.Run("OR-J61-S01/a-book-lands-only-what-a-provider-cannot-state", func(t *testing.T) {
		c := newClaimWorld(t)
		live := c.schedule(t, c.now.Add(-20*claimDay), c.now.Add(2*claimDay))
		gone := c.schedule(t, c.now.Add(-40*claimDay), c.now.Add(-5*claimDay))
		comped := billing.CustomerID(uuid.New())
		product := onlySubscriptionProduct(t, c)
		vault := c.p.core.Vault(live.vault)
		res := c.post(t, billing.DeclaredBilling{
			Customers:      []billing.DeclaredCustomer{{Customer: live.customer}, {Customer: gone.customer}},
			PaymentMethods: []billing.DeclaredPaymentMethod{{SourceID: "card-live", Customer: live.customer, Rail: "nmi", RailCustomerRef: live.vault, RailMethodRef: vault.BillingID}},
			Subscriptions: []billing.DeclaredSubscription{c.subscription(live, "sub-live", nil),
				c.subscription(gone, "sub-gone", &billing.DeclaredEnd{At: c.now.Add(-5 * claimDay)})},
			AdminGrants: []billing.DeclaredAdminGrant{{SourceID: "comp-1", Customer: comped, Product: product, EndsAt: ptr(c.now.Add(30 * claimDay))}},
		})
		require.Empty(t, res.Blocked, "%v", res.Reasons)
		require.ElementsMatch(t, []string{"card-live", "sub-live", "sub-gone", "comp-1"}, res.Imported)

		s := c.stored(t, live)
		require.Equal(t, "active", s.Status)
		require.Equal(t, "unverified", s.SyncStatus, "it waits for its provider's read")
		require.Nil(t, s.Started, "no start is invented: its provider states it")
		require.Nil(t, s.PeriodEnd, "no period is invented")
		require.Nil(t, s.Read)
		g := c.stored(t, gone)
		require.Equal(t, "ended", g.Status)
		require.Equal(t, "unknown", g.EndReason, "a reason the source did not record stays unknown")
		require.Nil(t, g.Canceled, "no decision date is invented")

		require.Equal(t, "awaiting_read", c.scheduleRecord(t, live.schedule).State)
		require.Equal(t, "landed", c.record(t, "grant", "comp-1").State)
		require.Equal(t, 1, c.count(t, "product_access", "customer_id = $2 AND revoked_at IS NULL", comped.UUID()), "the comp grants its product")
		require.Equal(t, 2, c.count(t, "psp_reads", "'import' = ANY(reasons)"), "what the book created is read from NMI")
		c.noMoney(t)
	})

	t.Run("OR-J61-S02/a-book-again-brings-what-is-new-and-keeps-what-a-read-established", func(t *testing.T) {
		c := newClaimWorld(t)
		gone := c.schedule(t, c.now.Add(-40*claimDay), c.now.Add(-5*claimDay))
		c.p.core.AddScheduleSale(gone.schedule, gone.start)
		c.p.core.DeleteSchedule(gone.schedule)
		end := c.now.Add(-5 * claimDay)
		res := c.post(t, billing.DeclaredBilling{Subscriptions: []billing.DeclaredSubscription{c.subscription(gone, "sub-gone", &billing.DeclaredEnd{At: end})}})
		require.Equal(t, []string{"sub-gone"}, res.Imported)
		c.readAll(t, gone)
		read := c.stored(t, gone)
		require.Equal(t, "read", c.scheduleRecord(t, gone.schedule).State)
		paid := c.count(t, "payments", "true")

		// The source later learns why the member left and moves the end: the
		// reason is the book's, the end its provider's read.
		later := c.schedule(t, c.now.Add(-10*claimDay), c.now.Add(4*claimDay))
		res = c.post(t, billing.DeclaredBilling{Subscriptions: []billing.DeclaredSubscription{
			c.subscription(gone, "sub-gone", &billing.DeclaredEnd{At: end.Add(-2 * claimDay), EndReason: billing.EndReasonUser}),
			c.subscription(later, "sub-later", nil)}})
		require.Equal(t, []string{"sub-later"}, res.Imported)
		require.Equal(t, []string{"sub-gone"}, res.Updated)
		require.Equal(t, billing.ImportReasonProviderRead, billing.ImportReasonOf(res.Reasons["sub-gone"]))
		after := c.stored(t, gone)
		require.Equal(t, "user", after.EndReason)
		same(t, read.Ended, after.Ended, "the end a read settled is not moved")
		same(t, read.Read, after.Read)
		require.Equal(t, "active", c.stored(t, later).Status)
		require.Equal(t, "unverified", c.stored(t, later).SyncStatus)
		require.Equal(t, paid, c.count(t, "payments", "true"), "the book records no money; the read recorded NMI's")
		require.Zero(t, c.count(t, "actions", "true"))
	})

	t.Run("OR-J61-S03/an-end-keeps-why-the-member-left", func(t *testing.T) {
		c := newClaimWorld(t)
		left := c.schedule(t, c.now.Add(-30*claimDay), c.now.Add(-2*claimDay))
		silent := c.schedule(t, c.now.Add(-30*claimDay), c.now.Add(-2*claimDay))
		ended, decided := c.now.Add(-2*claimDay), c.now.Add(-9*claimDay)
		res := c.post(t, billing.DeclaredBilling{Subscriptions: []billing.DeclaredSubscription{
			c.subscription(left, "sub-left", &billing.DeclaredEnd{At: ended, CanceledAt: &decided, EndReason: billing.EndReasonUser}),
			c.subscription(silent, "sub-silent", &billing.DeclaredEnd{At: ended})}})
		require.Empty(t, res.Blocked, "%v", res.Reasons)
		s := c.stored(t, left)
		require.Equal(t, "ended", s.Status)
		require.Equal(t, "user", s.EndReason)
		require.WithinDuration(t, ended, *s.Ended, time.Second)
		require.WithinDuration(t, decided, *s.Canceled, time.Second)
		var endReason string
		var decidedAt *time.Time
		decisions := mrrDerived(t, c.a.world, c.a.alpha.MerchantID().UUID(), settledBy(t, c.a.world), "SELECT c.end_reason, c.decided_at FROM mrr_ep c"+
			" JOIN billing.subscriptions s ON s.merchant_id = c.merchant_id AND s.id = c.subscription_id WHERE s.rail_subscription_id = $2", left.schedule)
		require.True(t, decisions.Next())
		require.NoError(t, decisions.Scan(&endReason, &decidedAt))
		decisions.Close()
		require.Equal(t, "user", endReason)
		require.WithinDuration(t, decided, *decidedAt, time.Second, "the decision is dated as the source dated it")
		quiet := c.stored(t, silent)
		require.Equal(t, "unknown", quiet.EndReason, "no reason is defaulted")
		require.Nil(t, quiet.Canceled)
	})

	t.Run("OR-J61-S04/a-book-cancels-nothing", func(t *testing.T) {
		c := newClaimWorld(t)
		kept := c.schedule(t, c.now.Add(-20*claimDay), c.now.Add(2*claimDay))
		live := c.schedule(t, c.now.Add(-20*claimDay), c.now.Add(2*claimDay))
		c.p.core.AddScheduleSale(kept.schedule, kept.start)
		c.p.core.AddScheduleSale(live.schedule, live.start)
		res := c.post(t, billing.DeclaredBilling{Subscriptions: []billing.DeclaredSubscription{c.subscription(kept, "sub-kept", nil), c.subscription(live, "sub-live", nil)}})
		require.Len(t, res.Imported, 2)
		fleet := c.readAll(t, kept, live)
		settleBookReadJobs(t, fleet)
		require.NotEqual(t, "ended", c.stored(t, live).Status, "NMI holds it live")
		before := c.stored(t, kept)
		searches := len(c.p.core.Searches())
		liveID := onlySubscription(t, c.a.alpha, live.customer).ID.UUID()
		c.a.clock.Advance(time.Second)

		// A book that omits one and ends the other stops neither.
		res = c.post(t, billing.DeclaredBilling{Subscriptions: []billing.DeclaredSubscription{
			c.subscription(live, "sub-live", &billing.DeclaredEnd{At: c.now, EndReason: billing.EndReasonUser})}})
		require.Equal(t, []string{"sub-live"}, res.Skipped)
		require.Equal(t, billing.ImportReasonLiveAtProvider, billing.ImportReasonOf(res.Reasons["sub-live"]))
		require.NotEqual(t, "ended", c.stored(t, live).Status, "a book never ends what its provider holds live")
		same(t, before, c.stored(t, kept), "a row the book omits is not visited")
		require.Equal(t, "conflict", c.scheduleRecord(t, live.schedule).State)
		require.Len(t, incidentsOf(t, c.a.alpha, incidents.ImportReview, "conflict:", ""), 1, "an operator is told")
		eventually(t, func() bool {
			wakeJobs(t, fleet, "openrails.psp_reads")
			return c.count(t, "subscriptions", "id = $2 AND provider_read_at = $3", liveID, c.a.clock.Now()) == 1 &&
				c.count(t, "psp_reads", "subscription_id = $2 AND 'import' = ANY(reasons)", liveID) == 0
		}, time.Minute, 100*time.Millisecond, "its provider is read again")
		// A fresh transaction search names this schedule even when its terms come from the roster cache.
		require.True(t, slices.ContainsFunc(c.p.core.Searches()[searches:], func(form url.Values) bool {
			return slices.Contains(strings.Split(form.Get("subscription_id"), ","), live.schedule)
		}), "NMI is asked for the contradicted schedule's transactions")
		require.Zero(t, c.count(t, "actions", "true"), "nothing is stopped at NMI")
		require.Empty(t, c.p.core.Calls())
	})

	t.Run("OR-J61-S05/a-delta-book-changes-only-its-rows", func(t *testing.T) {
		c := newClaimWorld(t)
		var members []claimed
		book := billing.DeclaredBilling{}
		for range 6 {
			m := c.schedule(t, c.now.Add(-30*claimDay), c.now.Add(-2*claimDay))
			members = append(members, m)
			book.Subscriptions = append(book.Subscriptions, c.subscription(m, "sub-"+m.schedule, &billing.DeclaredEnd{At: c.now.Add(-2 * claimDay)}))
		}
		res := c.post(t, book)
		require.Len(t, res.Imported, 6)
		first := c.scheduleRecord(t, members[0].schedule).Import
		before := map[string]stored{}
		records := map[string]record{}
		for _, m := range members {
			before[m.schedule] = c.stored(t, m)
			records[m.schedule] = c.scheduleRecord(t, m.schedule)
		}

		c.a.clock.Advance(time.Hour)
		added := c.schedule(t, c.now.Add(-3*claimDay), c.now.Add(4*claimDay))
		decided := c.now.Add(-3 * claimDay)
		res = c.post(t, billing.DeclaredBilling{Subscriptions: []billing.DeclaredSubscription{
			c.subscription(members[0], "sub-"+members[0].schedule, &billing.DeclaredEnd{At: c.now.Add(-2 * claimDay), EndReason: billing.EndReasonDunningExhausted}),
			c.subscription(members[1], "sub-"+members[1].schedule, &billing.DeclaredEnd{At: c.now.Add(-2 * claimDay), CanceledAt: &decided}),
			c.subscription(added, "sub-added", nil)}})
		require.Equal(t, []string{"sub-added"}, res.Imported)
		require.ElementsMatch(t, []string{"sub-" + members[0].schedule, "sub-" + members[1].schedule}, res.Updated)
		require.Empty(t, res.Skipped)
		require.Equal(t, "dunning_exhausted", c.stored(t, members[0]).EndReason)
		require.WithinDuration(t, decided, *c.stored(t, members[1]).Canceled, time.Second)
		for _, m := range members[2:] {
			same(t, before[m.schedule], c.stored(t, m), "a row the delta omits is not written")
			same(t, records[m.schedule], c.scheduleRecord(t, m.schedule), "nor is its record")
		}
		require.Equal(t, first, c.scheduleRecord(t, added.schedule).Import, "a merchant's book is one import, its records upserted")
		require.Equal(t, 1, c.count(t, "imports", "kind = 'book'"), "no row per post")
		c.noMoney(t)
	})

	t.Run("OR-J61-S06/a-subscription-named-by-a-charge-waits-for-its-schedule", func(t *testing.T) {
		c := newClaimWorld(t)
		live := c.schedule(t, c.now.Add(-20*claimDay), c.now.Add(2*claimDay))
		left := c.schedule(t, c.now.Add(-30*claimDay), c.now.Add(-2*claimDay))
		byCharge := func(m claimed, source string, end *billing.DeclaredEnd) billing.DeclaredSubscription {
			sale := c.p.core.AddScheduleSale(m.schedule, m.start)
			return billing.DeclaredSubscription{SourceID: source, Customer: m.customer, Price: c.price, Rail: "nmi", RailTransactionID: sale.TransactionID, End: end}
		}
		ended := c.now.Add(-2 * claimDay)
		book := billing.DeclaredBilling{Subscriptions: []billing.DeclaredSubscription{byCharge(live, "sub-live", nil),
			byCharge(left, "sub-left", &billing.DeclaredEnd{At: ended, EndReason: billing.EndReasonUser})}}
		res := c.post(t, book)
		require.Empty(t, res.Blocked, "%v", res.Reasons)
		require.ElementsMatch(t, []string{"sub-live", "sub-left"}, res.Imported)
		type landed struct {
			ID                            uuid.UUID
			Status, EndReason, SyncStatus string
			Schedule                      *string
		}
		bySource := func(source string) landed {
			var l landed
			var endReason *string
			require.NoError(t, c.a.pool.QueryRow(t.Context(), `
				SELECT s.id, s.status, s.end_reason,
					CASE
						WHEN pr.subscription_id IS NOT NULL AND pr.last_read_at IS NOT NULL AND pr.last_error IS NULL THEN 'unconfirmed'
						WHEN pr.subscription_id IS NOT NULL OR (s.status <> 'ended' AND s.collection_policy <> 'engine' AND s.provider_read_at IS NULL AND s.current_period_ends_at IS NULL) THEN 'unverified'
						ELSE 'verified'
					END,
					s.rail_subscription_id
				FROM `+pgx.Identifier{c.a.schema, "subscriptions"}.Sanitize()+` s
				JOIN `+pgx.Identifier{c.a.schema, "import_records"}.Sanitize()+` r
				  ON r.merchant_id = s.merchant_id AND r.object_id = s.id
				LEFT JOIN `+pgx.Identifier{c.a.schema, "psp_reads"}.Sanitize()+` pr
				  ON pr.merchant_id = s.merchant_id AND pr.subscription_id = s.id AND 'unverified' = ANY(pr.reasons)
				WHERE r.merchant_id = $1 AND r.kind = 'subscription' AND r.source_id = $2`,
				c.a.alpha.MerchantID().UUID(), source).Scan(&l.ID, &l.Status, &endReason, &l.SyncStatus, &l.Schedule))
			if endReason != nil {
				l.EndReason = *endReason
			}
			return l
		}
		// Each lands as a subscription named by its schedule would, with no
		// provider id until a read finds it: the live one unverified, as any
		// imported member awaiting its provider, the other ended.
		l := bySource("sub-live")
		require.Equal(t, "active", l.Status, "never pending: it holds what any imported member holds")
		require.Equal(t, "unverified", l.SyncStatus)
		require.Nil(t, l.Schedule)
		e := bySource("sub-left")
		require.Equal(t, "ended", e.Status)
		require.Equal(t, "user", e.EndReason)
		require.Equal(t, string(billing.PSPImportAwaitingSchedule), c.record(t, "subscription", "sub-live").State)
		require.Equal(t, 2, c.count(t, "psp_reads", "'resolve_schedule' = ANY(reasons)"), "a read of NMI is to find each schedule")
		require.Zero(t, c.count(t, "psp_reads", "'import' = ANY(reasons)"), "nothing to read by id yet")
		c.noMoney(t)

		// A caller cannot rebind a pending charge-only record by supplying
		// a guessed schedule. Its existing UUID awaits the provider's read.
		exact := c.post(t, billing.DeclaredBilling{Subscriptions: []billing.DeclaredSubscription{
			c.subscription(live, "sub-live", nil), c.subscription(live, "alias", nil),
		}})
		require.ElementsMatch(t, []string{"sub-live", "alias"}, exact.Blocked)
		require.Equal(t, 1, c.count(t, "subscriptions", "customer_id = $2", live.customer.UUID()))
		require.Equal(t, l.ID, bySource("sub-live").ID)

		// The same book again duplicates nothing.
		c.a.clock.Advance(time.Hour)
		res = c.post(t, book)
		require.Empty(t, res.Imported)
		require.ElementsMatch(t, []string{"sub-live", "sub-left"}, res.Skipped)
		customers := []uuid.UUID{live.customer.UUID(), left.customer.UUID()}
		require.Equal(t, 2, c.count(t, "subscriptions", "customer_id = ANY($2)", customers), "no duplicate")
		require.Equal(t, 2, c.count(t, "psp_reads", "'resolve_schedule' = ANY(reasons)"))

		// A read finds each schedule from the charge, as NMI names it, and
		// reads it: the subscription takes it, and nothing else of it changes.
		c.p.core.NameSchedules()
		resolveStart := c.a.clock.Now()
		c.readAll(t, live, left)
		require.Equal(t, live.schedule, *bySource("sub-live").Schedule)
		require.Equal(t, string(billing.PSPImportRead), c.record(t, "subscription", "sub-live").State)
		after := bySource("sub-left")
		require.Equal(t, left.schedule, *after.Schedule)
		after.Schedule = nil
		require.Equal(t, e, after, "the ended one keeps its end")

		// Its read settles it as any imported member's: its MRR history is the
		// provider's, from the schedule's start, never a movement on the day
		// it was found.
		require.True(t, entitled(t, c.a.alpha, live.customer, "nmi:member"), "it keeps its access")
		require.Zero(t, c.derivedCount(t, "mrr_mv", "customer_id = $2 AND occurred_at >= $3", live.customer.UUID(), resolveStart), "no movement on the day it was found")
		require.Zero(t, c.derivedCount(t, "mrr_ln", "subscription_id = $2 AND occurred_at >= $3", l.ID, resolveStart), "no line dated at the read")
		kinds := c.movementKinds(t, live.customer)
		require.Equal(t, []string{"new"}, kindsOf(kinds))
		require.WithinDuration(t, live.start, kinds["new"], time.Second, "new at the schedule's start")

		paid := c.count(t, "payments", "true")

		// Later books map onto it by source id: an end of the member its read
		// holds live is a conflict, the other's reason is the book's.
		book.Subscriptions[0].End = &billing.DeclaredEnd{At: c.now, EndReason: billing.EndReasonMerchant}
		book.Subscriptions[1].End.EndReason = billing.EndReasonMerchant
		res = c.post(t, book)
		require.Empty(t, res.Imported)
		require.Equal(t, []string{"sub-left"}, res.Updated, "%v", res.Reasons)
		require.Equal(t, []string{"sub-live"}, res.Skipped)
		require.Equal(t, billing.ImportReasonLiveAtProvider, billing.ImportReasonOf(res.Reasons["sub-live"]))
		require.Equal(t, 2, c.count(t, "subscriptions", "customer_id = ANY($2)", customers), "no duplicate")
		require.NotEqual(t, "ended", c.stored(t, live).Status, "a book ends nothing a read holds live")
		require.Equal(t, "conflict", c.record(t, "subscription", "sub-live").State)
		require.Equal(t, 1, c.count(t, "incidents", "type = 'import.review' AND subject = 'conflict:live_at_provider' AND "+c.openItems()+" = 1"))
		require.Equal(t, "merchant", c.stored(t, left).EndReason)
		require.Equal(t, paid, c.count(t, "payments", "true"), "the book records no money")
		require.Zero(t, c.count(t, "actions", "true"))
	})

	t.Run("OR-J61-S35/exact-subscription-inputs-replay-in-any-order", func(t *testing.T) {
		c := newClaimWorld(t)
		live := c.schedule(t, c.now.Add(-20*claimDay), c.now.Add(2*claimDay))
		first := c.subscription(live, "legacy", nil)
		alias := first
		alias.SourceID, alias.PSP = "alias", billing.PSPRef{Key: "nmi"}
		wrong := alias
		wrong.Customer = billing.CustomerID(uuid.New())
		for _, rows := range [][]billing.DeclaredSubscription{{first, wrong}, {wrong, first}} {
			res := c.post(t, billing.DeclaredBilling{Subscriptions: rows})
			require.ElementsMatch(t, []string{"legacy", "alias"}, res.Blocked)
			require.Empty(t, res.Imported)
			require.Zero(t, c.count(t, "subscriptions", "rail_subscription_id = $2", live.schedule))
		}

		invalid := first
		invalid.SourceID, invalid.Customer = "invalid", billing.CustomerID{}
		res := c.post(t, billing.DeclaredBilling{Subscriptions: []billing.DeclaredSubscription{invalid, first, alias}})
		require.Equal(t, []string{"alias"}, res.Imported)
		require.Equal(t, []string{"legacy"}, res.Skipped)
		require.Equal(t, []string{"invalid"}, res.Blocked)
		before := c.stored(t, live)
		receipt := c.scheduleRecord(t, live.schedule)
		require.Equal(t, "awaiting_read", receipt.State)
		c.a.clock.Advance(time.Minute)
		res = c.post(t, billing.DeclaredBilling{Subscriptions: []billing.DeclaredSubscription{alias, first}})
		require.Empty(t, res.Imported)
		require.ElementsMatch(t, []string{"alias", "legacy"}, res.Skipped)
		same(t, before, c.stored(t, live))
		same(t, receipt, c.scheduleRecord(t, live.schedule))
		require.Equal(t, 1, c.count(t, "import_records", "kind = 'subscription' AND provider_ref = $2", live.schedule))

		other := c.schedule(t, c.now.Add(-10*claimDay), c.now.Add(3*claimDay))
		res = c.post(t, billing.DeclaredBilling{Subscriptions: []billing.DeclaredSubscription{first, c.subscription(other, "next", nil)}})
		require.Equal(t, []string{"next"}, res.Imported)
		require.Equal(t, []string{"legacy"}, res.Skipped)
		same(t, before, c.stored(t, live))

		oldAsOf := c.now
		c.now = c.now.Add(claimDay)
		first.End = &billing.DeclaredEnd{At: c.now, EndReason: billing.EndReasonUser}
		res = c.post(t, billing.DeclaredBilling{Subscriptions: []billing.DeclaredSubscription{first}})
		require.Equal(t, []string{"legacy"}, res.Updated)
		newest := c.stored(t, live)
		c.now = oldAsOf
		alias.End = &billing.DeclaredEnd{At: oldAsOf, EndReason: billing.EndReasonMerchant}
		res = c.post(t, billing.DeclaredBilling{Subscriptions: []billing.DeclaredSubscription{alias}})
		require.Equal(t, []string{"alias"}, res.Skipped)
		require.Equal(t, billing.ImportReasonSuperseded, billing.ImportReasonOf(res.Reasons["alias"]))
		same(t, newest, c.stored(t, live), "older cancellation evidence leaves the newer facts intact")
		c.noMoney(t)
	})

	t.Run("OR-J61-S38/an-older-book-fills-only-what-a-newer-declaration-left-unrecorded", func(t *testing.T) {
		c := newClaimWorld(t)
		gone := c.schedule(t, c.now.Add(-30*claimDay), c.now.Add(-2*claimDay))
		live := c.schedule(t, c.now.Add(-20*claimDay), c.now.Add(2*claimDay))
		newer, ended := c.now, c.now.Add(-2*claimDay)

		// The newer declaration (a roster's pull, say) knows that one member
		// left, not why, and that the other is live.
		res := c.post(t, billing.DeclaredBilling{Subscriptions: []billing.DeclaredSubscription{
			c.subscription(gone, "gone", &billing.DeclaredEnd{At: ended}), c.subscription(live, "live", nil)}})
		require.ElementsMatch(t, []string{"gone", "live"}, res.Imported, "%v", res.Reasons)
		require.Equal(t, "unknown", c.stored(t, gone).EndReason)
		liveID := onlySubscription(t, c.a.alpha, live.customer).ID.UUID()

		// The host's older book says why each left. It fills what the newer
		// one left unrecorded, moves no end and ends nothing.
		c.now = newer.Add(-time.Hour)
		decided := c.now.Add(-3 * claimDay)
		older := billing.DeclaredBilling{Subscriptions: []billing.DeclaredSubscription{
			c.subscription(gone, "gone", &billing.DeclaredEnd{At: c.now.Add(-claimDay), CanceledAt: &decided, EndReason: billing.EndReasonUser}),
			c.subscription(live, "live", &billing.DeclaredEnd{At: c.now.Add(-claimDay), EndReason: billing.EndReasonMerchant}),
		}}
		res = c.post(t, older)
		require.Equal(t, []string{"gone"}, res.Updated, "%v", res.Reasons)
		require.Equal(t, []string{"live"}, res.Skipped)
		for _, source := range []string{"gone", "live"} {
			require.Equal(t, billing.ImportReasonSuperseded, billing.ImportReasonOf(res.Reasons[source]), source)
		}
		g := c.stored(t, gone)
		require.Equal(t, "user", g.EndReason)
		require.WithinDuration(t, decided, *g.Canceled, time.Second)
		require.WithinDuration(t, ended, *g.Ended, time.Second, "the newer end stands")
		l := c.stored(t, live)
		require.Equal(t, "active", l.Status, "an older end ends nothing")
		require.Equal(t, "unverified", l.SyncStatus, "an older end ends nothing")
		require.Nil(t, l.Ended)
		require.True(t, entitled(t, c.a.alpha, live.customer, "nmi:member"), "its member keeps access")
		require.Equal(t, 1, c.count(t, "import_records", "object_id = $2 AND pending_end->>'end_reason' = 'merchant'", liveID),
			"why it ended waits for its provider to end it")
		require.Zero(t, c.count(t, "incidents", "type = 'import.review' AND subject LIKE 'conflict:%'"), "an older book raises no conflict")

		// The older book again changes nothing.
		res = c.post(t, older)
		require.Empty(t, res.Updated)
		require.ElementsMatch(t, []string{"gone", "live"}, res.Skipped)
		same(t, g, c.stored(t, gone))
		same(t, l, c.stored(t, live))

		// A newer book still replaces what the book owns.
		c.now = newer.Add(time.Hour)
		res = c.post(t, billing.DeclaredBilling{Subscriptions: []billing.DeclaredSubscription{
			c.subscription(gone, "gone", &billing.DeclaredEnd{At: ended, EndReason: billing.EndReasonMerchant})}})
		require.Equal(t, []string{"gone"}, res.Updated, "%v", res.Reasons)
		require.Equal(t, "merchant", c.stored(t, gone).EndReason)
		c.noMoney(t)
	})

	t.Run("OR-J61-S07/a-customer-is-created-when-the-book-says-never-after-its-first-record", func(t *testing.T) {
		c := newClaimWorld(t)
		created := func(customer billing.CustomerID) time.Time {
			var at time.Time
			require.NoError(t, c.a.pool.QueryRow(t.Context(), "SELECT created_at FROM "+pgx.Identifier{c.a.schema, "customers"}.Sanitize()+" WHERE merchant_id = $1 AND id = $2",
				c.a.alpha.MerchantID().UUID(), customer.UUID()).Scan(&at))
			return at.UTC()
		}
		signup := c.now.Add(-400 * claimDay).Truncate(time.Second)
		ann := billing.CustomerID(uuid.New())
		dated := func(customer billing.CustomerID, at time.Time) billing.DeclaredBilling {
			return billing.DeclaredBilling{Customers: []billing.DeclaredCustomer{{Customer: customer, CreatedAt: &at}}}
		}
		c.post(t, dated(ann, signup))
		require.True(t, signup.Equal(created(ann)), "the customer is created when the source says, not at the import")
		customer, err := c.a.alpha.Customers().Get(t.Context(), ann)
		require.NoError(t, err)
		require.True(t, signup.Equal(customer.CreatedAt.UTC()), "and shows so")
		c.post(t, dated(ann, signup.Add(10*claimDay)))
		require.True(t, signup.Equal(created(ann)), "a later date never moves it later")
		c.post(t, dated(ann, signup.Add(-5*claimDay)))
		require.True(t, signup.Add(-5*claimDay).Equal(created(ann)), "an earlier one moves it earlier")

		// A member whose provider recorded a payment before the date the
		// source gives is created no later than that payment.
		m := c.schedule(t, c.now.Add(-50*claimDay), c.now.Add(2*claimDay))
		sale := c.p.core.AddScheduleSale(m.schedule, m.start)
		c.post(t, billing.DeclaredBilling{Subscriptions: []billing.DeclaredSubscription{c.subscription(m, "sub-bob", nil)}})
		c.readAll(t, m)
		var paid time.Time
		require.NoError(t, c.a.pool.QueryRow(t.Context(), "SELECT occurred_at FROM "+pgx.Identifier{c.a.schema, "payments"}.Sanitize()+" WHERE merchant_id = $1 AND transaction_id = $2",
			c.a.alpha.MerchantID().UUID(), sale.TransactionID).Scan(&paid))
		c.post(t, dated(m.customer, c.now.Add(-10*claimDay)))
		require.False(t, created(m.customer).After(paid.UTC()), "never after its first payment")
		s := c.stored(t, m)
		require.NotNil(t, s.Started)
		require.False(t, created(m.customer).After(s.Started.UTC()), "nor after its subscription began")
	})

	t.Run("OR-J61-S08/an-imports-incidents-are-one-per-cause-and-none-for-ended-rows", func(t *testing.T) {
		c := newClaimWorld(t)
		c.p.core.AddPlan(nmimock.Plan{ID: "monthly", Name: "Monthly", Amount: "30.00", Days: 30})
		product := onlySubscriptionProduct(t, c)
		var book billing.DeclaredBilling
		var members []claimed
		for i := range 4 {
			m := c.schedule(t, c.now.Add(-20*claimDay), c.now.Add(2*claimDay))
			c.p.core.AddScheduleSale(m.schedule, m.start)
			members = append(members, m)
			book.Subscriptions = append(book.Subscriptions, c.subscription(m, fmt.Sprintf("sub-%d", i), nil))
		}
		// Members on a plan no price maps, three live and two long gone.
		var unmapped, ended []claimed
		for i := range 5 {
			start := c.now.Add(-40 * claimDay)
			vault := c.p.core.AddVault(nmimock.Card{Brand: "visa", Last4: "4242"})
			id := c.p.core.AddSchedule(nmimock.Schedule{Vault: vault, Plan: "monthly", Amount: "30.00", Days: 30, Created: start, NextBilling: c.now.Add(5 * claimDay), Order: "monthly-" + vault})
			c.p.core.AddScheduleSale(id, start)
			m := claimed{customer: billing.CustomerID(uuid.New()), schedule: id, vault: vault, start: start}
			row := billing.DeclaredSubscription{SourceID: fmt.Sprintf("monthly-%d", i), Customer: m.customer, Product: product, Rail: "nmi", RailSubscriptionID: id}
			if i >= 3 {
				c.p.core.DeleteSchedule(id)
				row.End = &billing.DeclaredEnd{At: c.now.Add(-10 * claimDay)}
				ended = append(ended, m)
			} else {
				unmapped = append(unmapped, m)
			}
			members = append(members, m)
			book.Subscriptions = append(book.Subscriptions, row)
		}
		res := c.post(t, book)
		require.Len(t, res.Imported, 9, "%v", res.Reasons)
		type incident struct {
			Problem, Severity string
			Count             int
		}
		open := func() []incident {
			rows, err := c.a.pool.Query(t.Context(), "SELECT split_part(subject, ':', 1), severity, "+c.openItems()+" FROM "+
				pgx.Identifier{c.a.schema, "incidents"}.Sanitize()+
				" WHERE merchant_id = $1 AND type = 'import.review' AND state = 'open' ORDER BY subject", c.a.alpha.MerchantID().UUID())
			require.NoError(t, err)
			out, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (incident, error) {
				var f incident
				return f, r.Scan(&f.Problem, &f.Severity, &f.Count)
			})
			require.NoError(t, err)
			return out
		}
		require.Empty(t, open(), "the import's waiting reads raise nothing, none per subscription")

		c.readAll(t, members...)
		cause := []incident{{"unreadable", "medium", 3}}
		eventually(t, func() bool { return slices.Equal(open(), cause) }, time.Minute, 100*time.Millisecond,
			"the live members on the unmapped plan are one incident of that cause; the ended ones raise nothing: %v", open())
		var listed []string
		require.NoError(t, c.a.pool.QueryRow(t.Context(), "SELECT ARRAY(SELECT i.key FROM "+pgx.Identifier{c.a.schema, "incident_items"}.Sanitize()+" i JOIN "+
			pgx.Identifier{c.a.schema, "incidents"}.Sanitize()+" n ON n.id = i.incident_id"+
			" WHERE i.merchant_id = $1 AND i.type = 'import.review' AND n.subject LIKE 'unreadable:%' AND i.cleared_at IS NULL)", c.a.alpha.MerchantID().UUID()).Scan(&listed))
		require.Len(t, listed, 3, "its items are whom it affects")
		for _, m := range ended {
			require.NotContains(t, listed, "subscription:"+onlySubscription(t, c.a.alpha, m.customer).ID.UUID().String())
		}

		// Mapped, the plan's members are placed by their next read and the
		// cause resolves, to open again should it return.
		_, err := invoke[*billing.Price](t.Context(), c.a.alpha, "CreateProviderPrice", billing.CreateProviderPriceParams{ProductID: product, Key: "nmi-monthly", PSP: "nmi", PlanID: "monthly", Currency: "USD"})
		require.NoError(t, err)
		c.post(t, book)
		eventually(t, func() bool { return len(open()) == 0 }, time.Minute, 100*time.Millisecond, "the cause closes once a read places its members: %v", open())
		require.Equal(t, 1, c.count(t, "incidents", "type = 'import.review' AND subject LIKE 'unreadable:%' AND state = 'resolved' AND "+c.openItems()+" = 0"))
		for _, m := range unmapped {
			require.Equal(t, "nmi-monthly", priceKeyOf(t, c, m))
		}
	})

	t.Run("OR-J61-S09/a-book-keeps-who-its-customers-are-newest-first", func(t *testing.T) {
		c := newClaimWorld(t)
		ann, bob := billing.CustomerID(uuid.New()), billing.CustomerID(uuid.New())
		post := func(asOf time.Time, customers ...billing.DeclaredCustomer) *billing.BillingImportResult {
			res, err := c.a.alpha.Merchant().Import(t.Context(), billing.DeclaredBilling{AsOf: asOf, DefaultPSP: billing.PSPRef{Key: "nmi"}, Customers: customers})
			require.NoError(t, err)
			return res
		}
		type contact struct{ Email, UserName, Name *string }
		kept := func(customer billing.CustomerID) contact {
			var k contact
			require.NoError(t, c.a.pool.QueryRow(t.Context(), "SELECT email, user_name, display_name FROM "+pgx.Identifier{c.a.schema, "customer_contacts"}.Sanitize()+
				" WHERE merchant_id = $1 AND customer_id = $2", c.a.alpha.MerchantID().UUID(), customer.UUID()).Scan(&k.Email, &k.UserName, &k.Name))
			return k
		}
		post(c.now, billing.DeclaredCustomer{Customer: ann, Contact: &billing.DeclaredContact{Email: "ann@example.com", Username: "ann", Name: "Ann Lee"}})
		require.Equal(t, contact{ptr("ann@example.com"), ptr("ann"), ptr("Ann Lee")}, kept(ann), "the source's contact is kept")

		post(c.now.Add(time.Hour), billing.DeclaredCustomer{Customer: ann, Contact: &billing.DeclaredContact{Email: "ann@new.example"}})
		require.Equal(t, contact{ptr("ann@new.example"), ptr("ann"), ptr("Ann Lee")}, kept(ann), "a later book updates it; what it leaves out stays")

		post(c.now.Add(-24*time.Hour), billing.DeclaredCustomer{Customer: ann, Contact: &billing.DeclaredContact{Email: "ann@old.example"}})
		require.Equal(t, "ann@new.example", *kept(ann).Email, "an older book never overwrites a newer contact")

		res := post(c.now.Add(2*time.Hour), billing.DeclaredCustomer{Customer: bob, Contact: &billing.DeclaredContact{Email: "bob@example.com", Username: "ANN"}})
		require.Equal(t, billing.ImportReasonUsernameTaken, billing.ImportReasonOf(res.Reasons[bob.String()]), "%v", res.Reasons)
		require.Equal(t, contact{Email: ptr("bob@example.com")}, kept(bob), "the rest of the contact lands without the username")
	})

	t.Run("OR-J61-S11/an-imported-member-keeps-access-until-a-read-decides", func(t *testing.T) {
		c := newClaimWorld(t)
		// Ann's and Bea's schedules are live at NMI, Cal's until his book ends
		// it, Eve's known only by a charge; Dee left before the import.
		ann := c.schedule(t, c.now.Add(-20*claimDay), c.now.Add(2*claimDay))
		bea := c.schedule(t, c.now.Add(-20*claimDay), c.now.Add(2*claimDay))
		cal := c.schedule(t, c.now.Add(-20*claimDay), c.now.Add(2*claimDay))
		dee := c.schedule(t, c.now.Add(-40*claimDay), c.now.Add(-5*claimDay))
		c.p.core.DeleteSchedule(dee.schedule)
		eve := c.schedule(t, c.now.Add(-20*claimDay), c.now.Add(2*claimDay))
		charge := c.p.core.AddScheduleSale(eve.schedule, eve.start)
		book := billing.DeclaredBilling{Subscriptions: []billing.DeclaredSubscription{c.subscription(ann, "sub-ann", nil), c.subscription(bea, "sub-bea", nil),
			c.subscription(cal, "sub-cal", nil), c.subscription(dee, "sub-dee", &billing.DeclaredEnd{At: c.now.Add(-5 * claimDay)}),
			{SourceID: "sub-eve", Customer: eve.customer, Price: c.price, Rail: "nmi", RailTransactionID: charge.TransactionID}}}
		res := c.post(t, book)
		require.Empty(t, res.Blocked, "%v", res.Reasons)
		require.Len(t, res.Imported, 5)
		subOf := func(m claimed) uuid.UUID { return onlySubscription(t, c.a.alpha, m.customer).ID.UUID() }

		// Before any read, each live member holds the product from the import,
		// one open window each; the member who left holds nothing.
		live := []claimed{ann, bea, cal, eve}
		for _, m := range live {
			require.True(t, entitled(t, c.a.alpha, m.customer, "nmi:member"), "a live import keeps access before its read")
			n, open := graceWindows(t, c.a, subOf(m))
			require.Equal(t, 1, n)
			require.Len(t, open, 1)
			require.WithinDuration(t, c.now, open[0], time.Millisecond, "from the import")
		}
		require.Nil(t, c.stored(t, ann).Read)
		require.False(t, entitled(t, c.a.alpha, dee.customer, "nmi:member"), "an ended import grants nothing")
		n, _ := graceWindows(t, c.a, subOf(dee))
		require.Zero(t, n)

		// The same book an hour later opens no second window.
		c.a.clock.Advance(time.Hour)
		res = c.post(t, book)
		require.Empty(t, res.Imported)
		for _, m := range live {
			n, open := graceWindows(t, c.a, subOf(m))
			require.Equal(t, 1, n, "a book posted again keeps the one window")
			require.Len(t, open, 1)
		}

		// A book that ends an unread member ends the access it kept.
		c.p.core.DeleteSchedule(cal.schedule)
		res = c.post(t, billing.DeclaredBilling{Subscriptions: []billing.DeclaredSubscription{c.subscription(cal, "sub-cal", &billing.DeclaredEnd{At: c.a.clock.Now(), EndReason: billing.EndReasonUser})}})
		require.Equal(t, []string{"sub-cal"}, res.Updated, "%v", res.Reasons)
		require.Equal(t, "ended", c.stored(t, cal).Status)
		require.False(t, entitled(t, c.a.alpha, cal.customer, "nmi:member"), "the book's end ends it")
		n, open := graceWindows(t, c.a, subOf(cal))
		require.Equal(t, 1, n)
		require.Empty(t, open)

		// A read that ends a member ends its access; one that cannot tell
		// leaves the member unverified, the window kept. Eve's schedule is
		// found first from her charge, as NMI names it.
		c.p.core.NameSchedules()
		c.p.core.DeleteSchedule(bea.schedule)
		setWritePosture(t, c.a.world, "limited", c.a.alpha.MerchantID())
		armDestructive(t, c.a, true)
		c.readAll(t, ann, bea, eve)
		eventually(t, func() bool { return c.stored(t, bea).Status == "ended" }, time.Minute, 100*time.Millisecond, "NMI deleted Bea's schedule")
		require.False(t, entitled(t, c.a.alpha, bea.customer, "nmi:member"), "the read's end ends the access")
		_, open = graceWindows(t, c.a, subOf(bea))
		require.Empty(t, open)
		kept := c.stored(t, ann)
		require.Equal(t, "active", kept.Status)
		require.Equal(t, "unconfirmed", kept.SyncStatus, "NMI states no paid period of Ann's")
		require.NotNil(t, kept.Read)
		require.True(t, entitled(t, c.a.alpha, ann.customer, "nmi:member"), "unverified keeps access")
		_, open = graceWindows(t, c.a, subOf(ann))
		require.Len(t, open, 1)
		require.True(t, entitled(t, c.a.alpha, eve.customer, "nmi:member"))

		// A read that finds a member live with a paid period supersedes the
		// window from that period: paid access, then renewal grace from its
		// end (updated in place by RecomputeCustomerAccess), with no gap.
		a, _, paid := nmiMembership(t)
		n, open = graceWindows(t, a, paid.ID.UUID())
		require.Equal(t, 1, n, "the import's grace window updates in place to renewal grace")
		require.Len(t, open, 1, "the import's window is superseded")
		require.WithinDuration(t, *paid.CurrentPeriodEndsAt, open[0], time.Millisecond, "grace runs from the paid period's end")
		for _, at := range []time.Time{*paid.CurrentPeriodStartsAt, paid.CurrentPeriodEndsAt.Add(-time.Minute), paid.CurrentPeriodEndsAt.Add(time.Hour)} {
			got, err := a.alpha.Entitlements().Check(t.Context(), billing.CheckEntitlementsParams{CustomerID: paid.CustomerID, Entitlements: []string{"nmi:member"}, At: at})
			require.NoError(t, err)
			require.True(t, got.Entitlements["nmi:member"], "entitled at %s", at)
		}
	})

	t.Run("OR-J61-S12/a-member-named-by-a-charge-finds-its-schedule-through-its-read", func(t *testing.T) {
		c := newClaimWorld(t)
		// NMI names no schedule on a charge here. Ann's book names a charge of
		// the one schedule on her vault; Dee's a charge of one of the two on
		// hers; Cal's a one-off sale on a vault with two schedules; Bea's a
		// charge NMI holds none of.
		ann := c.schedule(t, c.now.Add(-20*claimDay), c.now.Add(2*claimDay))
		annCharge := c.p.core.AddScheduleSale(ann.schedule, ann.start)
		twoSchedules := func(start time.Time) (claimed, string) {
			m := c.schedule(t, start, c.now.Add(3*claimDay))
			other := c.p.core.AddSchedule(nmimock.Schedule{Vault: m.vault, Plan: "weekly", Amount: "10.00", Days: 7, Created: start, NextBilling: c.now.Add(4 * claimDay), Order: "other-" + m.vault})
			c.p.core.AddScheduleSale(other, start)
			return m, other
		}
		dee, _ := twoSchedules(c.now.Add(-15 * claimDay))
		deeCharge := c.p.core.AddScheduleSale(dee.schedule, dee.start)
		cal, _ := twoSchedules(c.now.Add(-15 * claimDay))
		calCharge := c.p.core.AddSale(nmimock.Sale{Vault: cal.vault, Amount: "10.00", At: cal.start.Add(claimDay)})
		bea := billing.CustomerID(uuid.New())
		byCharge := func(source string, customer billing.CustomerID, charge string) billing.DeclaredSubscription {
			return billing.DeclaredSubscription{SourceID: source, Customer: customer, Price: c.price, Rail: "nmi", RailTransactionID: charge}
		}
		res := c.post(t, billing.DeclaredBilling{Subscriptions: []billing.DeclaredSubscription{byCharge("sub-ann", ann.customer, annCharge.TransactionID),
			byCharge("sub-dee", dee.customer, deeCharge.TransactionID), byCharge("sub-cal", cal.customer, calCharge.TransactionID), byCharge("sub-bea", bea, "8000000001")}})
		require.Empty(t, res.Blocked, "%v", res.Reasons)
		require.Equal(t, 4, c.count(t, "psp_reads", "'resolve_schedule' = ANY(reasons)"))

		// The PSP's read job ties Ann's charge to the one schedule on her
		// vault and Dee's to the one of two that billed it, and the read each
		// tie queues settles it on that schedule.
		c.readAll(t, ann, dee)
		for _, m := range []claimed{ann, dee} {
			s := c.stored(t, m)
			require.NotNil(t, s.Started, "NMI's record states the start")
			require.WithinDuration(t, m.start, *s.Started, claimDay)
			require.True(t, entitled(t, c.a.alpha, m.customer, "nmi:member"))
		}
		require.Equal(t, string(billing.PSPImportRead), c.record(t, "subscription", "sub-ann").State)
		require.Equal(t, string(billing.PSPImportRead), c.record(t, "subscription", "sub-dee").State)

		// Cal's charge no schedule billed and Bea's charge NMI holds no
		// transaction of: each record is unresolved, an item of its cause's incident,
		// and each keeps access, unverified and unread; nothing ends them.
		for source, customer := range map[string]billing.CustomerID{"sub-cal": cal.customer, "sub-bea": bea} {
			sub := onlySubscription(t, c.a.alpha, customer).ID.UUID()
			require.Equal(t, string(billing.PSPImportUnresolved), c.record(t, "subscription", source).State, source)
			require.Equal(t, 1, c.count(t, "incident_items", "type = 'import.review' AND key = $2 AND cleared_at IS NULL AND incident_id IN (SELECT id FROM "+
				pgx.Identifier{c.a.schema, "incidents"}.Sanitize()+" WHERE subject LIKE 'unreadable:%')", "subscription:"+sub.String()), source)
			require.Equal(t, 1, c.count(t, "subscriptions", "id = $2 AND status = 'active' AND provider_read_at IS NULL AND rail_subscription_id IS NULL", sub), source)
			require.True(t, entitled(t, c.a.alpha, customer, "nmi:member"), "unverified keeps access: %s", source)
			require.Zero(t, c.count(t, "psp_reads", "subscription_id = $2", sub), "its read is settled: %s", source)
		}
		require.Equal(t, 2, c.count(t, "incidents", "type = 'import.review' AND subject LIKE 'unreadable:%' AND "+c.openItems()+" = 1"), "one incident per cause")
		require.Zero(t, c.count(t, "incidents", "type = 'drift.provider_ended'"))
		require.Empty(t, c.p.core.Calls(), "nothing is written to NMI")
	})
	t.Run("OR-J61-S13/a-read-that-dates-nothing-dates-an-import-by-its-evidence", func(t *testing.T) {
		c := newClaimWorld(t)
		// NMI never held Gus's schedule; his book ended it a week ago, saying
		// neither when it began nor why. Hal's is live until a later book ends
		// it three days ago, not saying when he decided.
		gus := claimed{customer: billing.CustomerID(uuid.New()), schedule: "4040404040"}
		hal := c.schedule(t, c.now.Add(-20*claimDay), c.now.Add(2*claimDay))
		gusEnd, halEnd := c.now.Add(-7*claimDay).Truncate(time.Second), c.now.Add(-3*claimDay).Truncate(time.Second)
		res := c.post(t, billing.DeclaredBilling{Subscriptions: []billing.DeclaredSubscription{
			c.subscription(gus, "sub-gus", &billing.DeclaredEnd{At: gusEnd}), c.subscription(hal, "sub-hal", nil)}})
		require.Empty(t, res.Blocked, "%v", res.Reasons)
		res = c.post(t, billing.DeclaredBilling{Subscriptions: []billing.DeclaredSubscription{c.subscription(hal, "sub-hal", &billing.DeclaredEnd{At: halEnd})}})
		require.Equal(t, []string{"sub-hal"}, res.Updated, "%v", res.Reasons)

		// Hal's cancel was decided by the end his book dates: that is its
		// date, not when the book landed.
		decided, err := pgx.CollectExactlyOneRow(mrrDerived(t, c.a.world, c.a.alpha.MerchantID().UUID(), settledBy(t, c.a.world), "SELECT c.decided_at FROM mrr_ep c"+
			" JOIN billing.subscriptions s ON s.merchant_id = c.merchant_id AND s.id = c.subscription_id WHERE s.rail_subscription_id = $2", hal.schedule), pgx.RowTo[*time.Time])
		require.NoError(t, err)
		require.NotNil(t, decided, "every cancel decision is dated")
		require.WithinDuration(t, halEnd, *decided, time.Second, "by its earliest evidence, the end")

		// Before a read, Gus's start is unknown; NMI's answer dates nothing,
		// so his evidence does: he began, and ended, no later than his end.
		require.Nil(t, c.stored(t, gus).Started, "no read has dated it")
		c.p.core.DeleteSchedule(hal.schedule)
		c.readAll(t, gus, hal)
		s := c.stored(t, gus)
		require.Equal(t, "ended", s.Status)
		require.NotNil(t, s.Started, "a read that settles it dates its start")
		require.WithinDuration(t, gusEnd, *s.Started, time.Second, "its earliest evidence: its end")
		require.NotNil(t, s.Ended)
		require.WithinDuration(t, gusEnd, *s.Ended, time.Second, "the end its book stated stands")
		require.Equal(t, "unknown", s.EndReason)
		require.False(t, entitled(t, c.a.alpha, gus.customer, "nmi:member"), "an ended import grants nothing")
	})

	t.Run("OR-J61-S14/an-import-a-read-dates-without-a-paid-period-derives-no-access", func(t *testing.T) {
		c := newClaimWorld(t)
		setWritePosture(t, c.a.world, "limited", c.a.alpha.MerchantID())
		// A product of its own: a window derived from a start alone would
		// grant it.
		c.p.core.AddPlan(nmimock.Plan{ID: "forever", Name: "Forever", Amount: "10.00", Days: 7})
		product, err := invoke[*billing.Product](t.Context(), c.a.alpha, "CreateProduct", billing.CreateProductParams{Key: "nmi-forever", DisplayName: "NMI forever", Entitlements: []string{"nmi:forever"}})
		require.NoError(t, err)
		price, err := invoke[*billing.Price](t.Context(), c.a.alpha, "CreateProviderPrice", billing.CreateProviderPriceParams{ProductID: product.ID, Key: "nmi-forever", PSP: "nmi", PlanID: "forever",
			Currency: "USD"})
		require.NoError(t, err)
		member := func(start, next time.Time) claimed {
			vault := c.p.core.AddVault(nmimock.Card{Brand: "visa", Last4: "4242"})
			id := c.p.core.AddSchedule(nmimock.Schedule{Vault: vault, Plan: "forever", Amount: "10.00", Days: 7, Created: start, NextBilling: next, Order: "legacy-" + vault})
			return claimed{customer: billing.CustomerID(uuid.New()), schedule: id, vault: vault, start: start}
		}
		row := func(m claimed, end *billing.DeclaredEnd) billing.DeclaredSubscription {
			return billing.DeclaredSubscription{SourceID: "sub-" + m.schedule, Customer: m.customer, Price: price.ID, Rail: "nmi", RailSubscriptionID: m.schedule, End: end}
		}
		// Ivy left before the import: NMI deleted her schedule and her book
		// says it ended, not when. Jay's schedule is live, and NMI states no
		// period he paid for.
		start := c.now.Add(-40 * claimDay).Truncate(time.Second)
		ivy, jay := member(start, start.Add(7*claimDay)), member(start, c.now.Add(2*claimDay))
		c.p.core.AddScheduleSale(ivy.schedule, start)
		c.p.core.DeleteSchedule(ivy.schedule)
		res := c.post(t, billing.DeclaredBilling{Subscriptions: []billing.DeclaredSubscription{row(ivy, &billing.DeclaredEnd{}), row(jay, nil)}})
		require.Empty(t, res.Blocked, "%v", res.Reasons)

		// NMI's records date their starts; Ivy's read dates her end too.
		c.readAll(t, ivy, jay)
		s := c.stored(t, ivy)
		require.Equal(t, "ended", s.Status)
		require.NotNil(t, s.Started, "NMI's record states its start")
		require.NotNil(t, s.Ended, "a read that settles it dates its end")
		s = c.stored(t, jay)
		require.Equal(t, "active", s.Status)
		require.Equal(t, "unconfirmed", s.SyncStatus, "NMI states no paid period of Jay's")
		require.NotNil(t, s.Started)
		require.Nil(t, s.PeriodEnd)

		// Converging their access derives none: a subscription with no paid
		// period holds what its landing or its read gave, whatever dates its
		// start. Ivy holds nothing; Jay holds only the window his landing
		// opened, which his read's end will close.
		database, err := producerDB(c.a.pool, c.a.schema)
		require.NoError(t, err)
		for _, m := range []claimed{ivy, jay} {
			customer := m.customer.UUID()
			_, err = converge.NewConvergeEngine(database, c.a.clock).Converge(merchant.WithID(t.Context(), c.a.alpha.MerchantID()), converge.Scope{Merchant: c.a.alpha.MerchantID(), Customer: &customer})
			require.NoError(t, err)
			grants, err := invoke[*billing.ListPage[billing.EntitlementGrant]](t.Context(), c.a.alpha, "ListEntitlementGrants", billing.EntitlementGrantListParams{CustomerIDs: []billing.CustomerID{m.customer}})
			require.NoError(t, err)
			subCount := 0
			for _, g := range grants.Items {
				if g.SourceType == billing.EntitlementGrantSourceSubscription {
					subCount++
				}
			}
			require.Zero(t, subCount, "no subscription window is derived")
		}
		require.False(t, entitled(t, c.a.alpha, ivy.customer, "nmi:forever"), "an ended import gains no access from its read")
		require.True(t, entitled(t, c.a.alpha, jay.customer, "nmi:forever"), "unverified keeps access")
		jayGrants, err := invoke[*billing.ListPage[billing.EntitlementGrant]](t.Context(), c.a.alpha, "ListEntitlementGrants", billing.EntitlementGrantListParams{CustomerIDs: []billing.CustomerID{jay.customer}})
		require.NoError(t, err)
		jayGrace := 0
		for _, g := range jayGrants.Items {
			if g.SourceType == billing.EntitlementGrantSourceGrace && g.RevokedAt == nil {
				jayGrace++
			}
		}
		require.NotZero(t, jayGrace, "his landing's window")
	})

	t.Run("OR-J61-S15/a-books-end-of-a-held-row-is-a-conflict", func(t *testing.T) {
		c := newClaimWorld(t)
		members, subs, ends, fleet := c.liveReadMembers(t, 2)
		m, sub, end := members[0], subs[0], ends[0]

		// A read settled both as live at NMI: a later book cannot end them directly.
		res := c.post(t, billing.DeclaredBilling{Subscriptions: []billing.DeclaredSubscription{
			c.subscription(m, "sub-held-0", &billing.DeclaredEnd{At: end, EndReason: billing.EndReasonMerchant}),
			c.subscription(members[1], "sub-held-1", &billing.DeclaredEnd{At: c.a.clock.Now(), EndReason: billing.EndReasonChargeback})}})
		require.ElementsMatch(t, []string{"sub-held-0", "sub-held-1"}, res.Skipped, "%v", res.Reasons)
		require.Empty(t, res.Updated, "a book ends no row a read has settled")
		for i, source := range []string{"sub-held-0", "sub-held-1"} {
			require.Equal(t, billing.ImportReasonLiveAtProvider, billing.ImportReasonOf(res.Reasons[source]))
			require.Equal(t, "conflict", c.scheduleRecord(t, members[i].schedule).State)
		}
		require.Equal(t, 1, c.count(t, "import_records", "object_id = $2 AND pending_end->>'end_reason' = 'merchant'", sub.ID.UUID()), "the newer end replaces the pending one")
		require.Equal(t, 1, c.count(t, "incidents", "type = 'import.review' AND subject = 'conflict:live_at_provider'"), "an operator is told")
		eventually(t, func() bool {
			wakeJobs(t, fleet, "openrails.psp_reads")
			return c.count(t, "psp_reads", "reasons <> '{unverified}'") == 0
		}, 3*time.Minute, 100*time.Millisecond, "the conflicts' reads settle")
		for _, live := range members {
			require.Equal(t, "active", c.stored(t, live).Status, "the book's end cancels nothing while NMI still bills it")
			require.True(t, entitled(t, c.a.alpha, live.customer, "nmi:member"), "the paid period a read recorded stands, a chargeback's included")
		}
		require.Zero(t, c.count(t, "actions", "true"), "nothing is stopped at NMI")
		require.Empty(t, c.p.core.Calls())
		require.False(t, destructiveArmed(t, c.a.world, c.a.alpha.MerchantID()), "the book never arms destructive actions")

		// Once NMI deletes the schedule, the provider read ends it locally
		// immediately (even while writes=readonly and destructive_armed=false)
		// and applies the book's newest pending end reason.
		for _, live := range members {
			c.p.core.DeleteSchedule(live.schedule)
		}
		ids := []billing.SubscriptionID{subs[0].ID, subs[1].ID}
		_, err := invoke[*billing.ProviderReadRequest](t.Context(), c.a.alpha, "CreateProviderRead", billing.CreateProviderReadParams{PSP: onlyPSP(t, c.a.alpha), Subscriptions: ids})
		require.NoError(t, err, "request the deleted schedules' reads")
		eventually(t, func() bool {
			wakeJobs(t, fleet, "openrails.psp_reads")
			return c.stored(t, m).Status == "ended"
		}, time.Minute, 100*time.Millisecond, "the provider read applies the verified local end immediately while disarmed")
		s := c.stored(t, m)
		require.NotNil(t, s.Ended, "the read dates the end")
		require.True(t, end.Equal(*s.Ended), "the read's end, its paid-through: got %s, want %s", *s.Ended, end)
		require.Equal(t, "merchant", s.EndReason, "the book's newest reason")
		require.Zero(t, c.count(t, "import_records", "object_id = $2 AND pending_end IS NOT NULL", sub.ID.UUID()), "an applied end is no longer pending")
		require.Zero(t, c.count(t, "actions", "true"), "no local or external provider_cancel action queued for RemoteGone end")
		require.Empty(t, c.p.core.Calls(), "nothing is written to NMI")
	})

	t.Run("OR-J61-S16/a-books-end-of-a-read-schedule-leaves-its-next-charge-a-renewal", func(t *testing.T) {
		c := newClaimWorld(t)
		ann := c.schedule(t, c.now.Add(-20*claimDay), c.now.Add(2*claimDay))
		res := c.post(t, billing.DeclaredBilling{Subscriptions: []billing.DeclaredSubscription{c.subscription(ann, "sub-ann", nil)}})
		require.Equal(t, []string{"sub-ann"}, res.Imported, "%v", res.Reasons)
		fleet := quietFleet(t, c.a.world)
		wakeJobs(t, fleet, "openrails.psp_reads")
		eventually(t, func() bool {
			return c.stored(t, ann).Read != nil && c.count(t, "psp_reads", "reasons <> '{unverified}'") == 0
		}, 3*time.Minute, 100*time.Millisecond, "Ann's first read finishes")
		require.Equal(t, "unconfirmed", c.stored(t, ann).SyncStatus, "NMI states no paid period")
		require.Nil(t, c.stored(t, ann).PeriodEnd, "there was no sale")

		// NMI still runs the schedule the book says ended.
		res = c.post(t, billing.DeclaredBilling{Subscriptions: []billing.DeclaredSubscription{c.subscription(ann, "sub-ann", &billing.DeclaredEnd{At: c.a.clock.Now(), EndReason: billing.EndReasonUser})}})
		require.Equal(t, []string{"sub-ann"}, res.Skipped, "%v", res.Reasons)
		require.Equal(t, billing.ImportReasonLiveAtProvider, billing.ImportReasonOf(res.Reasons["sub-ann"]))
		require.Equal(t, "unconfirmed", c.stored(t, ann).SyncStatus, "the book's end cancels nothing")
		c.a.clock.Advance(claimDay)
		sale := c.p.core.AddScheduleSale(ann.schedule, c.a.clock.Now())
		sub := onlySubscription(t, c.a.alpha, ann.customer)
		settle(t, fleet, "openrails.psp_reads")
		_, err := invoke[*billing.ProviderReadRequest](t.Context(), c.a.alpha, "CreateProviderRead", billing.CreateProviderReadParams{PSP: onlyPSP(t, c.a.alpha), Subscriptions: []billing.SubscriptionID{sub.ID}})
		require.NoError(t, err, "request the schedule's next charge")
		eventually(t, func() bool {
			wakeJobs(t, fleet, "openrails.psp_reads")
			return c.count(t, "psp_reads", "reasons <> '{unverified}'") == 0
		}, 3*time.Minute, 100*time.Millisecond, "the next charge is read")
		require.Equal(t, 1, c.count(t, "payments", "subscription_id = $2 AND transaction_id = $3", sub.ID.UUID(), sale.TransactionID), "Ann's next charge is recorded")
		require.NotEqual(t, "ended", c.stored(t, ann).Status, "NMI's charge renews her")
		require.Zero(t, c.count(t, "incidents", "type = 'pull.charge.after_cancel'"), "a renewal is no charge after a cancel")
		require.Zero(t, c.count(t, "actions", "true"), "nothing is refunded or stopped at NMI")
		require.Empty(t, c.p.core.Calls())
	})

	t.Run("OR-J61-S17/arming-reads-a-held-row-again-and-ends-it-at-its-paid-through", func(t *testing.T) {
		c := newClaimWorld(t)
		members, subs, ends, fleet := c.liveReadMembers(t, 1)
		m, end := members[0], ends[0]

		// NMI deleted the schedule: even with writes=readonly and
		// destructive_armed=false, the provider read immediately converges
		// local state and ends the subscription at its paid-through instant.
		c.p.core.DeleteSchedule(m.schedule)
		_, err := invoke[*billing.ProviderReadRequest](t.Context(), c.a.alpha, "CreateProviderRead", billing.CreateProviderReadParams{PSP: onlyPSP(t, c.a.alpha), Subscriptions: []billing.SubscriptionID{subs[0].ID}})
		require.NoError(t, err, "request the deleted schedule's read")
		eventually(t, func() bool {
			wakeJobs(t, fleet, "openrails.psp_reads")
			return c.stored(t, m).Status == "ended"
		}, time.Minute, 100*time.Millisecond, "the provider read applies the verified local end immediately while readonly and disarmed")
		require.False(t, destructiveArmed(t, c.a.world, c.a.alpha.MerchantID()), "nothing armed destructive actions")
		s := c.stored(t, m)
		require.NotNil(t, s.Ended, "the read dates the end")
		require.True(t, end.Equal(*s.Ended), "the cancel ends at the paid-through instant: got %s, want %s", *s.Ended, end)
		c.accessUntil(t, m, end)
		require.Zero(t, c.count(t, "actions", "true"), "no pending local or external provider_cancel action queued")
		require.Empty(t, c.p.core.Calls(), "nothing is written to NMI")
	})

	t.Run("OR-J61-S18/a-books-future-end-keeps-access-until-then", func(t *testing.T) {
		c := newClaimWorld(t)
		ann := c.schedule(t, c.now.Add(-20*claimDay), c.now.Add(2*claimDay))
		c.p.core.DeleteSchedule(ann.schedule)
		end, decided := c.now.Add(19*claimDay), c.now.Add(-2*claimDay)
		res := c.post(t, billing.DeclaredBilling{Subscriptions: []billing.DeclaredSubscription{c.subscription(ann, "sub-ann", &billing.DeclaredEnd{At: end, CanceledAt: &decided, EndReason: billing.EndReasonUser})}})
		require.Equal(t, []string{"sub-ann"}, res.Imported, "a first book can state a future end: %v", res.Reasons)
		s := c.stored(t, ann)
		require.Equal(t, "active", s.Status, "the first book records a future cancel as active with cancel_at_period_end")
		require.True(t, s.CancelAtPeriodEnd, "the first book schedules cancel_at_period_end")
		require.Nil(t, s.Ended, "a future cancel leaves ended_at unset until period end")
		require.NotNil(t, s.PeriodEnd, "the first book dates the scheduled end")
		require.True(t, end.Equal(*s.PeriodEnd), "the future end stands: got %s, want %s", *s.PeriodEnd, end)
		require.True(t, entitled(t, c.a.alpha, ann.customer, "nmi:member"), "the future end keeps access now")
		c.accessUntil(t, ann, end)
		end = c.now.Add(5 * claimDay)
		res = c.post(t, billing.DeclaredBilling{Subscriptions: []billing.DeclaredSubscription{c.subscription(ann, "sub-ann", &billing.DeclaredEnd{At: end, CanceledAt: &decided, EndReason: billing.EndReasonUser})}})
		require.Equal(t, []string{"sub-ann"}, res.Updated, "a later book moves an unread end: %v", res.Reasons)
		c.accessUntil(t, ann, end)

		// Another member lands live, then an unread book dates her end.
		bea := c.schedule(t, c.now.Add(-20*claimDay), c.now.Add(2*claimDay))
		c.p.core.DeleteSchedule(bea.schedule)
		res = c.post(t, billing.DeclaredBilling{Subscriptions: []billing.DeclaredSubscription{c.subscription(bea, "sub-bea", nil)}})
		require.Equal(t, []string{"sub-bea"}, res.Imported, "%v", res.Reasons)
		require.Nil(t, c.stored(t, bea).Read, "no worker has read the live import")
		end = c.now.Add(10 * claimDay)
		res = c.post(t, billing.DeclaredBilling{Subscriptions: []billing.DeclaredSubscription{c.subscription(bea, "sub-bea", &billing.DeclaredEnd{At: end, EndReason: billing.EndReasonUser})}})
		require.Equal(t, []string{"sub-bea"}, res.Updated, "the later book ends the unread row: %v", res.Reasons)
		s = c.stored(t, bea)
		require.Equal(t, "active", s.Status, "the later book records a future cancel as active with cancel_at_period_end")
		require.True(t, s.CancelAtPeriodEnd, "the later book schedules cancel_at_period_end")
		require.Nil(t, s.Ended, "a future cancel leaves ended_at unset until period end")
		require.NotNil(t, s.PeriodEnd, "the later book dates the scheduled end")
		require.True(t, end.Equal(*s.PeriodEnd), "the later book's end stands: got %s, want %s", *s.PeriodEnd, end)
		require.True(t, entitled(t, c.a.alpha, bea.customer, "nmi:member"), "ending an unread row in the future keeps access now")
		c.accessUntil(t, bea, end)
		fleet := quietFleet(t, c.a.world)
		wakeJobs(t, fleet, "openrails.psp_reads")
		eventually(t, func() bool { return c.count(t, "psp_reads", "reasons <> '{unverified}'") == 0 }, 3*time.Minute, 100*time.Millisecond, "the queued reads finish")
		s = c.stored(t, bea)
		require.NotNil(t, s.Read, "Bea's read settled")
		require.NotNil(t, s.Started, "NMI's record dates the start")
		require.False(t, s.Started.After(c.a.clock.Now()), "a future end is no start; NMI's record dates it")
	})

	t.Run("OR-J61-S19/a-read-dates-an-unknown-start-by-its-record", func(t *testing.T) {
		c := newClaimWorld(t)
		// NMI never held either schedule; only Gus's book dates an end.
		live := claimed{customer: billing.CustomerID(uuid.New()), schedule: "5050505050"}
		gus := claimed{customer: billing.CustomerID(uuid.New()), schedule: "4040404040"}
		end := c.now.Add(-7 * claimDay).Truncate(time.Second)
		res := c.post(t, billing.DeclaredBilling{Subscriptions: []billing.DeclaredSubscription{
			c.subscription(live, "sub-live", nil), c.subscription(gus, "sub-gus", &billing.DeclaredEnd{At: end})}})
		require.Empty(t, res.Blocked, "both rows land: %v", res.Reasons)
		require.Len(t, res.Imported, 2, "both unknown schedules are imported")
		require.Nil(t, c.stored(t, live).Started, "no read has dated the live row")
		fleet := quietFleet(t, c.a.world)
		eventually(t, func() bool {
			wakeJobs(t, fleet, "openrails.psp_reads")
			return c.count(t, "psp_reads", "reasons <> '{unverified}'") == 0
		}, 3*time.Minute, 100*time.Millisecond, "the unknown schedules' queued reads finish")
		settleBookReadJobs(t, fleet)

		// Catch-up can check the unknown schedule too. The hourly pass takes
		// it once the last inconclusive read's retry falls due.
		sub := onlySubscription(t, c.a.alpha, live.customer)
		var due time.Time
		require.NoError(t, c.a.pool.QueryRow(t.Context(), "SELECT due_at FROM "+pgx.Identifier{c.a.schema, "psp_reads"}.Sanitize()+
			" WHERE merchant_id = $1 AND subscription_id = $2 AND reasons = '{unverified}' AND last_read_at IS NOT NULL AND last_error IS NULL",
			c.a.alpha.MerchantID().UUID(), sub.ID.UUID()).Scan(&due))
		c.a.clock.advanceTo(due)
		require.False(t, runPass(t, fleet), "the hourly pass retries the unknown schedule")
		eventually(t, func() bool {
			wakeJobs(t, fleet, "openrails.psp_reads")
			return c.count(t, "psp_reads", "subscription_id = $2 AND reasons = '{unverified}' AND last_read_at = $3 AND last_error IS NULL", sub.ID.UUID(), c.a.clock.Now()) == 1
		}, time.Minute, 100*time.Millisecond, "the verifier's due read finishes")
		s := c.stored(t, live)
		require.Equal(t, "active", s.Status)
		require.Equal(t, "unconfirmed", s.SyncStatus, "provider absence proves no end")
		require.NotNil(t, s.Read, "the live row was stamped by a read")
		require.NotNil(t, s.Started, "a read that settles a row dates its start")
		require.WithinDuration(t, c.now, *s.Started, time.Second, "its only evidence is its record: when it landed")
		g := c.stored(t, gus)
		require.Equal(t, "ended", g.Status, "Gus's book still ends him")
		require.NotNil(t, g.Started, "Gus's end is evidence of his start")
		require.True(t, end.Equal(*g.Started), "Gus starts at his end, his earliest evidence: got %s, want %s", *g.Started, end)
	})

	t.Run("OR-J61-S20/a-cancel-with-no-date-checks-charges-against-its-end", func(t *testing.T) {
		c := newClaimWorld(t)
		m := c.schedule(t, c.now.Add(-20*claimDay), c.now.Add(-6*claimDay))
		first := c.p.core.AddScheduleSale(m.schedule, m.start)
		second := c.p.core.AddScheduleSale(m.schedule, m.start.Add(7*claimDay))
		c.p.core.DeleteSchedule(m.schedule)
		end := m.start.Add(10 * claimDay)
		res := c.post(t, billing.DeclaredBilling{Subscriptions: []billing.DeclaredSubscription{c.subscription(m, "sub-ended", &billing.DeclaredEnd{At: end, EndReason: billing.EndReasonUser})}})
		require.Equal(t, []string{"sub-ended"}, res.Imported, "%v", res.Reasons)
		c.readAll(t, m)
		sub := onlySubscription(t, c.a.alpha, m.customer)
		require.Equal(t, billing.SubscriptionEnded, sub.Status, "reading history leaves the book's cancel")
		require.Positive(t, c.count(t, "payments", "subscription_id = $2", sub.ID.UUID()), "the read records the payments")
		for _, sale := range []nmimock.Sale{first, second} {
			require.Equal(t, 1, c.count(t, "payments", "subscription_id = $2 AND transaction_id = $3", sub.ID.UUID(), sale.TransactionID), "the past sale %s is recorded", sale.TransactionID)
		}
		require.Zero(t, c.count(t, "incidents", "(type = 'pull.charge.after_cancel' OR type = 'charge.unexpected' AND subject = 'after_cancel')"), "both charges precede the book's end even when canceled_at is absent")
	})

	t.Run("OR-J61-S21/a-chargeback-keeps-its-reason-over-a-books-pending-end", func(t *testing.T) {
		c := newClaimWorld(t)
		ann := c.schedule(t, c.now.Add(-4*claimDay), c.now.Add(3*claimDay))
		sale := c.p.core.AddScheduleSale(ann.schedule, ann.start)
		res := c.post(t, billing.DeclaredBilling{Subscriptions: []billing.DeclaredSubscription{c.subscription(ann, "sub-ann", nil)}})
		require.Equal(t, []string{"sub-ann"}, res.Imported, "%v", res.Reasons)
		fleet := quietFleet(t, c.a.world)
		wakeJobs(t, fleet, "openrails.psp_reads")
		eventually(t, func() bool {
			return c.stored(t, ann).Read != nil && c.count(t, "psp_reads", "reasons <> '{unverified}'") == 0
		}, 3*time.Minute, 100*time.Millisecond, "Ann's first read finishes")
		require.Equal(t, "active", c.stored(t, ann).Status, "NMI states a paid period")
		require.Equal(t, "verified", c.stored(t, ann).SyncStatus, "NMI states a paid period")
		sub := onlySubscription(t, c.a.alpha, ann.customer)
		require.Equal(t, 1, c.count(t, "payments", "subscription_id = $2 AND transaction_id = $3", sub.ID.UUID(), sale.TransactionID), "the read records her sale")
		require.Equal(t, 1, c.count(t, "subscriptions", "id = $2 AND payment_method_id IS NOT NULL", sub.ID.UUID()), "the read links the card NMI bills")

		// The book says she left; NMI still runs the schedule, so the book's
		// end waits for a read to end it.
		res = c.post(t, billing.DeclaredBilling{Subscriptions: []billing.DeclaredSubscription{
			c.subscription(ann, "sub-ann", &billing.DeclaredEnd{At: c.a.clock.Now(), EndReason: billing.EndReasonUser})}})
		require.Equal(t, []string{"sub-ann"}, res.Skipped, "%v", res.Reasons)
		require.Equal(t, billing.ImportReasonLiveAtProvider, billing.ImportReasonOf(res.Reasons["sub-ann"]))
		require.Equal(t, 1, c.count(t, "import_records", "object_id = $2 AND pending_end IS NOT NULL", sub.ID.UUID()), "the book's end is pending")
		eventually(t, func() bool {
			wakeJobs(t, fleet, "openrails.psp_reads")
			return c.count(t, "psp_reads", "reasons <> '{unverified}'") == 0
		}, 3*time.Minute, 100*time.Millisecond, "the conflict's read settles")

		// Her bank charges the sale back: a cancel that says why.
		status, body := nmiSignedDelivery(t, c.a, map[string]any{"event_id": "ann-chargeback", "event_type": "chargeback.batch.complete", "event_body": map[string]any{
			"merchant": map[string]string{"id": "critical-gateway"}, "count": 1,
			"chargebacks": []map[string]string{{"id": "cb-ann", "date": ann.start.UTC().Format(time.DateOnly), "cc_number": "************4242", "amount": "10.00", "reason_code": "10.4", "reason": "Fraud"}}}}, "ann-chargeback")
		require.Equal(t, http.StatusOK, status, body)
		waitDisputeJobs(t, c.a)
		canceled := subscriptionState(t, c.a, sub.ID, "ended")
		require.NotNil(t, canceled.EndReason)
		require.Equal(t, billing.EndReasonChargeback, *canceled.EndReason)
		require.Zero(t, c.count(t, "import_records", "object_id = $2 AND pending_end IS NOT NULL", sub.ID.UUID()), "the chargeback drops the book's pending end")

		// A read lands after it.
		before := c.stored(t, ann).Read
		c.a.clock.Advance(time.Hour)
		_, err := invoke[*billing.ProviderReadRequest](t.Context(), c.a.alpha, "CreateProviderRead", billing.CreateProviderReadParams{PSP: onlyPSP(t, c.a.alpha), Subscriptions: []billing.SubscriptionID{sub.ID}})
		require.NoError(t, err, "request a read after the chargeback")
		eventually(t, func() bool {
			wakeJobs(t, fleet, "openrails.psp_reads")
			s := c.stored(t, ann)
			return s.Read != nil && s.Read.After(*before) && c.count(t, "psp_reads", "reasons <> '{unverified}'") == 0
		}, 3*time.Minute, 100*time.Millisecond, "the read settles the canceled row")
		s := c.stored(t, ann)
		require.Equal(t, "ended", s.Status)
		require.Equal(t, "chargeback", s.EndReason, "the read never replaces the chargeback's reason")
		require.NotEmpty(t, cancelReason(t, c.a.world, c.a.alpha.MerchantID().UUID(), sub.ID.UUID()), "the chargeback's reason stays on its decision")
	})

	t.Run("OR-J61-S22/a-ccbill-end-keeps-the-members-reason-from-the-book", func(t *testing.T) {
		dataLink := ccbillmock.New()
		t.Cleanup(dataLink.Close)
		a := ccbillWebhookWorld(t, func(w *world) {
			declareCCBill(w, dataLink.URL())
			dataLink.SetClock(w.clock.Now)
			w.deps.ProviderEndpoints.CCBillWebhookSources = []string{"127.0.0.1/32"}
			// The refresh reads and ends live rows only under full writes.
			w.posture = "full"
		})
		armWorldDestructive(t, a.world, true)
		price := ccbillMemberPrice(t, a.alpha)
		now := a.clock.Now().UTC().Truncate(time.Second)
		lapsed, paid := now.Add(-48*time.Hour), now.Add(10*ccbillDay)
		late, member := billing.CustomerID(uuid.New()), billing.CustomerID(uuid.New())
		lateRow, lateSale := legacyCCBillMember(late, price, "0223344556600000901", "0812233445500000901", lapsed)
		memberRow, memberSale := legacyCCBillMember(member, price, "0223344556600000902", "0812233445500000902", paid)
		land := importLegacyCCBill(t, a, now)
		land(lateRow, lateSale)
		land(memberRow, memberSale)
		require.Equal(t, billing.SubscriptionActive, onlySubscription(t, a.alpha, member).Status, "CCBill's renewal pays her period")

		// The source records why each left: the late member her own cancel,
		// the other a merchant's, days ago. CCBill still bills her, so her end
		// waits on her record for CCBill to end her.
		decided := now.Add(-5 * 24 * time.Hour)
		lateRow.End = &billing.DeclaredEnd{At: lapsed, EndReason: billing.EndReasonUser}
		memberRow.End = &billing.DeclaredEnd{At: paid, CanceledAt: &decided, EndReason: billing.EndReasonMerchant}
		res, err := a.alpha.Merchant().Import(t.Context(), billing.DeclaredBilling{AsOf: now, DefaultPSP: billing.PSPRef{Key: "ccbill"},
			Subscriptions: []billing.DeclaredSubscription{lateRow, memberRow}})
		require.NoError(t, err)
		require.Empty(t, res.Blocked, "%v", res.Reasons)
		require.Contains(t, res.Skipped, memberRow.SourceID, "%v", res.Reasons)
		require.Equal(t, billing.ImportReasonLiveAtProvider, billing.ImportReasonOf(res.Reasons[memberRow.SourceID]))

		// No webhook came. DataLink lists a rebill that simply stopped after
		// the paid time ran out, and her own cancel inside it.
		dataLink.AddCancellation(ccbillmock.Cancellation{SubscriptionID: lateRow.RailSubscriptionID, At: now.Add(-30 * time.Minute), Expires: lapsed})
		dataLink.AddCancellation(ccbillmock.Cancellation{SubscriptionID: memberRow.RailSubscriptionID, At: now.Add(-2 * time.Hour), Expires: paid})
		fleet := quietFleet(t, a.world)
		refreshMerchant(t, fleet, a.alpha.MerchantID().UUID())

		for _, want := range []struct {
			customer billing.CustomerID
			why      string
		}{{late, "the read states no reason: the book's lands"}, {member, "CCBill's member cancel stands over the book's merchant end"}} {
			s := onlySubscription(t, a.alpha, want.customer)
			require.Equal(t, billing.SubscriptionEnded, s.Status, "the refresh ends it")
			require.NotNil(t, s.EndReason)
			require.Equal(t, billing.EndReasonUser, *s.EndReason, want.why)
		}
		kept := onlySubscription(t, a.alpha, member)
		require.NotNil(t, kept.CanceledAt)
		require.True(t, kept.CanceledAt.After(decided), "CCBill's dated cancel keeps its date, not the book's: %s", kept.CanceledAt)
		require.True(t, entitledTo(t, a.alpha, member, "ccbill:member"), "she keeps the time paid for")
		var pending int
		require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+pgx.Identifier{a.schema, "import_records"}.Sanitize()+" WHERE merchant_id = $1 AND pending_end IS NOT NULL",
			a.alpha.MerchantID().UUID()).Scan(&pending))
		require.Zero(t, pending, "each applied end is no longer pending")
		require.Empty(t, dataLink.Mutations(), "nothing is written to CCBill")
	})

	t.Run("OR-J61-S47/a-books-reason-and-date-survive-the-providers-later-reads", func(t *testing.T) {
		c := newClaimWorld(t)
		members, subs, ends, fleet := c.liveReadMembers(t, 1)
		m, sub, end := members[0], subs[0], ends[0]

		decided := c.now.Add(-2 * claimDay)
		res := c.post(t, billing.DeclaredBilling{Subscriptions: []billing.DeclaredSubscription{
			c.subscription(m, "sub-held-0", &billing.DeclaredEnd{At: end, CanceledAt: &decided, EndReason: billing.EndReasonUser}),
		}})
		require.Equal(t, []string{"sub-held-0"}, res.Skipped, "%v", res.Reasons)
		require.Equal(t, billing.ImportReasonLiveAtProvider, billing.ImportReasonOf(res.Reasons["sub-held-0"]))
		require.Equal(t, 1, c.count(t, "import_records", "object_id = $2 AND pending_end->>'end_reason' = 'user'", sub.ID.UUID()))

		c.p.core.DeleteSchedule(m.schedule)
		require.NoError(t, c.p.persist(t.Context()))
		c.a.clock.Advance(time.Hour)
		ids := []billing.SubscriptionID{sub.ID}
		_, err := invoke[*billing.ProviderReadRequest](t.Context(), c.a.alpha, "CreateProviderRead", billing.CreateProviderReadParams{PSP: onlyPSP(t, c.a.alpha), Subscriptions: ids})
		require.NoError(t, err)
		eventually(t, func() bool {
			wakeJobs(t, fleet, "openrails.psp_reads")
			return c.stored(t, m).Status == "ended"
		}, time.Minute, 100*time.Millisecond, "the provider read ends the subscription")
		s := c.stored(t, m)
		require.Equal(t, "user", s.EndReason)
		require.NotNil(t, s.Canceled)
		require.True(t, decided.Equal(*s.Canceled), "the read applies the book's decision date")
		require.NotNil(t, s.Ended)
		require.True(t, end.Equal(*s.Ended), "the end is the paid-through date")
		require.Zero(t, c.count(t, "import_records", "pending_end IS NOT NULL"))

		c.a.clock.Advance(time.Hour)
		_, err = invoke[*billing.ProviderReadRequest](t.Context(), c.a.alpha, "CreateProviderRead", billing.CreateProviderReadParams{PSP: onlyPSP(t, c.a.alpha), Subscriptions: ids})
		require.NoError(t, err)
		eventually(t, func() bool {
			wakeJobs(t, fleet, "openrails.psp_reads")
			return c.count(t, "psp_reads", "reasons <> '{unverified}'") == 0
		}, time.Minute, 100*time.Millisecond, "the later provider read settles")
		s = c.stored(t, m)
		require.Equal(t, "user", s.EndReason, "a later read keeps the book's reason")
		require.NotNil(t, s.Canceled, "a later read keeps the book's decision date")
		require.True(t, decided.Equal(*s.Canceled), "a later read keeps the book's decision date (got %s, want %s)", *s.Canceled, decided)
		require.NotNil(t, s.Ended, "a later read keeps the paid-through date")
		require.True(t, end.Equal(*s.Ended), "a later read keeps the paid-through date (got %s, want %s)", *s.Ended, end)
		require.Zero(t, c.count(t, "actions", "true"))
		require.Empty(t, c.p.core.Calls())
	})

	t.Run("OR-J61-S56/a-stripe-cancel-date-keeps-the-books-reason-on-later-reads", func(t *testing.T) {
		tw := newTrailWorld(t, "stripe")
		tw.stripe.AddProduct("prod_held_end", "Membership")
		tw.stripe.AddPrice(stripemock.Price{ID: "price_held_end", Product: "prod_held_end", Amount: 1500, Interval: "month"})
		price := tw.mapStripe(t, tw.stripeProduct(t, "held-end", "member:held-end"), "stripe-held-end", "price_held_end")
		start := tw.clock.Now().Add(-24 * time.Hour)
		end := start.AddDate(0, 1, 0)
		customer := customerOf(tw.alice)
		remoteCustomer := tw.stripe.AddCustomer(tw.alice.Email, "Alice", nil)
		schedule := tw.stripe.AddSubscription(remoteCustomer, "pm_held_end", "price_held_end", 1500, start, end)
		tw.stripe.TagSubscription(schedule, "user_id", tw.alice.ID, start)
		tw.invoicePaid(t, schedule)
		completedOnce(t, tw.fleet, kindConverge)
		sub := onlySubscription(t, tw.alpha, customer)
		require.Equal(t, billing.SubscriptionActive, sub.Status)

		bookDate := start.Add(time.Hour)
		book := billing.DeclaredBilling{AsOf: tw.clock.Now(), DefaultPSP: billing.PSPRef{Key: "stripe"},
			Subscriptions: []billing.DeclaredSubscription{{
				SourceID: "held-end", Customer: customer, Price: price.ID, Rail: billing.RailStripe, RailSubscriptionID: schedule,
				End: &billing.DeclaredEnd{At: end, CanceledAt: &bookDate, EndReason: billing.EndReasonMerchant},
			}},
		}
		got, err := tw.alpha.Merchant().Import(t.Context(), book)
		require.NoError(t, err)
		require.Equal(t, billing.ImportReasonLiveAtProvider, billing.ImportReasonOf(got.Reasons["held-end"]))

		tw.clock.Advance(time.Hour)
		providerDate := tw.clock.Now().Truncate(time.Second)
		remote := tw.stripe.EndSubscription(schedule, "")
		for range 2 {
			before := lastJob(t, tw.fleet, kindConverge)
			tw.send(t, "customer.subscription.deleted", remote)
			completedOnce(t, tw.fleet, kindConverge)
			require.Greater(t, lastJob(t, tw.fleet, kindConverge), before)
			ended, err := tw.alpha.Subscriptions().Get(t.Context(), sub.ID)
			require.NoError(t, err)
			require.Equal(t, billing.SubscriptionEnded, ended.Status)
			require.NotNil(t, ended.CanceledAt)
			sameInstant(t, providerDate, *ended.CanceledAt)
			require.NotNil(t, ended.EndReason)
			require.Equal(t, billing.EndReasonMerchant, *ended.EndReason)
			tw.clock.Advance(time.Hour)
		}
	})

	t.Run("OR-J61-S40/http-client-pages-billing-imports-over-1-mib-idempotently", func(t *testing.T) {
		dataLink := ccbillmock.New()
		t.Cleanup(dataLink.Close)
		a := ccbillWebhookWorld(t, func(w *world) {
			declareCCBill(w, dataLink.URL())
			dataLink.SetClock(w.clock.Now)
		})
		price := ccbillMemberPrice(t, a.alpha)
		now := a.clock.Now().UTC().Truncate(time.Second)

		const count = 2600
		book := billing.DeclaredBilling{
			AsOf:          now,
			DefaultPSP:    billing.PSPRef{Key: "ccbill"},
			Customers:     make([]billing.DeclaredCustomer, 0, count),
			Subscriptions: make([]billing.DeclaredSubscription, 0, count),
		}
		for i := range count {
			cid := billing.CustomerID(uuid.New())
			started := now.Add(-time.Duration(i+1) * time.Minute)
			book.Customers = append(book.Customers, billing.DeclaredCustomer{
				Customer:  cid,
				CreatedAt: &started,
				Contact: &billing.DeclaredContact{
					Email:    fmt.Sprintf("legacy-member-%05d@example.test", i),
					Username: fmt.Sprintf("legacy_member_%05d", i),
					Name:     fmt.Sprintf("Legacy Member %05d", i),
				},
			})
			book.Subscriptions = append(book.Subscriptions, billing.DeclaredSubscription{
				SourceID:           fmt.Sprintf("ccbill-legacy-%05d-%s", i, cid.String()),
				Customer:           cid,
				Price:              price,
				Rail:               billing.RailCCBill,
				RailSubscriptionID: fmt.Sprintf("0229900000000%06d", i),
				StartedAt:          &started,
			})
		}
		fullRaw, err := json.Marshal(book)
		require.NoError(t, err)
		require.Greater(t, len(fullRaw), 1<<20, "book payload must exceed 1 MiB")

		// A single unpaged HTTP request past 1 MiB is still refused 413 by the server.
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, a.server.URL+"/v1/billing-import", bytes.NewReader(fullRaw))
		require.NoError(t, err)
		req.Header.Set("Authorization", "Bearer "+a.alphaKey.Secret)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set(merchant.ExpectedHeader, a.alpha.MerchantID().String())
		rawResp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		_, _ = io.ReadAll(rawResp.Body)
		_ = rawResp.Body.Close()
		require.Equal(t, http.StatusRequestEntityTooLarge, rawResp.StatusCode, "single >1 MiB HTTP POST must be refused 413")

		// The remote HTTP Client transparently pages the same >1 MiB book under the cap.
		var httpPosts atomic.Int32
		var maxPageBytes atomic.Int64
		rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if req.Method == http.MethodPost && req.URL.Path == "/v1/billing-import" {
				httpPosts.Add(1)
				if req.ContentLength > maxPageBytes.Load() {
					maxPageBytes.Store(req.ContentLength)
				}
			}
			return http.DefaultTransport.RoundTrip(req)
		})
		remote, err := openrails.NewRemote(a.server.URL, openrails.RemoteOptions{
			Credentials: map[billing.MerchantID]openrails.RemoteCredential{
				a.alpha.MerchantID(): {APIKey: a.alphaKey.Secret},
			},
			HTTPClient: &http.Client{Transport: rt},
		})
		require.NoError(t, err)
		defer func() { _ = remote.Close(t.Context()) }()
		client, err := remote.Merchant(a.alpha.MerchantID())
		require.NoError(t, err)

		res, err := client.Merchant().Import(t.Context(), book)
		require.NoError(t, err)
		require.Greater(t, httpPosts.Load(), int32(1), "book >1 MiB must be split across multiple HTTP posts")
		require.LessOrEqual(t, maxPageBytes.Load(), int64(1<<20), "every HTTP page must stay within 1 MiB")
		require.Len(t, res.Imported, count)
		require.Empty(t, res.Blocked, "%v", res.Reasons)

		// Replaying the same >1 MiB book over HTTP is idempotent.
		replay, err := client.Merchant().Import(t.Context(), book)
		require.NoError(t, err)
		require.Empty(t, replay.Imported)
		require.Len(t, replay.Skipped, count)
		require.Empty(t, replay.Blocked, "%v", replay.Reasons)
	})

	t.Run("OR-J61-S43/a-card-re-sent-with-another-vault-moves-its-card", func(t *testing.T) {
		c := newClaimWorld(t)
		vaultA := c.p.core.AddVault(nmimock.Card{Brand: "visa", Last4: "4242"})
		vaultB := c.p.core.AddVault(nmimock.Card{Brand: "mastercard", Last4: "4444"})
		pm := billing.DeclaredPaymentMethod{SourceID: "customers_vaults:1", Customer: billing.CustomerID(uuid.New()), Rail: "nmi", RailCustomerRef: vaultA}
		book := billing.DeclaredBilling{PaymentMethods: []billing.DeclaredPaymentMethod{pm}}
		res := c.post(t, book)
		require.Equal(t, []string{pm.SourceID}, res.Imported, "%v", res.Reasons)

		where := " FROM " + pgx.Identifier{c.a.schema, "payment_methods"}.Sanitize() + " WHERE merchant_id = $1 AND customer_id = $2"
		merchantID, customerID := c.a.alpha.MerchantID().UUID(), pm.Customer.UUID()
		var firstID uuid.UUID
		require.NoError(t, c.a.pool.QueryRow(t.Context(), "SELECT id"+where, merchantID, customerID).Scan(&firstID))

		book.PaymentMethods[0].RailCustomerRef = vaultB
		res = c.post(t, book)
		require.Equal(t, []string{pm.SourceID}, res.Updated, "%v", res.Reasons)
		require.Empty(t, res.Imported)
		require.Equal(t, 1, c.count(t, "payment_methods", "customer_id = $2", customerID))
		var id uuid.UUID
		var status, ref, syncStatus string
		require.NoError(t, c.a.pool.QueryRow(t.Context(), "SELECT id, status, rail_customer_ref, sync_status"+where,
			merchantID, customerID).Scan(&id, &status, &ref, &syncStatus))
		require.Equal(t, firstID, id)
		require.Equal(t, "active", status)
		require.Equal(t, vaultB, ref)
		require.Equal(t, "unverified", syncStatus)

		res = c.post(t, book)
		require.Equal(t, []string{pm.SourceID}, res.Skipped, "%v", res.Reasons)
	})

	t.Run("OR-J61-S44/a-later-books-other-terms-are-kept-and-said", func(t *testing.T) {
		c := newClaimWorld(t)
		m := c.schedule(t, c.now.Add(-claimDay), c.now.Add(6*claimDay))
		sub := c.subscription(m, "subscriptions:1", nil)
		book := billing.DeclaredBilling{Subscriptions: []billing.DeclaredSubscription{sub}}
		res := c.post(t, book)
		require.Equal(t, []string{sub.SourceID}, res.Imported, "%v", res.Reasons)

		priceQuery := "SELECT price_id FROM " + pgx.Identifier{c.a.schema, "subscriptions"}.Sanitize() + " WHERE merchant_id = $1 AND rail_subscription_id = $2"
		merchantID := c.a.alpha.MerchantID().UUID()
		var landedPrice, heldPrice uuid.UUID
		require.NoError(t, c.a.pool.QueryRow(t.Context(), priceQuery, merchantID, m.schedule).Scan(&landedPrice))

		price19, _ := newMonthlyNMIPrices(t, c)
		book.Subscriptions[0].Price = price19
		res = c.post(t, book)
		require.Equal(t, []string{sub.SourceID}, res.Skipped, "%v", res.Reasons)
		require.Equal(t, billing.ImportReasonTermsKept, billing.ImportReasonOf(res.Reasons[sub.SourceID]))
		require.NoError(t, c.a.pool.QueryRow(t.Context(), priceQuery, merchantID, m.schedule).Scan(&heldPrice))
		require.Equal(t, landedPrice, heldPrice)

		other, err := invoke[*billing.Product](t.Context(), c.a.alpha, "CreateProduct", billing.CreateProductParams{Key: "other-membership", DisplayName: "Other membership", Entitlements: []string{"nmi:other"}})
		require.NoError(t, err)
		book.Subscriptions[0].Price = ""
		book.Subscriptions[0].Product = other.ID
		res = c.post(t, book)
		require.Equal(t, []string{sub.SourceID}, res.Skipped, "%v", res.Reasons)
		require.Equal(t, billing.ImportReasonTermsKept, billing.ImportReasonOf(res.Reasons[sub.SourceID]))

		book.Subscriptions[0] = sub
		res = c.post(t, book)
		require.Equal(t, []string{sub.SourceID}, res.Skipped, "%v", res.Reasons)
		require.NotContains(t, res.Reasons, sub.SourceID)

		end1, end2 := c.now.Add(10*claimDay), c.now.Add(40*claimDay)
		purchase := billing.DeclaredPurchase{
			SourceID: "wallet_transactions:1", Customer: billing.CustomerID(uuid.New()), Rail: "nmi",
			TransactionID: "8000000001", PaidAt: c.now.Add(-2 * claimDay),
			Lines: []billing.DeclaredPurchaseLine{{Product: onlySubscriptionProduct(t, c), AccessEndsAt: &end1}},
		}
		book = billing.DeclaredBilling{Purchases: []billing.DeclaredPurchase{purchase}}
		res = c.post(t, book)
		require.Equal(t, []string{purchase.SourceID}, res.Imported, "%v", res.Reasons)

		book.Purchases[0].Lines[0].AccessEndsAt = &end2
		res = c.post(t, book)
		require.Equal(t, []string{purchase.SourceID}, res.Skipped, "%v", res.Reasons)
		require.Equal(t, billing.ImportReasonTermsKept, billing.ImportReasonOf(res.Reasons[purchase.SourceID]))
		var grantEnd time.Time
		require.NoError(t, c.a.pool.QueryRow(t.Context(), "SELECT ends_at FROM "+pgx.Identifier{c.a.schema, "product_access"}.Sanitize()+
			" WHERE merchant_id = $1 AND customer_id = $2 AND source_type = 'grant'", merchantID, purchase.Customer.UUID()).Scan(&grantEnd))
		sameInstant(t, end1.Truncate(time.Microsecond), grantEnd)

		book.Purchases[0].Lines[0].AccessEndsAt = &end1
		res = c.post(t, book)
		require.Equal(t, []string{purchase.SourceID}, res.Skipped, "%v", res.Reasons)
		require.NotContains(t, res.Reasons, purchase.SourceID)
	})
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// liveReadMembers imports paid members and settles their live schedules while
// readonly and disarmed, recording a pending end on the first row.
func (c *claimWorld) liveReadMembers(t *testing.T, n int) ([]claimed, []billing.Subscription, []time.Time, *river.Client[pgx.Tx]) {
	t.Helper()
	var members []claimed
	var book billing.DeclaredBilling
	for i := range n {
		m := c.schedule(t, c.now.Add(-4*claimDay), c.now.Add(3*claimDay))
		c.p.core.AddScheduleSale(m.schedule, m.start)
		members = append(members, m)
		book.Subscriptions = append(book.Subscriptions, c.subscription(m, fmt.Sprintf("sub-held-%d", i), nil))
	}
	res := c.post(t, book)
	require.Empty(t, res.Blocked, "%v", res.Reasons)
	require.Len(t, res.Imported, n)
	fleet := quietFleet(t, c.a.world)
	wakeJobs(t, fleet, "openrails.psp_reads")
	eventually(t, func() bool {
		for _, m := range members {
			if c.stored(t, m).Read == nil {
				return false
			}
		}
		return c.count(t, "psp_reads", "reasons <> '{unverified}'") == 0
	}, 3*time.Minute, 100*time.Millisecond, "the live schedules' reads settle")
	var subs []billing.Subscription
	var ends []time.Time
	for _, m := range members {
		s := c.stored(t, m)
		require.Equal(t, "active", s.Status, "NMI states a paid period")
		require.Equal(t, "verified", s.SyncStatus, "NMI states a paid period")
		require.NotNil(t, s.PeriodEnd, "the sale places its paid period")
		ends = append(ends, *s.PeriodEnd)
		sub := onlySubscription(t, c.a.alpha, m.customer)
		subs = append(subs, sub)
	}

	settle(t, fleet, "openrails.psp_reads")
	res = c.post(t, billing.DeclaredBilling{Subscriptions: []billing.DeclaredSubscription{c.subscription(members[0], "sub-held-0", &billing.DeclaredEnd{At: ends[0], EndReason: billing.EndReasonUser})}})
	require.Equal(t, []string{"sub-held-0"}, res.Skipped, "%v", res.Reasons)
	require.Contains(t, res.Reasons["sub-held-0"], "live_at_provider", "the active row keeps a pending end")
	require.Equal(t, 1, c.count(t, "import_records", "object_id = $2 AND pending_end->>'end_reason' = 'user'", subs[0].ID.UUID()), "the first end is pending")
	return members, subs, ends, fleet
}

// accessUntil checks both sides of the member's stated end.
func (c *claimWorld) accessUntil(t *testing.T, m claimed, end time.Time) {
	t.Helper()
	for _, check := range []struct {
		at   time.Time
		want bool
	}{{end.Add(-time.Minute), true}, {end.Add(time.Hour), false}} {
		got, err := c.a.alpha.Entitlements().Check(t.Context(), billing.CheckEntitlementsParams{CustomerID: m.customer, Entitlements: []string{"nmi:member"}, At: check.at})
		require.NoError(t, err, "check access at %s", check.at)
		require.Equal(t, check.want, got.Entitlements["nmi:member"], "access at %s ends at %s", check.at, end)
	}
}

// graceWindows is a subscription's derived renewal/book-grace windows: how many
// exist via ListEntitlementGrants, and when each one still open starts.
func graceWindows(t *testing.T, a *authorityWorld, subscription uuid.UUID) (int, []time.Time) {
	t.Helper()
	var custID uuid.UUID
	require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT customer_id FROM "+
		pgx.Identifier{a.schema, "subscriptions"}.Sanitize()+" WHERE merchant_id = $1 AND id = $2",
		a.alpha.MerchantID().UUID(), subscription).Scan(&custID))
	page, err := invoke[*billing.ListPage[billing.EntitlementGrant]](t.Context(), a.alpha, "ListEntitlementGrants", billing.EntitlementGrantListParams{
		CustomerIDs: []billing.CustomerID{billing.CustomerID(custID)},
	})
	require.NoError(t, err)
	var n int
	var open []time.Time
	wantSourceID := billing.SubscriptionID(subscription).String()
	for _, g := range page.Items {
		if g.SourceType == billing.EntitlementGrantSourceGrace && g.SourceID == wantSourceID {
			n++
			if g.RevokedAt == nil && g.EndsAt == nil {
				open = append(open, g.StartsAt)
			}
		}
	}
	return n, open
}

// movementKinds is the customer's MRR movements as kind@instant.
func (c *claimWorld) movementKinds(t *testing.T, customer billing.CustomerID) map[string]time.Time {
	t.Helper()
	rows := mrrDerived(t, c.a.world, c.a.alpha.MerchantID().UUID(), settledBy(t, c.a.world),
		"SELECT kind, occurred_at FROM mrr_mv WHERE customer_id = $2 ORDER BY occurred_at", customer.UUID())
	defer rows.Close()
	out := map[string]time.Time{}
	for rows.Next() {
		var kind string
		var at time.Time
		require.NoError(t, rows.Scan(&kind, &at))
		_, dup := out[kind]
		require.False(t, dup, "one %s movement", kind)
		out[kind] = at
	}
	require.NoError(t, rows.Err())
	return out
}

// kindsOf is a movement map's kinds, sorted.
func kindsOf(m map[string]time.Time) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

// priceKeyOf is the key of the price the member's subscription bills.
func priceKeyOf(t *testing.T, c *claimWorld, m claimed) string {
	t.Helper()
	var key string
	require.NoError(t, c.a.pool.QueryRow(t.Context(), "SELECT p.key FROM "+pgx.Identifier{c.a.schema, "subscriptions"}.Sanitize()+" s JOIN "+
		pgx.Identifier{c.a.schema, "prices"}.Sanitize()+" p ON p.merchant_id = s.merchant_id AND p.id = s.price_id WHERE s.merchant_id = $1 AND s.rail_subscription_id = $2",
		c.a.alpha.MerchantID().UUID(), m.schedule).Scan(&key))
	return key
}

// onlySubscriptionProduct is the world's membership product.
func onlySubscriptionProduct(t *testing.T, c *claimWorld) billing.ProductID {
	t.Helper()
	products, err := invoke[*billing.ListPage[billing.Product]](t.Context(), c.a.alpha, "ListProducts", billing.ProductListParams{Keys: []string{"nmi-membership"}})
	require.NoError(t, err)
	require.Len(t, products.Items, 1)
	return products.Items[0].ID
}

// A returning customer: MRR from none is a reactivation when a payment of an
// earlier subscription is recorded, else new.
func TestReturningCustomer(t *testing.T) {
	t.Run("OR-J59-S12/a-return-after-a-paid-subscription-is-a-reactivation", func(t *testing.T) {
		c := newClaimWorld(t)
		earlier, ended := c.now.Add(-200*claimDay).Truncate(time.Second), c.now.Add(-100*claimDay).Truncate(time.Second)
		// Each subscribes ten days ago; Ann and Cal subscribed before, Ann's
		// earlier charge approved and Cal's declined; Bea never did.
		var book billing.DeclaredBilling
		var settled []claimed
		subscriber := func(name string, before string) claimed {
			m := c.schedule(t, c.now.Add(-10*claimDay), c.now.Add(4*claimDay))
			c.p.core.AddScheduleSale(m.schedule, m.start)
			book.Customers = append(book.Customers, billing.DeclaredCustomer{Customer: m.customer})
			book.Subscriptions = append(book.Subscriptions, c.subscription(m, name, nil))
			settled = append(settled, m)
			if before == "" {
				return m
			}
			vault := c.p.core.AddVault(nmimock.Card{Brand: "visa", Last4: "4242"})
			id := c.p.core.AddSchedule(nmimock.Schedule{Vault: vault, Plan: "weekly", Amount: "10.00", Days: 7, Created: earlier, NextBilling: earlier.Add(7 * claimDay), Order: "earlier-" + name})
			sale := c.p.core.AddScheduleSale(id, earlier)
			if before == "declined" {
				c.p.core.EditSale(sale.TransactionID, func(s *nmimock.Sale) { s.Declined = "200" })
			}
			c.p.core.DeleteSchedule(id)
			prior := claimed{customer: m.customer, schedule: id, vault: vault, start: earlier}
			book.Subscriptions = append(book.Subscriptions, c.subscription(prior, name+"-earlier", &billing.DeclaredEnd{At: ended, EndReason: billing.EndReasonUser}))
			settled = append(settled, prior)
			return m
		}
		ann, cal, bea := subscriber("ann", "approved"), subscriber("cal", "declined"), subscriber("bea", "")
		res := c.post(t, book)
		require.Empty(t, res.Blocked, "%v", res.Reasons)
		fleet := c.readAll(t, settled...)
		settleBookReadJobs(t, fleet)
		require.Equal(t, 1, c.count(t, "psp_sync_state", "history_watermark_at <= $2", earlier),
			"NMI account history covers the earlier subscriptions")

		movedAt := func(m claimed, kind string) int {
			return c.derivedCount(t, "mrr_mv", "customer_id = $2 AND kind = $3 AND occurred_at BETWEEN $4::timestamptz - interval '1 second' AND $4::timestamptz + interval '1 second'",
				m.customer.UUID(), kind, m.start)
		}
		eventually(t, func() bool { return movedAt(ann, "reactivation") == 1 }, time.Minute, 100*time.Millisecond,
			"Ann paid for her earlier subscription: her return is a reactivation")
		require.Zero(t, movedAt(ann, "new"))
		require.Equal(t, 1, movedAt(cal, "new"), "Cal's earlier subscription never paid: his MRR is new (reactivations: %d)", movedAt(cal, "reactivation"))
		require.Zero(t, movedAt(cal, "reactivation"))
		require.Equal(t, 1, movedAt(bea, "new"), "Bea never subscribed before")
	})
}
