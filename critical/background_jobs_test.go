//go:build integration

package critical_test

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/open-rails/openrails/internal/logx"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/embedded"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/nmimock"
	"github.com/redis/go-redis/v9"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/stretchr/testify/require"
)

type hostChore struct{}

func (hostChore) Kind() string { return "critical.host_chore" }

type hostChoreWorker struct {
	river.WorkerDefaults[hostChore]
	ran chan int64
}

func (w *hostChoreWorker) Work(_ context.Context, job *river.Job[hostChore]) error {
	w.ran <- job.ID
	return nil
}

func criticalRedis(t *testing.T) redis.UniversalClient {
	t.Helper()
	url := os.Getenv("OPENRAILS_CRITICAL_REDIS_URL")
	require.NotEmpty(t, url, "OPENRAILS_CRITICAL_REDIS_URL must name a disposable Redis; critical scenarios never skip")
	options, err := redis.ParseURL(url)
	require.NoError(t, err)
	client := redis.NewClient(options)
	t.Cleanup(func() { _ = client.Close() })
	require.NoError(t, client.Ping(t.Context()).Err())
	return client
}

// storageFault makes the world's own storage refuse one class of write: a
// fixture fault at the database boundary, never a substituted result.
func storageFault(t *testing.T, w *world, schema, table, refuse string) func() {
	t.Helper()
	name := "critical_fault_" + table
	fn := pgx.Identifier{w.schema, name}.Sanitize()
	_, err := w.pool.Exec(t.Context(), fmt.Sprintf(`CREATE FUNCTION %s() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN IF %s THEN RAISE EXCEPTION 'critical storage fault'; END IF; RETURN NEW; END $$;
CREATE TRIGGER %s BEFORE INSERT ON %s FOR EACH ROW EXECUTE FUNCTION %s()`,
		fn, refuse, pgx.Identifier{name}.Sanitize(), pgx.Identifier{schema, table}.Sanitize(), fn))
	require.NoError(t, err)
	return func() {
		_, err := w.pool.Exec(context.Background(), fmt.Sprintf("DROP TRIGGER %s ON %s", pgx.Identifier{name}.Sanitize(), pgx.Identifier{schema, table}.Sanitize()))
		require.NoError(t, err)
	}
}

// runRegisteredFails inserts one job and requires the registered worker to
// return its error to River.
func runRegisteredFails(t *testing.T, fleet *river.Client[pgx.Tx], kind string) {
	t.Helper()
	finished := finishPass(t, fleet, kind, func() []int64 {
		job, err := fleet.Insert(t.Context(), registeredJob{KindName: kind}, &river.InsertOpts{Queue: queueBilling})
		require.NoError(t, err)
		return []int64{job.Job.ID}
	})
	require.Equal(t, river.EventKindJobFailed, finished[0].Kind, "%s must report the merchant it could not finish", kind)
}

