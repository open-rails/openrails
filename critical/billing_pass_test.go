//go:build integration

package critical_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/controls"
	"github.com/open-rails/openrails/internal/nmimock"
	riverjobs "github.com/open-rails/openrails/internal/river"
	"github.com/open-rails/openrails/internal/stripemock"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/stretchr/testify/require"
)

// billingPass is the hourly pass as River queues it: one attempt, one while
// one is unfinished.
type billingPass struct{}

func (billingPass) Kind() string { return "openrails.billing_pass" }

func (billingPass) InsertOpts() river.InsertOpts { return riverjobs.BillingPassArgs{}.InsertOpts() }

// quietFleet is a started fleet with no periodic pass: each pass is the
// test's, at the hour it says.
func quietFleet(t *testing.T, w *world) *river.Client[pgx.Tx] {
	t.Helper()
	fleet := hostFleet(t, w, 2)
	fleet.PeriodicJobs().Clear()
	require.NoError(t, w.engine.Start(t.Context()))
	require.NoError(t, fleet.Start(t.Context()))
	return fleet
}

// runPass runs one billing pass and the merchants' due work it queued, and
// reports whether the pass failed.
func runPass(t *testing.T, fleet *river.Client[pgx.Tx]) bool {
	t.Helper()
	failed := runOnce(t, fleet, billingPass{})
	dueWorkDone(t, fleet)
	// The accepted operations run now, not at River's next scheduler tick or
	// retry; each worker checks its eligibility at the business clock.
	jobs, err := fleet.JobList(t.Context(), river.NewJobListParams().Kinds("openrails.provider_operation"))
	require.NoError(t, err)
	for _, op := range jobs.Jobs {
		if jobWaits(fleet, op) {
			_, err = fleet.JobRetry(t.Context(), op.ID)
			require.NoError(t, err)
		}
	}
	return failed
}

// runOnce queues one job until it runs and reports whether it failed.
func runOnce(t *testing.T, fleet *river.Client[pgx.Tx], args river.JobArgs) bool {
	t.Helper()
	finished := finishPass(t, fleet, args.Kind(), func() []int64 {
		job, err := fleet.Insert(t.Context(), args, nil)
		require.NoError(t, err)
		return []int64{job.Job.ID}
	})
	return finished[0].Kind == river.EventKindJobFailed
}

// dueWorkDone waits until no merchant's due work is queued, running or
// waiting for the run before it. A run snoozed behind an earlier one runs as
// soon as none is going, as it would at its snooze's end, rather than fifteen
// seconds and a scheduler tick later.
func dueWorkDone(t *testing.T, fleet *river.Client[pgx.Tx]) {
	t.Helper()
	eventually(t, func() bool {
		list, err := fleet.JobList(t.Context(), river.NewJobListParams().Kinds("openrails.merchant_due").
			States(rivertype.JobStateAvailable, rivertype.JobStatePending, rivertype.JobStateRunning, rivertype.JobStateScheduled).First(100))
		require.NoError(t, err)
		going := slices.ContainsFunc(list.Jobs, func(job *rivertype.JobRow) bool { return job.State == rivertype.JobStateRunning })
		for _, job := range list.Jobs {
			if !going && jobWaits(fleet, job) {
				_, err := fleet.JobRetry(t.Context(), job.ID)
				require.NoError(t, err)
			}
		}
		return len(list.Jobs) == 0
	}, time.Minute, 20*time.Millisecond, "the merchants' due work the pass queued runs")
}

// finishPass queues one round of jobs of kind with insert and returns their
// finishes. A pass queued while one is unfinished is that one.
func finishPass(t *testing.T, fleet *river.Client[pgx.Tx], kind string, insert func() []int64) []*river.Event {
	t.Helper()
	return finishJobs(t, fleet, insert)
}

// finishJobs queues one round of jobs with insert and returns their finishes.
func finishJobs(t *testing.T, fleet *river.Client[pgx.Tx], insert func() []int64) []*river.Event {
	t.Helper()
	events, unsubscribe := fleet.Subscribe(river.EventKindJobCompleted, river.EventKindJobFailed)
	defer unsubscribe()
	waiting := map[int64]bool{}
	for _, id := range insert() {
		waiting[id] = true
	}
	deadline := time.NewTimer(60 * time.Second)
	defer deadline.Stop()
	var finished []*river.Event
	for len(waiting) != 0 {
		select {
		case event := <-events:
			if event != nil && waiting[event.Job.ID] {
				finished = append(finished, event)
				delete(waiting, event.Job.ID)
			}
		case <-deadline.C:
			t.Fatalf("jobs did not finish: %v", waiting)
		}
	}
	return finished
}