func TestBackgroundJobs(t *testing.T) {
	t.Run("OR-J04-S40/crashed-jobs-are-rescued-after-the-window-and-long-passes-after-their-timeout", func(t *testing.T) {
		w := newWorld(t)
		chores := &hostChoreWorker{ran: make(chan int64, 4)}
		workers := river.NewWorkers()
		river.AddWorker(workers, chores)
		// No rescue window is set, so OpenRails' ten minutes applies; the
		// chore is a job of River's default timeout.
		fleet := engineRiver(t, w.engine, func(c *river.Config) {
			c.Workers, c.Queues = workers, map[string]river.QueueConfig{queueBilling: {MaxWorkers: 2}, "host": {MaxWorkers: 1}}
		})
		fleet.PeriodicJobs().Clear()
		host, err := fleet.Insert(t.Context(), hostChore{}, &river.InsertOpts{Queue: "host"})
		require.NoError(t, err)
		short, err := fleet.Insert(t.Context(), registeredJob{KindName: "openrails.usage_invoices"}, &river.InsertOpts{Queue: queueBilling})
		require.NoError(t, err)
		long, err := fleet.Insert(t.Context(), registeredJob{KindName: "openrails.cleanup_expired_data"}, &river.InsertOpts{Queue: queueBilling})
		require.NoError(t, err)
		// Their processes died eleven minutes into the runs.
		_, err = w.pool.Exec(t.Context(), "UPDATE "+pgx.Identifier{w.schema + "_river", "river_job"}.Sanitize()+
			" SET state='running', attempt=1, attempted_at=now()-interval '11 minutes', attempted_by=ARRAY['crashed'] WHERE id = ANY($1)",
			[]int64{host.Job.ID, short.Job.ID, long.Job.ID})
		require.NoError(t, err)
		require.NoError(t, w.engine.Start(t.Context()))
		select {
		case id := <-chores.ran:
			require.Equal(t, host.Job.ID, id)
		case <-time.After(60 * time.Second):
			t.Fatal("River's rescuer never returned the host's crashed job to work")
		}
		eventually(t, func() bool {
			job, err := fleet.JobGet(t.Context(), short.Job.ID)
			return err == nil && job.State == rivertype.JobStateCompleted
		}, 60*time.Second, 50*time.Millisecond, "River's rescuer returns a crashed OpenRails job to work after ten minutes")
		job, err := fleet.JobGet(t.Context(), long.Job.ID)
		require.NoError(t, err)
		require.Equal(t, rivertype.JobStateRunning, job.State, "an hour-long pass is not rescued eleven minutes in")
		require.Empty(t, job.Errors)
	})
	t.Run("OR-J04-S41/job-health-reads-overrunning-discarded-and-completed-jobs-from-river", func(t *testing.T) {
		w := newWorld(t)
		// A long rescue window keeps the overrunning job running.
		fleet := engineRiver(t, w.engine, billingWorkers(2), func(c *river.Config) { c.RescueStuckJobsAfter = 2 * time.Hour })
		fleet.PeriodicJobs().Clear()
		var progress func(context.Context) error
		for _, p := range w.engine.Probes() {
			if p.Name == "openrails_job_progress" {
				progress = p.Check
			}
		}
		require.NotNil(t, progress)
		require.ErrorContains(t, progress(t.Context()), "no River leader", "nothing schedules or rescues jobs before the fleet starts")

		jobs := pgx.Identifier{w.schema + "_river", "river_job"}.Sanitize()
		insert := func(kind, set string) {
			job, err := fleet.Insert(t.Context(), registeredJob{KindName: kind}, &river.InsertOpts{Queue: queueBilling})
			require.NoError(t, err)
			_, err = w.pool.Exec(t.Context(), "UPDATE "+jobs+" SET attempt=1, "+set+" WHERE id=$1", job.Job.ID)
			require.NoError(t, err)
		}
		insert("openrails.usage_invoices", "state='running', attempted_at=now()-interval '11 minutes', attempted_by=ARRAY['stuck']")
		insert(balanceDeadlineKind, "state='discarded', attempted_at=now()-interval '2 minutes', finalized_at=now()-interval '1 minute', "+
			"errors=ARRAY[jsonb_build_object('at', now(), 'attempt', 1, 'error', 'critical: the balance deadline failed', 'trace', '')]")
		insert(balanceDeadlineKind, "state='cancelled', attempted_at=now(), finalized_at=now(), "+
			"errors=ARRAY[jsonb_build_object('at', now(), 'attempt', 1, 'error', 'critical: ignored cancellation', 'trace', '')]")
		insert("openrails.billing_pass", "state='completed', attempted_at=now()-interval '2 minutes', finalized_at=now()-interval '1 minute'")

		var kinds []billing.WorkerHealth
		require.NoError(t, json.Unmarshal([]byte(hostCLI(t, w, "workers", "--json")), &kinds))
		health := map[string]billing.WorkerHealth{}
		for _, k := range kinds {
			health[k.Kind] = k
		}
		require.EqualValues(t, 1, health["openrails.usage_invoices"].Overrunning)
		require.EqualValues(t, 600, health["openrails.usage_invoices"].TimeoutSeconds)
		require.EqualValues(t, 1, health[balanceDeadlineKind].Discarded)
		require.Empty(t, health[balanceDeadlineKind].TerminalFailures)
		require.NotNil(t, health[balanceDeadlineKind].LastError)
		require.Equal(t, "critical: the balance deadline failed", *health[balanceDeadlineKind].LastError)
		require.NotNil(t, health["openrails.billing_pass"].LastCompletedAt)
		require.NotNil(t, health["openrails.billing_pass"].PeriodSeconds)
		require.EqualValues(t, 3600, *health["openrails.billing_pass"].PeriodSeconds)
		require.NotContains(t, health, "openrails.customer_messages_dispatch", "a fact queues its message's job; no pass dispatches")
		require.NotContains(t, health, "openrails.nmi_history", "NMI's own history is no job")
		for _, scan := range []string{"openrails.usage_posting", "openrails.dunning", "openrails.credit_expiry", "openrails.delinquency", "openrails.checkout_session_expiry",
			"openrails.stored_card_refresh_due"} {
			require.NotContains(t, health, scan, "a scan runs in the billing pass; it is no job kind")
		}
		require.NotContains(t, health, "openrails.operation_wakes")
		require.Contains(t, health, "openrails.provider_operation")
		require.Nil(t, health["openrails.provider_operation"].PeriodSeconds, "an operation runs when queued")
		require.Zero(t, health["openrails.cleanup_expired_data"].Overrunning)

		require.NoError(t, w.engine.Start(t.Context()))
		require.NoError(t, fleet.Start(t.Context()))
		eventually(t, func() bool {
			err := progress(t.Context())
			return err != nil && strings.Contains(err.Error(), "openrails.usage_invoices: 1 running past its 10m0s timeout")
		}, 20*time.Second, 50*time.Millisecond, "the probe names the job running past its timeout")
		_, err := w.pool.Exec(t.Context(), "UPDATE "+jobs+" SET state='completed', finalized_at=now() WHERE kind='openrails.usage_invoices'")
		require.NoError(t, err)
		require.NoError(t, progress(t.Context()), "a fresh leader and no overrunning job")
	})
	t.Run("OR-J29-S07/one-merchants-failed-pass-fails-the-job-after-the-others-finish", func(t *testing.T) {
		w := newWorld(t)
		customer := billing.CustomerID(uuid.New())
		ids := map[*openrails.Client]billing.CreditGrantID{}
		for _, client := range []*openrails.Client{w.alpha, w.beta} {
			grants, err := client.Customers().Credit(t.Context(), []billing.CreateCreditGrantParams{{CustomerID: customer, Currency: "CREDITS", Amount: decCredits(1000), Source: "critical", SourceID: "expiring", ExpiresAt: ptr(w.clock.Now().Add(time.Hour))}})
			require.NoError(t, err)
			ids[client] = grants[0].ID
		}
		restore := storageFault(t, w, w.schema, "credit_transactions", fmt.Sprintf("NEW.merchant_id = '%s'::uuid", w.alpha.MerchantID().UUID()))
		w.clock.Advance(time.Hour)
		fleet := startFleet(t, w)
		runRegisteredFails(t, fleet, "openrails.billing_pass")
		beta, err := invoke[*billing.CreditGrant](t.Context(), w.beta, "GetCreditGrant", ids[w.beta])
		require.NoError(t, err)
		require.Equal(t, decCredits(1000), beta.ExpiredAmount, "the other merchant's pass finishes")
		alpha, err := invoke[*billing.CreditGrant](t.Context(), w.alpha, "GetCreditGrant", ids[w.alpha])
		require.NoError(t, err)
		require.Equal(t, decCredits(0), alpha.ExpiredAmount)
		restore()
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		alpha, err = invoke[*billing.CreditGrant](t.Context(), w.alpha, "GetCreditGrant", ids[w.alpha])
		require.NoError(t, err)
		require.Equal(t, decCredits(1000), alpha.ExpiredAmount)
	})
	t.Run("OR-J29-S08/cleanup-alone-ages-out-unpaid-invoices-and-usage-streams", func(t *testing.T) {
		a, p := newPaymentWorld(t, func(w *world) { w.deps.Redis = criticalRedis(t) })
		w := a.world
		fleet := quietFleet(t, w)
		_, price := publicSale(t, a, "retained-invoice", amount("9.99 USD"), nil)
		unpaid := openPurchase(t, a, price.ID, 1)
		status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions/"+unpaid.ID.String()+"/expire", a.aliceToken, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		challenged := saleInput(t, a, p)
		p.core.SetDecline("4242", "auth")
		status, raw = a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, challenged, map[string]string{"Idempotency-Key": "abandoned-challenge"})
		require.Equal(t, http.StatusCreated, status, string(raw))
		waiting := readCheckout(t, raw)
		require.Equal(t, billing.PaymentIntentRequiresAction, waiting.Payment.Status)
		// The challenged card sale is the session's collection, waiting on its
		// verifier while the customer authenticates.
		attempt := func() string {
			var state string
			require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT status FROM "+pgx.Identifier{w.schema, "actions"}.Sanitize()+" WHERE checkout_session_id = $1 AND collection_bound_at IS NOT NULL", waiting.ID.UUID()).Scan(&state))
			return state
		}
		require.Contains(t, []string{"in_flight", "unknown_needs_verify"}, attempt())
		// A gate's usage stream that stopped syncing; it is kept 61 days past its last sync.
		streams := pgx.Identifier{w.schema, "usage_streams"}.Sanitize()
		_, err := w.pool.Exec(t.Context(), "INSERT INTO "+streams+" (merchant_id, id, created_at, last_sync_at, stored_at) VALUES ($1, $2, $3, $3, now())",
			w.alpha.MerchantID().UUID(), uuid.New(), w.clock.Now())
		require.NoError(t, err)
		streamCount := func() int {
			var n int
			require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+streams+" WHERE merchant_id = $1", w.alpha.MerchantID().UUID()).Scan(&n))
			return n
		}

		w.clock.Advance(25 * time.Hour)
		runRegistered(t, fleet, "openrails.cleanup_expired_data", 1)
		require.Equal(t, 1, streamCount(), "a stream is kept through the replay horizon")
		// Past the authentication window a verifier pass may already have run
		// and left the abandoned sale failed_retryable: still open.
		require.Contains(t, []string{"in_flight", "unknown_needs_verify", "failed_retryable"}, attempt(), "only the checkout expiry closes a collection")
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		// The expired session's challenged sale is canceled at Stripe and
		// closes unpaid: it no longer holds the session or the customer.
		var challenge uuid.UUID
		require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT id FROM "+pgx.Identifier{w.schema, "actions"}.Sanitize()+" WHERE checkout_session_id = $1 AND collection_bound_at IS NOT NULL", waiting.ID.UUID()).Scan(&challenge))
		runToEnd(t, w, challenge, "failed_terminal")
		require.Equal(t, "failed_terminal", attempt())

		w.clock.Advance(88 * 24 * time.Hour)
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		_, err = a.alphaRemote.Checkouts().Get(t.Context(), unpaid.ID)
		require.NoError(t, err, "the invoice expiry deletes nothing")
		runRegistered(t, fleet, "openrails.cleanup_expired_data", 1)
		_, err = a.alphaRemote.Checkouts().Get(t.Context(), unpaid.ID)
		require.NoError(t, err, "an unpaid closed invoice is kept 90 days")
		require.Zero(t, streamCount(), "a stream 61 days past its last sync is deleted")
		w.clock.Advance(2 * 24 * time.Hour)
		runRegistered(t, fleet, "openrails.cleanup_expired_data", 1)
		_, err = a.alphaRemote.Checkouts().Get(t.Context(), unpaid.ID)
		require.ErrorIs(t, err, billing.ErrNotFound)
	})
	t.Run("OR-J29-S302/empty-retention-sweeps-are-debug-and-deletions-are-info", func(t *testing.T) {
		var log lockedBuffer
		w := newWorld(t, func(w *world) {
			w.deps.Logger = slog.New(slog.NewJSONHandler(&log, &slog.HandlerOptions{Level: slog.LevelDebug}))
		})
		fleet := quietFleet(t, w)
		runRegistered(t, fleet, "openrails.cleanup_expired_data", 1)

		_, err := w.pool.Exec(t.Context(), "INSERT INTO "+pgx.Identifier{w.schema, "incidents"}.Sanitize()+`
			(merchant_id, type, subject, severity, state, needs_person, resolved_at, last_seen_at)
			VALUES ($1, 'config.invalid', 'old', 'low', 'resolved', false, now() - interval '400 days', now() - interval '400 days')`, w.alpha.MerchantID().UUID())
		require.NoError(t, err)
		runRegistered(t, fleet, "openrails.cleanup_expired_data", 1)

		type entry struct {
			Metric    string `json:"metric"`
			Level     string `json:"level"`
			Incidents int64  `json:"incidents"`
		}
		var sweeps []entry
		for line := range strings.SplitSeq(strings.TrimSpace(log.String()), "\n") {
			var record entry
			require.NoError(t, json.Unmarshal([]byte(line), &record))
			if record.Metric == logx.MetricRetentionSweep {
				sweeps = append(sweeps, record)
			}
		}
		require.Equal(t, []entry{
			{Metric: logx.MetricRetentionSweep, Level: "DEBUG"},
			{Metric: logx.MetricRetentionSweep, Level: "INFO", Incidents: 1},
		}, sweeps, "a pass that deleted nothing is routine; one that deleted reports its totals")
	})
	t.Run("OR-J29-S40/cleanup-continues-past-a-full-batch-of-merchants", func(t *testing.T) {
		w := newWorld(t)
		fleet := quietFleet(t, w)
		resolved := pgx.Identifier{w.schema, "incidents"}.Sanitize()
		// More merchants than one job's batch each hold a resolved incident
		// past its retention.
		_, err := w.pool.Exec(t.Context(), `WITH m AS (INSERT INTO `+pgx.Identifier{w.schema, "merchants"}.Sanitize()+` (slug, status)
			SELECT 'retention-' || g, 'active' FROM generate_series(1, 201) g RETURNING id)
			INSERT INTO `+resolved+` (merchant_id, type, subject, severity, state, needs_person, resolved_at, last_seen_at)
			SELECT id, 'config.invalid', 'old', 'low', 'resolved', false, now() - interval '400 days', now() - interval '400 days' FROM m`)
		require.NoError(t, err)
		expired := func() int {
			var n int
			require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+resolved+" WHERE resolved_at < now() - interval '399 days'").Scan(&n))
			return n
		}
		require.Equal(t, 201, expired())
		runRegistered(t, fleet, "openrails.cleanup_expired_data", 1)
		eventually(t, func() bool { return expired() == 0 }, 30*time.Second, 50*time.Millisecond,
			"the pass continues in a new job after its first 200 merchants")
		rows, err := w.pool.Query(t.Context(), "SELECT max_attempts FROM "+pgx.Identifier{w.schema + "_river", "river_job"}.Sanitize()+" WHERE kind = 'openrails.cleanup_expired_data' AND args ? 'after'")
		require.NoError(t, err)
		attempts, err := pgx.CollectRows(rows, pgx.RowTo[int])
		require.NoError(t, err)
		require.Equal(t, []int{1}, attempts, "the continuation makes one attempt; the next period's pass retries what it left")
	})
	t.Run("OR-J37-S06/a-solana-renewal-whose-pull-is-still-owed-is-not-a-missed-rebill", func(t *testing.T) {
		s := newSolanaWorld(t, true)
		_, sub := s.subscribe(t)
		due := *sub.CurrentPeriodEndsAt
		missed := func() int {
			renewals, err := invoke[*billing.ListPage[billing.Renewal]](t.Context(), s.alpha, "ListRenewals", billing.RenewalListParams{SubscriptionID: sub.ID, FirstOutcome: []string{"missed"}})
			require.NoError(t, err)
			return len(renewals.Items)
		}
		// Past the due pass's deadline and the Solana one.
		s.clock.advanceTo(due.Add(90 * time.Minute))
		require.Zero(t, missed(), "a Solana renewal is pulled by its scheduled operation, not the due pass")
		s.clock.advanceTo(due.Add(3*time.Hour + time.Minute))
		require.Zero(t, missed(), "the period's pull operation, still owed, decides its cycle")
	})
	t.Run("OR-J15-S30/a-failed-nmi-verification-read-waits-for-the-hourly-retry-unless-nmi-answers-another-read", func(t *testing.T) {
		a, p, sub := nmiMembership(t)
		var down, silent atomic.Bool
		var reads atomic.Int32
		// NMI's history and transaction reads name no sale or schedule; the
		// verifier's does.
		byID := func(r *http.Request) bool {
			_ = r.ParseForm()
			return r.Form.Get("order_id") != "" || r.Form.Get("subscription_id") != ""
		}
		p.core.FailRequests(func(r *http.Request) bool {
			if !down.Load() || !strings.HasSuffix(r.URL.Path, "/query.php") {
				return false
			}
			if !byID(r) {
				return silent.Load()
			}
			reads.Add(1)
			return true
		}, http.StatusServiceUnavailable, 1_000_000)
		// NMI's other reads answer only once the verification read has failed.
		other := p.core.Hold(func(r *http.Request) bool {
			return strings.HasSuffix(r.URL.Path, "/query.php") && !byID(r)
		}, nmimock.HoldRequest)
		pspFailed := func() bool {
			var failed bool
			require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT EXISTS (SELECT 1 FROM "+pgx.Identifier{a.schema, "psp_sync_state"}.Sanitize()+" WHERE stale_since IS NOT NULL AND failed_at IS NOT NULL)").Scan(&failed))
			return failed
		}
		a.clock.advanceTo(sub.CurrentPeriodEndsAt.Add(25 * time.Hour))
		// Up to two workers wait on the held reads; two run the pass and its read.
		fleet := quietFleet(t, a.world, 4)
		down.Store(true)
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		eventually(t, func() bool {
			n, failed := verificationRead(t, a, sub.ID)
			return n == 1 && failed != "" && pspFailed()
		}, 20*time.Second, 20*time.Millisecond, "a failed read leaves the verification queued")
		failed := reads.Load()
		require.NotZero(t, failed)
		// A read NMI answers during the episode clears the failure, so the next
		// pass's catch-up reads the verification again within the hour.
		other.Release()
		eventually(t, func() bool { return !pspFailed() }, 20*time.Second, 20*time.Millisecond, "a read NMI answers clears the failure")
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		eventually(t, func() bool {
			wakeJobs(t, fleet, "openrails.psp_catch_up")
			n, failed := verificationRead(t, a, sub.ID)
			return n == 2 && failed != ""
		}, 20*time.Second, 100*time.Millisecond, "the catch-up reads the verification again within the hour")
		require.Greater(t, reads.Load(), failed)
		// While NMI answers nothing, the failed read waits for the hourly retry.
		silent.Store(true)
		eventually(t, pspFailed, 20*time.Second, 20*time.Millisecond, "the catch-up's failed read is recorded")
		failed = reads.Load()
		for _, wait := range []time.Duration{0, 59 * time.Minute} {
			a.clock.Advance(wait)
			runRegistered(t, fleet, "openrails.billing_pass", 1)
			wakeJobs(t, fleet, "openrails.psp_reads")
			holds(t, func() bool { return reads.Load() == failed }, time.Second, 20*time.Millisecond, "a failed read waits for the hourly retry")
		}
		silent.Store(false)
		down.Store(false)
		a.clock.Advance(time.Minute)
		wakeJobs(t, fleet, "openrails.psp_reads")
		eventually(t, func() bool {
			return len(incidentsOf(t, a.alpha, incidents.RenewalStalled, incidents.RenewalMissed, "")) == 1
		}, 20*time.Second, 20*time.Millisecond, "the hourly retry reads NMI and records the missed cycle")
		require.Equal(t, "provider_stalled", renewalMiss(t, a, sub.ID))
		subscriptionSyncState(t, a, sub.ID, "unconfirmed")
		require.True(t, entitled(t, a.alpha, sub.CustomerID, "nmi:member"), "unverified keeps access")
	})
	t.Run("OR-J06-S07/psp-import-commits-with-its-job", func(t *testing.T) {
		a, _ := newNMIWorld(t)
		// A bound producer that is never started: the pull job is queued, not run.
		fleet := hostFleet(t, a.world)
		restore := storageFault(t, a.world, a.world.schema+"_river", "river_job", "NEW.kind = 'openrails.import'")
		_, err := invoke[*billing.PSPImport](t.Context(), a.alpha, "CreatePSPImport", billing.CreatePSPImportParams{PSP: billing.PSPRef{Key: "nmi"}})
		require.Error(t, err)
		imports, err := invoke[*billing.ListPage[billing.PSPImport]](t.Context(), a.alpha, "ListPSPImports", billing.PSPImportListParams{})
		require.NoError(t, err)
		require.Empty(t, imports.Items, "an import whose job was not queued is not kept")
		restore()
		created, err := invoke[*billing.PSPImport](t.Context(), a.alpha, "CreatePSPImport", billing.CreatePSPImportParams{PSP: billing.PSPRef{Key: "nmi"}})
		require.NoError(t, err)
		require.Equal(t, billing.PSPImportPulling, created.Status)
		jobs, err := fleet.JobList(t.Context(), river.NewJobListParams().Kinds("openrails.import"))
		require.NoError(t, err)
		var queued int
		for _, job := range jobs.Jobs {
			if strings.Contains(string(job.EncodedArgs), uuid.UUID(created.ID).String()) {
				queued++
			}
		}
		require.Equal(t, 1, queued, "the import commits with its one job")
	})
}

// declareCCBill gives alpha a CCBill PSP, read by a DataLink pull when feed
// is set.
func declareCCBill(w *world, dataLink string) { declareCCBillAccount(w, "945280", dataLink) }

// declareCCBillAccount declares alpha's sandbox CCBill PSP on account
// accnum-0001, with DataLink at dataLink when set.
func declareCCBillAccount(w *world, accnum, dataLink string) {
	m := cfgMerchant(w.cfg, "alpha")
	psp := billing.CCBillPSP{ClientAccnum: accnum, Subaccounts: []string{"0000", "0001"}, DefaultSubaccount: "0001", Environment: billing.EnvironmentSandbox, Salts: map[string]string{"0001": "critical-ccbill-salt"}}
	if dataLink != "" {
		psp.DatalinkUsername, psp.DatalinkPassword = "critical-datalink", "critical-datalink-password"
		w.deps.ProviderEndpoints = embedded.ProviderEndpoints{CCBillDataLinkURL: dataLink}
	}
	m.PSPs = billing.PSPs{"ccbill": psp.PSPConfig()}
	setCfgMerchant(&w.cfg, "alpha", m)
}

// importCCBillAttribution lands a CCBill membership as a host's book: it
// awaits CCBill's read.
func importCCBillAttribution(t *testing.T, w *world) billing.CustomerID {
	t.Helper()
	product, err := invoke[*billing.Product](t.Context(), w.alpha, "CreateProduct", billing.CreateProductParams{Key: "ccbill-member", DisplayName: "CCBill member", Entitlements: []string{"ccbill:member"}})
	require.NoError(t, err)
	price, err := invoke[*billing.Price](t.Context(), w.alpha, "CreateProviderPrice", billing.CreateProviderPriceParams{ProductID: product.ID, Key: "ccbill-monthly", PSP: "ccbill", FlexID: "critical-flex",
		Currency: "USD", UnitAmount: ptr(decUSD(10_000_000)), BillingIntervalHours: ptr(720)})
	require.NoError(t, err)
	customer := billing.CustomerID(uuid.New())
	book := billing.DeclaredBilling{AsOf: w.clock.Now(), DefaultPSP: billing.PSPRef{Key: "ccbill"}, Customers: []billing.DeclaredCustomer{{Customer: customer}},
		Subscriptions: []billing.DeclaredSubscription{{SourceID: "ccbill-member", Customer: customer, Price: price.ID, Rail: "ccbill", RailSubscriptionID: "0112233445"}}}
	result, err := w.alpha.Merchant().Import(t.Context(), book)
	require.NoError(t, err)
	require.Empty(t, result.Blocked, "%+v", result.Reasons)
	return customer
}