// openInvoices counts the invoices still open in storage.
func openCheckoutSessions(t *testing.T, w *world) int {
	t.Helper()
	var n int
	require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+pgx.Identifier{w.schema, "checkout_sessions"}.Sanitize()+" WHERE status = 'open'").Scan(&n))
	return n
}

// blockedBy counts the sessions waiting on a lock the holder session holds.
func blockedBy(t *testing.T, w *world, holder int32) int {
	t.Helper()
	var n int
	require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT count(*) FROM pg_stat_activity WHERE $1::int = ANY(pg_blocking_pids(pid))", holder).Scan(&n))
	return n
}

// holdRow takes lock (FOR UPDATE, FOR NO KEY UPDATE) on the table's row id, as
// a writer would, until unlock: whatever reaches for it waits.
func holdRow(t *testing.T, w *world, table string, id uuid.UUID, lock string) (holder int32, unlock func()) {
	t.Helper()
	conn, err := w.pool.Acquire(t.Context())
	require.NoError(t, err)
	tx, err := conn.Begin(t.Context())
	require.NoError(t, err)
	var once sync.Once
	unlock = func() {
		once.Do(func() {
			_ = tx.Rollback(context.Background())
			conn.Release()
		})
	}
	t.Cleanup(unlock)
	tag, err := tx.Exec(t.Context(), "SELECT 1 FROM "+pgx.Identifier{w.schema, table}.Sanitize()+" WHERE id = $1 "+lock, id)
	require.NoError(t, err)
	require.Positive(t, tag.RowsAffected(), "no %s row %s to hold", table, id)
	require.NoError(t, tx.QueryRow(t.Context(), "SELECT pg_backend_pid()").Scan(&holder))
	return holder, unlock
}

// dueRuns is the merchant's due-work jobs River holds, oldest first.
func dueRuns(t *testing.T, fleet *river.Client[pgx.Tx], merchant billing.MerchantID) []*rivertype.JobRow {
	t.Helper()
	jobs, err := fleet.JobList(t.Context(), river.NewJobListParams().Kinds(controls.DueKind).First(100))
	require.NoError(t, err)
	var runs []*rivertype.JobRow
	for _, job := range jobs.Jobs {
		var args controls.DueArgs
		require.NoError(t, json.Unmarshal(job.EncodedArgs, &args))
		if args.MerchantID == merchant.UUID() {
			runs = append(runs, job)
		}
	}
	return runs
}

// awaitAnyJob waits for the first of the jobs to finish.
func awaitAnyJob(t *testing.T, events <-chan *river.Event, ids map[int64]bool) *river.Event {
	t.Helper()
	deadline := time.NewTimer(60 * time.Second)
	defer deadline.Stop()
	for {
		select {
		case event := <-events:
			if event != nil && ids[event.Job.ID] {
				return event
			}
		case <-deadline.C:
			t.Fatal("no billing pass finished")
		}
	}
}

// reported tells whether the job recorded a pass report.
func reported(t *testing.T, w *world, job int64) bool {
	t.Helper()
	var ok bool
	require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT metadata ? 'output' FROM "+pgx.Identifier{w.schema + "_river", "river_job"}.Sanitize()+" WHERE id = $1", job).Scan(&ok))
	return ok
}

// nextHour is the top of the UTC hour after at: the next pass.
func nextHour(at time.Time) time.Time { return at.UTC().Truncate(time.Hour).Add(time.Hour) }

func entitled(t *testing.T, client *openrails.Client, customer billing.CustomerID, entitlement string) bool {
	t.Helper()
	access, err := client.Access().Check(t.Context(), billing.CheckEntitlementsParams{CustomerID: customer, Entitlements: []string{entitlement}})
	require.NoError(t, err)
	return access.Entitlements[entitlement]
}

func grantExpired(t *testing.T, client *openrails.Client, id billing.WalletGrantID) int64 {
	t.Helper()
	g, err := invoke[*billing.WalletGrant](t.Context(), client, "GetWalletGrant", id)
	require.NoError(t, err)
	return parseDec(t, g.ExpiredAmount, decScale(t, client, string(g.Currency)))
}

// suspendHeld declares the built-in schedule with held renewals suspended at
// their allowance.
func suspendHeld(w *world) {
	m := cfgMerchant(w.cfg, "alpha")
	m.MerchantSettings.DunningPolicy = &billing.DunningPolicy{Tiers: []billing.DunningTier{
		{MaxCycleHours: 96}, {MaxCycleHours: 672, RetryAfterHours: []int{24, 48}}, {RetryAfterHours: []int{48, 96, 144, 216}},
	}, AccessWhileRenewalHeld: billing.DunningAccessSuspend}
	setCfgMerchant(&w.cfg, "alpha", m)
}