// wakeJobs makes kind's jobs River scheduled on business time available now;
// each still checks its own due time.
func wakeJobs(t *testing.T, fleet *river.Client[pgx.Tx], kind string) {
	t.Helper()
	jobs, err := fleet.JobList(t.Context(), river.NewJobListParams().Kinds(kind).States(rivertype.JobStateScheduled, rivertype.JobStateRetryable, rivertype.JobStateAvailable).First(200))
	require.NoError(t, err)
	for _, job := range jobs.Jobs {
		if !jobWaits(fleet, job) {
			continue
		}
		_, err = fleet.JobRetry(t.Context(), job.ID)
		require.NoError(t, err)
	}
}

type refreshMerchantJob struct {
	MerchantID uuid.UUID `json:"merchant_id"`
}

func (refreshMerchantJob) Kind() string { return "openrails.provider_refresh_requested" }

// refreshMerchant runs the merchant's provider refresh through every window
// it has to read, then waits for the verifications it made due: each PSP's
// reads job reads them.
func refreshMerchant(t *testing.T, fleet *river.Client[pgx.Tx], merchant uuid.UUID) {
	t.Helper()
	event := refreshAttempt(t, fleet, merchant)
	require.Equal(t, river.EventKindJobCompleted, event.Kind, "%+v", event.Job.Errors)
	readsIdle(t, fleet)
}