func TestBillingPass(t *testing.T) {
	t.Run("OR-J27-S20/a-running-subscriptions-access-is-ended-by-canceling-it-never-window-by-window", func(t *testing.T) {
		a, p, sub := purchasedMembershipWith(t, 7*24, suspendHeld)
		due := *sub.CurrentPeriodEndsAt
		customer := sub.CustomerID
		windows := func(source string) []billing.ProductAccessGrant {
			page, err := invoke[*billing.ListPage[billing.ProductAccessGrant]](t.Context(), a.alpha, "ListProductAccess", billing.ProductAccessListParams{CustomerIDs: []billing.CustomerID{customer}})
			require.NoError(t, err)
			var out []billing.ProductAccessGrant
			for _, w := range page.Items {
				if string(w.SourceType) == source {
					out = append(out, w)
				}
			}
			return out
		}
		// Revoking a window of a subscription that still bills is refused: the
		// next renewal would grant it again while the customer kept paying.
		for _, source := range []string{"subscription", "grace"} {
			ws := windows(source)
			require.NotEmpty(t, ws, source)
			status, raw := a.request(t, http.MethodPost, "/v1/admin/product-access/"+ws[0].ID.String()+"/revoke", a.alphaKey.Secret, billing.RevokeProductAccessParams{Reason: "account under review"})
			require.Equal(t, http.StatusConflict, status, "%s: %s", source, raw)
			require.Contains(t, string(raw), `"code":"resource_conflict"`)
			require.Contains(t, string(raw), sub.ID.String(), "the refusal names the subscription to cancel")
		}
		require.True(t, entitled(t, a.alpha, customer, "membership:paid"), "a refused revoke changes nothing")

		// Canceling it with its access revoked ends access and billing at once:
		// a later pass neither charges it nor grants its grace again.
		_, err := a.alpha.Subscriptions().Cancel(t.Context(), sub.ID, billing.CancelSubscriptionParams{Reason: "account under review", RevokeAccess: true})
		require.NoError(t, err)
		require.False(t, entitled(t, a.alpha, customer, "membership:paid"))
		charges := len(p.effects(t))
		a.clock.advanceTo(due)
		runRegistered(t, startFleet(t, a.world), "openrails.billing_pass", 2)
		require.Len(t, p.effects(t), charges, "a canceled subscription is not charged")
		for _, w := range windows("grace") {
			require.NotEqual(t, "active", string(w.Status), "no live grace: %+v", w)
		}
		require.False(t, entitled(t, a.alpha, customer, "membership:paid"))
	})
	t.Run("OR-J04-S42/an-engine-renewal-waits-for-the-hourly-pass-with-access-unbroken", func(t *testing.T) {
		// An hourly member whose held renewal suspends access: the old 6m
		// allowance ended long before the next hourly pass.
		a, p, sub := purchasedMembershipWith(t, 1, suspendHeld)
		due := *sub.CurrentPeriodEndsAt
		customer := sub.CustomerID
		fleet := quietFleet(t, a.world)
		windows, err := invoke[*billing.ListPage[billing.ProductAccessGrant]](t.Context(), a.alpha, "ListProductAccess", billing.ProductAccessListParams{CustomerIDs: []billing.CustomerID{customer}})
		require.NoError(t, err)
		var grace *billing.ProductAccessGrant
		for i := range windows.Items {
			if windows.Items[i].SourceType == "grace" {
				grace = &windows.Items[i]
			}
		}
		require.NotNil(t, grace, "the paid period carries its renewal grace")
		sameInstant(t, due, grace.StartsAt)
		require.NotNil(t, grace.EndsAt)
		renewing := nextHour(due)
		require.False(t, grace.EndsAt.Before(due.Add(2*time.Hour)), "grace reaches two passes past the due instant")
		require.True(t, grace.EndsAt.After(renewing), "grace %s outlasts the renewing pass %s", grace.EndsAt, renewing)
		t.Logf("due %s, grace ends %s, renewing pass %s", due.Format(time.RFC3339), grace.EndsAt.Format(time.RFC3339), renewing.Format(time.RFC3339))
		for _, at := range []time.Time{due, due.Add(time.Minute), renewing.Add(-time.Second)} {
			a.clock.advanceTo(at)
			require.True(t, entitled(t, a.alpha, customer, "membership:paid"), "access at %s, before the pass", at)
		}
		a.clock.advanceTo(renewing)
		require.False(t, runPass(t, fleet))
		renewalSettled(t, a, p, sub, due)
		require.True(t, entitled(t, a.alpha, customer, "membership:paid"))
	})
	t.Run("OR-J04-S43/an-nmi-retry-is-queued-by-the-next-pass", func(t *testing.T) {
		a, p, sub := nmiMembership(t)
		due := *sub.CurrentPeriodEndsAt
		p.core.EditSchedule(*sub.RailSubscriptionID, func(s *nmimock.Schedule) { s.NextBilling = due.Add(7 * 24 * time.Hour) })
		fleet := quietFleet(t, a.world)
		// NMI skipped the period: a day on the due pass unverifies the
		// renewal, the verifier reads the skip and OpenRails collects it.
		missed := due.Add(24*time.Hour + 20*time.Minute)
		a.clock.advanceTo(missed)
		require.True(t, entitled(t, a.alpha, sub.CustomerID, "nmi:member"))
		a.clock.advanceTo(nextHour(missed))
		require.False(t, runPass(t, fleet), "the due pass asks NMI about the overdue renewal")
		eventually(t, func() bool { return renewalMiss(t, a, sub.ID) == "provider_skipped" }, 20*time.Second, 20*time.Millisecond,
			"the verifier hands the skipped period to collection")
		require.True(t, entitled(t, a.alpha, sub.CustomerID, "nmi:member"), "access holds while the retry waits")
		a.clock.advanceTo(nextHour(a.clock.Now()))
		require.False(t, runPass(t, fleet), "the next pass queues the retry")
		nmiRenewalReadback(t, a, p, sub)
		require.Equal(t, missed.Format(time.DateOnly), a.clock.Now().Format(time.DateOnly), "collected the day it was found")
	})
	t.Run("OR-J04-S44/a-wallet-grant-lapses-at-00-00-utc-on-that-pass", func(t *testing.T) {
		w := newWorld(t)
		meterForCapture(t, w)
		customer := billing.CustomerID(uuid.New())
		midnight := nextHour(w.clock.Now()).Truncate(24 * time.Hour).Add(24 * time.Hour)
		grants, err := w.alpha.Customers().Credit(t.Context(), []billing.CreateWalletGrantParams{{CustomerID: customer, Currency: walletUnit, Amount: decCredits(1000), Source: "critical", SourceID: "lapses-at-midnight", ExpiresAt: &midnight}})
		require.NoError(t, err)
		fleet := quietFleet(t, w)
		remaining := func() int64 {
			out := syncUsage(t, w.alpha, billing.SyncUsageParams{StreamID: newStream(), Views: []billing.ViewParams{walletView(customer)}})
			return parseCredits(t, lineOf(t, viewOf(t, out, customer), catalog.BalanceAllowance).Remaining)
		}
		w.clock.advanceTo(midnight.Add(-time.Second))
		require.Zero(t, grantExpired(t, w.alpha, grants[0].ID))
		require.EqualValues(t, 1000, remaining(), "the grant is spendable before it lapses")
		// Until its expiry posts, the lapsed grant is in the balance: the 00:00
		// pass books it.
		w.clock.advanceTo(midnight)
		require.EqualValues(t, 1000, remaining())
		require.False(t, runPass(t, fleet))
		require.EqualValues(t, 1000, grantExpired(t, w.alpha, grants[0].ID), "the 00:00 pass books the lapse")
		require.Zero(t, remaining())
	})
	t.Run("OR-J04-S45/a-delinquency-grace-end-is-told-by-the-next-pass", func(t *testing.T) {
		a, _, customer := usageBillingWorld(t, true, func(w *world) {
			m := cfgMerchant(w.cfg, "alpha")
			m.UsageBilling.Currencies[0].DelinquencyGraceDays = ptr(1)
			setCfgMerchant(&w.cfg, "alpha", m)
		})
		oneUsage(t, a.alpha, usageInput(customer, "owed-past-grace", 3))
		a.clock.Advance(time.Second)
		fleet := quietFleet(t, a.world)
		runUsageDue(t, fleet)
		invoice := oneUsageInvoice(t, a, customer)
		require.NotNil(t, invoice.Usage)
		graceEnds := invoice.Usage.DueAt.Add(24 * time.Hour)
		a.clock.advanceTo(graceEnds.Add(-time.Minute))
		require.False(t, runPass(t, fleet))
		require.False(t, oneUsageInvoice(t, a, customer).Usage.Delinquent, "inside its grace")
		a.clock.advanceTo(nextHour(graceEnds))
		require.True(t, oneUsageInvoice(t, a, customer).Usage.Delinquent, "delinquent once its grace ends, read from the invoice")
		require.Empty(t, eventsOf(t, a.alpha, "delinquency.entered"))
		require.False(t, runPass(t, fleet))
		entered := eventsOf(t, a.alpha, "delinquency.entered")
		require.Len(t, entered, 1, "the pass after its grace end tells it")
		require.True(t, entered[0].OccurredAt.Equal(graceEnds), "dated at the grace end: %s", entered[0].OccurredAt)
		out := syncUsage(t, a.alpha, billing.SyncUsageParams{StreamID: newStream(), Views: []billing.ViewParams{computeView(customer)}})
		require.NotNil(t, out.AllowanceSets[0].Refusal, "a gate refuses a delinquent customer's requests")
		require.Equal(t, billing.DenyDelinquentUnpaidInvoice, out.AllowanceSets[0].Refusal.DenyCode)
		require.Equal(t, graceEnds.Format(time.DateOnly), nextHour(graceEnds).Add(-time.Second).Format(time.DateOnly), "the same day as its grace end")
	})
	t.Run("OR-J04-S46/an-invoice-past-its-expiry-is-tidied-by-the-next-pass", func(t *testing.T) {
		a, p := newPaymentWorld(t)
		fleet := quietFleet(t, a.world)
		_, price := publicSale(t, a, "tidied-invoice", 9_990_000, nil)
		invoice := openPurchase(t, a, price.ID, 1)
		expires := invoice.ExpiresAt
		a.clock.advanceTo(expires.Add(time.Minute))
		status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions/"+invoice.ID.String()+"/pay", a.aliceToken, billing.PayParams{ExpectedTotal: decUSD(9_990_000), Payment: billing.PaymentParams{Token: p.core.NewPaymentMethod(stripemock.Card{Brand: "visa", Last4: "4242"})}}, map[string]string{"Idempotency-Key": "past-expiry"})
		require.Equal(t, http.StatusConflict, status, string(raw))
		require.Contains(t, string(raw), `"code":"checkout_session_not_payable"`, "past its expiry an invoice is not payable, pass or no pass")
		a.clock.advanceTo(nextHour(expires))
		require.False(t, runPass(t, fleet))
		expired, err := a.alphaRemote.Checkouts().Get(t.Context(), invoice.ID)
		require.NoError(t, err)
		require.Equal(t, billing.CheckoutSessionExpired, expired.Status)
		require.Empty(t, p.effects(t))
	})
	t.Run("OR-J04-S37/an-invoice-expiry-backlog-past-one-batch-drains-in-one-pass", func(t *testing.T) {
		// One customer makes the backlog: its purchases are not rate limited.
		a, p := newPaymentWorld(t, func(w *world) { w.cfg.RateLimits.Purchase = &billing.RateLimit{} })
		fleet := quietFleet(t, a.world)
		_, price := publicSale(t, a, "backlog-invoice", 9_990_000, nil)
		// More than one batch of the expiry's reads: purchases of distinct
		// quantities, each its own checkout.
		var expires time.Time
		for i := range 201 {
			expires = openPurchase(t, a, price.ID, i+1).ExpiresAt
		}
		a.clock.advanceTo(nextHour(expires))
		require.False(t, runPass(t, fleet))
		require.Zero(t, openCheckoutSessions(t, a.world), "one pass expires the whole backlog")
		require.Empty(t, p.effects(t))
	})
	t.Run("OR-J04-S38/a-pass-queued-while-one-runs-is-that-one", func(t *testing.T) {
		a, _ := newPaymentWorld(t)
		fleet := quietFleet(t, a.world)
		_, price := publicSale(t, a, "overlapped-invoice", 9_990_000, nil)
		invoice := openPurchase(t, a, price.ID, 1)
		a.clock.advanceTo(nextHour(invoice.ExpiresAt))
		// The first pass reaches the invoice and waits on it.
		holder, unlock := holdRow(t, a.world, "checkout_sessions", invoice.ID.UUID(), "FOR UPDATE")
		defer unlock()
		events, unsubscribe := fleet.Subscribe(river.EventKindJobCompleted, river.EventKindJobFailed)
		defer unsubscribe()
		first, err := fleet.Insert(t.Context(), billingPass{}, nil)
		require.NoError(t, err)
		eventually(t, func() bool { return blockedBy(t, a.world, holder) > 0 }, 30*time.Second, 20*time.Millisecond)
		second, err := fleet.Insert(t.Context(), billingPass{}, nil)
		require.NoError(t, err)
		require.True(t, second.UniqueSkippedAsDuplicate, "a pass queued while one runs is not queued")
		require.Equal(t, first.Job.ID, second.Job.ID)
		require.Equal(t, 1, openCheckoutSessions(t, a.world))
		unlock()
		done := awaitAnyJob(t, events, map[int64]bool{first.Job.ID: true})
		require.Equal(t, river.EventKindJobCompleted, done.Kind)
		require.Zero(t, openCheckoutSessions(t, a.world), "the running pass takes what is due")
	})
	t.Run("OR-J04-S80/two-passes-queued-together-are-one-that-holds-no-session", func(t *testing.T) {
		a, _ := newPaymentWorld(t, withTaggedSessions)
		fleet := quietFleet(t, a.world)
		_, price := publicSale(t, a, "raced-invoice", 9_990_000, nil)
		invoice := openPurchase(t, a, price.ID, 1)
		a.clock.advanceTo(nextHour(invoice.ExpiresAt))
		holder, unlock := holdRow(t, a.world, "checkout_sessions", invoice.ID.UUID(), "FOR UPDATE")
		defer unlock()
		events, unsubscribe := fleet.Subscribe(river.EventKindJobCompleted, river.EventKindJobFailed)
		defer unsubscribe()
		var passes [2]*rivertype.JobInsertResult
		var errs [2]error
		var queued sync.WaitGroup
		for i := range passes {
			queued.Go(func() { passes[i], errs[i] = fleet.Insert(t.Context(), billingPass{}, nil) })
		}
		queued.Wait()
		require.NoError(t, errors.Join(errs[:]...))
		require.Equal(t, passes[0].Job.ID, passes[1].Job.ID, "one pass")
		eventually(t, func() bool { return blockedBy(t, a.world, holder) > 0 }, 30*time.Second, 20*time.Millisecond, "it scans")
		require.Equal(t, 1, blockedBy(t, a.world, holder))
		require.Zero(t, heldSessions(t, a.world), "the running pass holds no session")
		unlock()
		ran := awaitAnyJob(t, events, map[int64]bool{passes[0].Job.ID: true})
		require.Equal(t, river.EventKindJobCompleted, ran.Kind)
		require.True(t, reported(t, a.world, ran.Job.ID))
		require.Zero(t, openCheckoutSessions(t, a.world), "the pass takes what is due")
	})
	t.Run("OR-J04-S124/a-pass-that-finds-a-merchant-due-while-its-run-is-going-queues-a-run-after-it", func(t *testing.T) {
		a, p, alice := purchasedMembership(t)
		// Bob's membership falls due five minutes after alice's, inside River's
		// rescue window: a run going while the clock moves is not taken for a
		// crashed one.
		a.clock.Advance(5 * time.Minute)
		input := billing.CreateMyCheckoutSessionParams{Lines: []billing.LineParams{{PriceID: *alice.PriceID}}, ExpectedTotal: ptr(decUSD(10_000_000)), Reusable: ptr(true),
			Payment: &billing.PaymentParams{Token: p.core.NewPaymentMethod(stripemock.Card{Brand: "visa", Last4: "4242"})}}
		status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.bobToken, input, map[string]string{"Idempotency-Key": "bob-membership"})
		require.Equal(t, http.StatusCreated, status, string(raw))
		bob, err := a.alpha.Subscriptions().Get(t.Context(), *paidCheckoutInvoice(t, a, raw).Lines[0].SubscriptionID)
		require.NoError(t, err)
		aliceDue, bobDue := *alice.CurrentPeriodEndsAt, *bob.CurrentPeriodEndsAt
		sameInstant(t, aliceDue.Add(5*time.Minute), bobDue)
		fleet := quietFleet(t, a.world)
		_, err = a.alpha.Merchant().UpdateControls(t.Context(), billing.UpdateMerchantControlsParams{RebillsHeld: catalog.Value(true), Reason: "critical: an incident"})
		require.NoError(t, err)
		a.clock.advanceTo(aliceDue)

		// Releasing the rebills runs alpha's due work now. The run reads alice's
		// renewal due and waits on her spend lock, which another spend holds.
		holder, unlock := holdRow(t, a.world, "customers", alice.CustomerID.UUID(), "FOR NO KEY UPDATE")
		defer unlock()
		_, err = a.alpha.Merchant().UpdateControls(t.Context(), billing.UpdateMerchantControlsParams{RebillsHeld: catalog.Value(false), Reason: "critical: incident resolved"})
		require.NoError(t, err)
		eventually(t, func() bool { return blockedBy(t, a.world, holder) > 0 }, 30*time.Second, 20*time.Millisecond, "the release's run reaches alice's renewal")
		require.Equal(t, 1, blockedBy(t, a.world, holder))
		runs := dueRuns(t, fleet, a.alpha.MerchantID())
		require.Len(t, runs, 1)
		going := runs[0].ID
		require.Equal(t, rivertype.JobStateRunning, runs[0].State)

		// Bob's renewal falls due while that run is going, and a pass finds
		// alpha due.
		a.clock.advanceTo(bobDue)
		require.False(t, runOnce(t, fleet, billingPass{}))
		run, err := fleet.JobGet(t.Context(), going)
		require.NoError(t, err)
		require.Equal(t, rivertype.JobStateRunning, run.State, "the pass ran while alpha's run was going")
		unlock()
		eventually(t, func() bool {
			run, err := fleet.JobGet(t.Context(), going)
			return err == nil && run.State == rivertype.JobStateCompleted
		}, 30*time.Second, 20*time.Millisecond, "the run that was going finishes")

		// The run that pass queued after it charges bob's renewal: no other
		// pass runs.
		a.clock.Advance(time.Minute)
		renewed := func(sub *billing.Subscription, due time.Time) bool {
			current, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
			return err == nil && current.CurrentPeriodStartsAt != nil && current.CurrentPeriodStartsAt.Equal(due)
		}
		eventually(t, func() bool {
			releaseDue(t, fleet)
			return renewed(alice, aliceDue) && renewed(bob, bobDue)
		}, time.Minute, 50*time.Millisecond, "the pass that found bob's renewal due charges it")
		for _, sub := range []struct {
			id  billing.SubscriptionID
			due time.Time
		}{{alice.ID, aliceDue}, {bob.ID, bobDue}} {
			renewals, err := invoke[*billing.ListPage[billing.Renewal]](t.Context(), a.alpha, "ListRenewals", billing.RenewalListParams{SubscriptionID: sub.id})
			require.NoError(t, err)
			require.Len(t, renewals.Items, 1)
			sameInstant(t, sub.due, renewals.Items[0].DueAt)
			require.Equal(t, "collected", renewals.Items[0].Outcome)
		}
		require.Len(t, p.effects(t), 4, "two purchases and two renewals, each charged once")
	})
	t.Run("OR-J04-S81/a-pass-whose-process-died-is-rescued-at-its-timeout-and-the-next-pass-runs", func(t *testing.T) {
		a, _ := newPaymentWorld(t)
		fleet := quietFleet(t, a.world)
		_, price := publicSale(t, a, "after-a-crash", 9_990_000, nil)
		purchase := openPurchase(t, a, price.ID, 1)
		a.clock.advanceTo(nextHour(purchase.ExpiresAt))
		// A pass whose process was killed stays running in River.
		dead, err := fleet.Insert(t.Context(), billingPass{}, &river.InsertOpts{ScheduledAt: riverNow(fleet).Add(time.Hour)})
		require.NoError(t, err)
		_, err = a.pool.Exec(t.Context(), "UPDATE "+pgx.Identifier{a.schema + "_river", "river_job"}.Sanitize()+
			" SET state = 'running', attempt = 1, attempted_at = now() - make_interval(secs => $2), attempted_by = ARRAY['killed'] WHERE id = $1",
			dead.Job.ID, (riverjobs.BillingPassTimeout() + time.Hour).Seconds())
		require.NoError(t, err)
		queued, err := fleet.Insert(t.Context(), billingPass{}, nil)
		require.NoError(t, err)
		require.True(t, queued.UniqueSkippedAsDuplicate, "while it runs no other pass is queued")
		require.Equal(t, 1, openCheckoutSessions(t, a.world))
		eventually(t, func() bool {
			job, err := fleet.JobGet(t.Context(), dead.Job.ID)
			require.NoError(t, err)
			return job.State == rivertype.JobStateDiscarded
		}, 2*time.Minute, 200*time.Millisecond, "River's leader rescues the dead pass past its timeout: one attempt, discarded")
		require.False(t, runPass(t, fleet))
		require.Zero(t, openCheckoutSessions(t, a.world), "the next pass takes what is due")
	})
	t.Run("OR-J04-S47/the-next-pass-takes-what-a-failed-or-missed-pass-left-due", func(t *testing.T) {
		a, p, sub := purchasedMembership(t)
		due := *sub.CurrentPeriodEndsAt
		customer := billing.CustomerID(uuid.New())
		lapse := due.Add(-30 * time.Minute)
		grants, err := a.alpha.Customers().Credit(t.Context(), []billing.CreateWalletGrantParams{{CustomerID: customer, Currency: walletUnit, Amount: decCredits(1000), Source: "critical", SourceID: "lapses-before-the-renewal", ExpiresAt: &lapse}})
		require.NoError(t, err)
		_, price := publicSale(t, a, "expires-before-the-renewal", 9_990_000, nil)
		require.Equal(t, billing.CustomerID(uuid.MustParse(a.alice.ID)), sub.CustomerID)
		invoice := openPurchase(t, a, price.ID, 1)
		require.True(t, invoice.ExpiresAt.Before(nextHour(due)), "it expires by the pass after the renewal")
		fleet := quietFleet(t, a.world)
		// The pass at the hour fails partway: credit expiry cannot post.
		restore := storageFault(t, a.world, a.schema, "wallet_transactions", "NEW.type = 'expire'")
		first := nextHour(due)
		a.clock.advanceTo(first)
		require.True(t, runPass(t, fleet), "a scan that fails fails the pass")
		renewalSettled(t, a, p, sub, due)
		require.Zero(t, grantExpired(t, a.alpha, grants[0].ID))
		tidied, err := invoke[*billing.EventPage](t.Context(), a.alpha, "ListEvents", billing.EventListParams{Types: []string{"checkout.session.expired"}, Limit: 10})
		require.NoError(t, err)
		require.Len(t, tidied.Events, 1, "the scans after the failed one still run")
		require.Equal(t, invoice.ID.String(), tidied.Events[0].Subject.ID)
		restore()
		// The next hour's pass never runs; the one after takes what is due.
		a.clock.advanceTo(first.Add(2 * time.Hour))
		require.False(t, runPass(t, fleet))
		require.EqualValues(t, 1000, grantExpired(t, a.alpha, grants[0].ID))
		renewalSettled(t, a, p, sub, due)
	})
	t.Run("OR-J04-S48/job-progress-fails-a-day-overdue-and-clears-on-a-clean-pass", func(t *testing.T) {
		w := newWorld(t)
		customer := billing.CustomerID(uuid.New())
		lapse := w.clock.Now().Add(time.Hour)
		grants, err := w.alpha.Customers().Credit(t.Context(), []billing.CreateWalletGrantParams{{CustomerID: customer, Currency: walletUnit, Amount: decCredits(1000), Source: "critical", SourceID: "a-day-overdue", ExpiresAt: &lapse}})
		require.NoError(t, err)
		var progress func(context.Context) error
		for _, probe := range w.engine.Probes() {
			if probe.Name == "openrails_job_progress" {
				progress = probe.Check
			}
		}
		fleet := quietFleet(t, w)
		eventually(t, func() bool { return progress(t.Context()) == nil }, 20*time.Second, 50*time.Millisecond, "a fresh leader")
		restore := storageFault(t, w, w.schema, "wallet_transactions", "NEW.type = 'expire'")
		w.clock.advanceTo(nextHour(lapse))
		require.True(t, runPass(t, fleet))
		require.NoError(t, progress(t.Context()), "an hour late is not a day overdue")
		w.clock.advanceTo(nextHour(lapse.Truncate(24 * time.Hour).Add(48 * time.Hour)))
		require.True(t, runPass(t, fleet))
		err = progress(t.Context())
		require.Error(t, err)
		require.Contains(t, err.Error(), "a day overdue")
		require.Contains(t, err.Error(), "openrails.credit_expiry")
		restore()
		require.False(t, runPass(t, fleet))
		require.EqualValues(t, 1000, grantExpired(t, w.alpha, grants[0].ID))
		require.NoError(t, progress(t.Context()), "a clean pass clears it")
	})
	t.Run("OR-J04-S60/a-live-operation-whose-wake-was-lost-is-queued-again-an-hour-past-due", func(t *testing.T) {
		s := newSolanaWorld(t, true)
		_, sub := s.subscribe(t)
		due := sub.CurrentPeriodEndsAt.Add(pullMargin)
		fleet := quietFleet(t, s.world)
		settleOperations(t, fleet)
		// The period's pull loses its wake: its River job is deleted.
		jobs := operationJobs(t, fleet)
		require.NotEmpty(t, jobs)
		for _, job := range jobs {
			_, err := fleet.JobDelete(t.Context(), job.ID)
			require.NoError(t, err)
		}
		sends := s.wire.sends()
		s.clock.advanceTo(due.Add(30 * time.Minute))
		require.False(t, runPass(t, fleet))
		require.Empty(t, operationJobs(t, fleet), "a wake less than an hour late is not taken as lost")
		require.Equal(t, sends, s.wire.sends())
		s.clock.advanceTo(due.Add(90 * time.Minute))
		landedAt := s.clock.Now()
		require.False(t, runPass(t, fleet))
		s.renewed(t, sub, landedAt.Add(168*time.Hour))
		settleOperations(t, fleet)
		require.False(t, runPass(t, fleet))
		settleOperations(t, fleet)
		require.Len(t, operationJobs(t, fleet, rivertype.JobStateScheduled), 1, "the next period's pull, not overdue, keeps its one wake")
	})
}