// readsIdle waits until no PSP's reads job runs or is about to: each has
// read what was due and sleeps until its next row is. It wakes none.
func readsIdle(t *testing.T, fleet *river.Client[pgx.Tx]) {
	t.Helper()
	eventually(t, func() bool { return readsQuiet(t, fleet) }, time.Minute, 50*time.Millisecond, "each PSP's reads job reads what is due")
}

// readsQuiet reports that no PSP's reads job runs or is about to.
func readsQuiet(t *testing.T, fleet *river.Client[pgx.Tx]) bool {
	jobs, err := fleet.JobList(t.Context(), river.NewJobListParams().Kinds("openrails.psp_reads").
		States(rivertype.JobStateAvailable, rivertype.JobStatePending, rivertype.JobStateRunning).First(200))
	if err != nil {
		return false
	}
	for _, job := range jobs.Jobs {
		if job.State != rivertype.JobStateAvailable || job.ScheduledAt.Sub(riverNow(fleet)) < 2*time.Second {
			return false
		}
	}
	return true
}

// refreshAttempt queues the merchant's provider refresh and answers how its
// windows ended: completed, or failed with a read left incomplete, which
// River retries.
func refreshAttempt(t *testing.T, fleet *river.Client[pgx.Tx], merchant uuid.UUID) *river.Event {
	t.Helper()
	events, unsubscribe := fleet.Subscribe(river.EventKindJobCompleted, river.EventKindJobFailed)
	defer unsubscribe()
	job, err := fleet.Insert(t.Context(), refreshMerchantJob{MerchantID: merchant}, &river.InsertOpts{Queue: "provider_refresh"})
	require.NoError(t, err)
	deadline := time.NewTimer(3 * time.Minute)
	defer deadline.Stop()
	for {
		select {
		case event := <-events:
			if event == nil || event.Job.ID != job.Job.ID {
				continue
			}
			return event
		case <-deadline.C:
			t.Fatal("provider refresh did not finish its windows")
		}
	}
}

func ccbillPayments(t *testing.T, w *world, customer billing.CustomerID) map[string]int64 {
	t.Helper()
	payments, err := invoke[*billing.ListPage[billing.Payment]](t.Context(), w.alpha, "ListPayments", billing.PaymentListParams{CustomerID: customer})
	require.NoError(t, err)
	out := map[string]int64{}
	for _, payment := range payments.Items {
		out[payment.TransactionID] = parseDec(t, payment.Amount, knownScale(string(payment.Currency)))
	}
	return out
}
