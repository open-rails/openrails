//go:build integration

package riverjobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jonboulle/clockwork"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"
	"github.com/riverqueue/river/rivermigrate"
	"github.com/riverqueue/river/rivertype"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/jobargs"
	"github.com/open-rails/openrails/internal/merchantdocs"
	"github.com/open-rails/openrails/internal/merchants"
	"github.com/open-rails/openrails/internal/migrate"
	"github.com/open-rails/openrails/internal/rails"
	"github.com/open-rails/openrails/internal/reconcile"
)

type stubVaultHydrationBackoffErr struct {
	until time.Time
}

func (e stubVaultHydrationBackoffErr) Error() string           { return "rate limited" }
func (e stubVaultHydrationBackoffErr) BackoffUntil() time.Time { return e.until }

type stubVaultHydrationRail struct {
	rails.StaticRail
	mu    sync.Mutex
	calls atomic.Int32
	fn    func(ctx context.Context, req reconcile.VaultHydrationRequest) (reconcile.VaultHydrationResult, error)
}

type stubVaultNoopProber struct{}

func (stubVaultNoopProber) ProbeSubscription(context.Context, reconcile.ProbeSubject) (*reconcile.RemoteSnapshot, error) {
	return &reconcile.RemoteSnapshot{}, nil
}

func (r *stubVaultHydrationRail) ArmPull(_ context.Context, _ billing.MerchantID, _ merchants.PSPScope, _ reconcile.ArmOptions) reconcile.ArmedRail {
	return reconcile.ArmedRail{Prober: stubVaultNoopProber{}}
}

func (r *stubVaultHydrationRail) StepVaultHydration(ctx context.Context, req reconcile.VaultHydrationRequest) (reconcile.VaultHydrationResult, error) {
	r.calls.Add(1)
	r.mu.Lock()
	fn := r.fn
	r.mu.Unlock()
	if fn == nil {
		return reconcile.VaultHydrationResult{}, nil
	}
	return fn(ctx, req)
}

func TestPSPVaultHydrationWorkerGuardsAndContinuationHandoff(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("OPENRAILS_CRITICAL_DSN"))
	if dsn == "" {
		t.Skip("OPENRAILS_CRITICAL_DSN is not set")
	}
	ctx := t.Context()
	rawPool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(rawPool.Close)

	schema := "vault_worker_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:20]
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	require.NoError(t, migrate.Apply(ctx, rawPool, migrate.Options{Schema: schema, Logger: logger}))
	t.Cleanup(func() {
		_, _ = rawPool.Exec(context.Background(), fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", pgx.Identifier{schema}.Sanitize()))
	})

	migrator, err := rivermigrate.New(riverpgxv5.New(rawPool), &rivermigrate.Config{Schema: schema, Logger: logger})
	require.NoError(t, err)
	_, err = migrator.Migrate(ctx, rivermigrate.DirectionUp, nil)
	require.NoError(t, err)

	database, err := db.NewWithPGXPool(logger, rawPool, schema)
	require.NoError(t, err)

	mid := billing.MerchantID(uuid.New())
	_, err = database.DataPool().Exec(ctx, `INSERT INTO billing.merchants (id, slug, status, environment) VALUES ($1, $2, 'active', 'test')`, mid.UUID(), "vw-"+uuid.NewString()[:8])
	require.NoError(t, err)

	fs := merchantdocs.NewFileSource()
	fs.Put(mid, merchantdocs.Set{
		HasMerchant: true,
		Merchant:    merchantdocs.Doc[merchantdocs.Merchant]{Value: merchantdocs.Merchant{DisplayName: "VW"}},
		PSPs: map[string]merchantdocs.Doc[merchantdocs.PSP]{
			"nmi-main": {
				Value: merchantdocs.PSP{
					Rail:        "nmi",
					Environment: "test",
					AccountID:   "gw_vw_main",
					Secrets:     map[string]string{"security_key": "sec_vw"},
				},
			},
		},
	})
	cache := merchantdocs.NewCache(logger, fs)
	t.Cleanup(cache.Close)
	svc, err := merchants.NewService(logger, database.DataPool(), cache, &billing.Config{})
	require.NoError(t, err)
	svc.WithRails(rails.DefaultStatic())
	database.SetMerchantConfig(svc)
	cache.SetSync(svc.SyncConfig)
	_, err = cache.Reload(ctx, mid)
	require.NoError(t, err)
	pspID := merchants.PspID("nmi", "test", "gw_vw_main")

	now := time.Now().UTC().Truncate(time.Second)
	stubRail := &stubVaultHydrationRail{StaticRail: rails.StaticRailFor(models.RailNMI)}
	reg := rails.NewRegistry(stubRail)

	verifier := &reconcile.Verifier{
		DB:    database,
		Log:   logger,
		Clock: clockwork.NewFakeClockAt(now),
		Builder: reconcile.MerchantFetcherBuilder{
			Rails:     reg,
			Merchants: svc,
			DB:        database,
			Log:       logger,
		},
	}

	workers := river.NewWorkers()
	river.AddWorker(workers, &PSPVaultHydrationWorker{Verifier: verifier})

	client, err := river.NewClient(riverpgxv5.New(rawPool), &river.Config{
		Schema:  schema,
		Logger:  logger,
		Workers: workers,
		Queues: map[string]river.QueueConfig{
			jobargs.Queue: {MaxWorkers: 1},
		},
	})
	require.NoError(t, err)

	events, cancelSub := client.Subscribe(river.EventKindJobCompleted, river.EventKindJobCancelled, river.EventKindJobFailed)
	t.Cleanup(cancelSub)
	require.NoError(t, client.Start(ctx))
	t.Cleanup(func() {
		stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = client.Stop(stopCtx)
	})

	waitEvent := func(t *testing.T, jobID int64) *river.Event {
		t.Helper()
		deadline := time.After(5 * time.Second)
		for {
			select {
			case ev := <-events:
				if ev.Job != nil && ev.Job.ID == jobID {
					return ev
				}
			case <-deadline:
				t.Fatalf("timed out waiting for river event on job %d", jobID)
			}
		}
	}

	clearJobs := func(t *testing.T) {
		t.Helper()
		_, err := rawPool.Exec(ctx, fmt.Sprintf(`DELETE FROM %s.river_job`, pgx.Identifier{schema}.Sanitize()))
		require.NoError(t, err)
		stubRail.calls.Store(0)
	}

	t.Run("cancels_when_pages_read_meets_or_exceeds_ceiling", func(t *testing.T) {
		clearJobs(t)

		// 1. Pre-flight ceiling check: cancels before invoking provider.
		ins, err := client.Insert(ctx, reconcile.PSPVaultHydrationArgs{
			MerchantID: mid.UUID(),
			PSPID:      pspID,
			Cursor:     "cur-at-cap",
			PagesRead:  jobargs.MaxVaultHydrationPages,
		}, nil)
		require.NoError(t, err)
		ev := waitEvent(t, ins.Job.ID)
		require.Equal(t, river.EventKindJobCancelled, ev.Kind)
		require.Equal(t, int32(0), stubRail.calls.Load(), "must cancel immediately without calling provider when already at ceiling")

		// 2. Post-step ceiling check: refuses continuation once cumulative pages hit ceiling.
		clearJobs(t)
		stubRail.mu.Lock()
		stubRail.fn = func(context.Context, reconcile.VaultHydrationRequest) (reconcile.VaultHydrationResult, error) {
			return reconcile.VaultHydrationResult{Pages: 2, NextCursor: "cur-never", HasMore: true}, nil
		}
		stubRail.mu.Unlock()

		ins2, err := client.Insert(ctx, reconcile.PSPVaultHydrationArgs{
			MerchantID: mid.UUID(),
			PSPID:      pspID,
			Cursor:     "cur-near-cap",
			PagesRead:  jobargs.MaxVaultHydrationPages - 1,
		}, nil)
		require.NoError(t, err)
		ev2 := waitEvent(t, ins2.Job.ID)
		require.Equal(t, river.EventKindJobCancelled, ev2.Kind)
		require.Equal(t, int32(1), stubRail.calls.Load())

		listed, err := client.JobList(ctx, river.NewJobListParams().Kinds(reconcile.KindPSPVaultHydration).States(
			rivertype.JobStateAvailable, rivertype.JobStateScheduled, rivertype.JobStatePending))
		require.NoError(t, err)
		require.Empty(t, listed.Jobs, "must not enqueue continuation past cumulative page ceiling")
	})

	t.Run("mid_step_backoff_schedules_continuation_at_next_cursor_instead_of_replaying_stale_cursor", func(t *testing.T) {
		clearJobs(t)
		backoffUntil := now.Add(10 * time.Minute)
		stubRail.mu.Lock()
		stubRail.fn = func(_ context.Context, req reconcile.VaultHydrationRequest) (reconcile.VaultHydrationResult, error) {
			require.Equal(t, "cur-1", req.Cursor)
			return reconcile.VaultHydrationResult{
				Pages:      2,
				NextCursor: "cur-3",
				HasMore:    true,
			}, stubVaultHydrationBackoffErr{until: backoffUntil}
		}
		stubRail.mu.Unlock()

		ins, err := client.Insert(ctx, reconcile.PSPVaultHydrationArgs{
			MerchantID: mid.UUID(),
			PSPID:      pspID,
			Cursor:     "cur-1",
			PagesRead:  5,
		}, nil)
		require.NoError(t, err)
		ev := waitEvent(t, ins.Job.ID)
		require.Equal(t, river.EventKindJobCompleted, ev.Kind, "current job must complete once continuation is scheduled at NextCursor")

		listed, err := client.JobList(ctx, river.NewJobListParams().Kinds(reconcile.KindPSPVaultHydration).States(rivertype.JobStateScheduled))
		require.NoError(t, err)
		require.Len(t, listed.Jobs, 1, "must schedule exactly one continuation job at NextCursor")
		var gotArgs reconcile.PSPVaultHydrationArgs
		require.NoError(t, json.Unmarshal(listed.Jobs[0].EncodedArgs, &gotArgs))
		require.Equal(t, "cur-3", gotArgs.Cursor)
		require.Equal(t, 7, gotArgs.PagesRead)
		require.WithinDuration(t, backoffUntil, listed.Jobs[0].ScheduledAt, 2*time.Second)

		// Also verify partial transient error (non-backoff) hands off cursor with delay instead of replaying cur-1!
		clearJobs(t)
		stubRail.mu.Lock()
		stubRail.fn = func(context.Context, reconcile.VaultHydrationRequest) (reconcile.VaultHydrationResult, error) {
			return reconcile.VaultHydrationResult{
				Pages:      3,
				NextCursor: "cur-transient",
				HasMore:    true,
			}, errors.New("temporary 503")
		}
		stubRail.mu.Unlock()

		insErr, err := client.Insert(ctx, reconcile.PSPVaultHydrationArgs{
			MerchantID: mid.UUID(),
			PSPID:      pspID,
			Cursor:     "cur-start",
			PagesRead:  1,
		}, nil)
		require.NoError(t, err)
		evErr := waitEvent(t, insErr.Job.ID)
		require.Equal(t, river.EventKindJobCompleted, evErr.Kind)

		listedErr, err := client.JobList(ctx, river.NewJobListParams().Kinds(reconcile.KindPSPVaultHydration).States(rivertype.JobStateScheduled))
		require.NoError(t, err)
		require.Len(t, listedErr.Jobs, 1)
		var gotErrArgs reconcile.PSPVaultHydrationArgs
		require.NoError(t, json.Unmarshal(listedErr.Jobs[0].EncodedArgs, &gotErrArgs))
		require.Equal(t, "cur-transient", gotErrArgs.Cursor)
		require.Equal(t, 4, gotErrArgs.PagesRead)
		require.WithinDuration(t, now.Add(vaultHydrationPartialRetryDelay), listedErr.Jobs[0].ScheduledAt, 2*time.Second)
	})

	t.Run("duplicate_root_sweep_exits_without_provider_calls_when_continuation_exists", func(t *testing.T) {
		clearJobs(t)
		stubRail.mu.Lock()
		stubRail.fn = func(context.Context, reconcile.VaultHydrationRequest) (reconcile.VaultHydrationResult, error) {
			return reconcile.VaultHydrationResult{}, errors.New("must not be invoked for duplicate root sweep")
		}
		stubRail.mu.Unlock()

		// Seed a scheduled continuation job for (mid, pspID).
		contOpts := (reconcile.PSPVaultHydrationArgs{}).InsertOpts()
		contOpts.ScheduledAt = now.Add(15 * time.Minute)
		_, err := client.Insert(ctx, reconcile.PSPVaultHydrationArgs{
			MerchantID: mid.UUID(),
			PSPID:      pspID,
			Cursor:     "cur-in-flight",
			PagesRead:  4,
		}, &contOpts)
		require.NoError(t, err)

		// Enqueue a concurrent root sweep (Cursor == "") for the same PSP.
		rootIns, err := client.Insert(ctx, reconcile.PSPVaultHydrationArgs{
			MerchantID: mid.UUID(),
			PSPID:      pspID,
		}, nil)
		require.NoError(t, err)
		ev := waitEvent(t, rootIns.Job.ID)
		require.Equal(t, river.EventKindJobCompleted, ev.Kind)
		require.Equal(t, int32(0), stubRail.calls.Load(), "duplicate root sweep must exit cleanly without calling provider when continuation is active")
	})

	t.Run("stale_running_row_does_not_block_root_sweep_when_lock_is_free", func(t *testing.T) {
		clearJobs(t)
		stubRail.mu.Lock()
		stubRail.fn = func(context.Context, reconcile.VaultHydrationRequest) (reconcile.VaultHydrationResult, error) {
			return reconcile.VaultHydrationResult{Pages: 1}, nil
		}
		stubRail.mu.Unlock()

		// Seed a stale state='running' row (simulating a crashed replica whose
		// advisory lock session already dropped).
		encodedArgs, err := json.Marshal(reconcile.PSPVaultHydrationArgs{
			MerchantID: mid.UUID(),
			PSPID:      pspID,
			Cursor:     "cur-stale",
			PagesRead:  1,
		})
		require.NoError(t, err)
		_, err = rawPool.Exec(ctx,
			fmt.Sprintf(`INSERT INTO %s.river_job (kind, args, state, attempt, max_attempts, attempted_at, scheduled_at)
				VALUES ($1, $2::jsonb, 'running', 1, 25, now() - interval '2 minutes', now() - interval '2 minutes')`,
				pgx.Identifier{schema}.Sanitize()),
			reconcile.KindPSPVaultHydration, encodedArgs)
		require.NoError(t, err)

		rootIns, err := client.Insert(ctx, reconcile.PSPVaultHydrationArgs{
			MerchantID: mid.UUID(),
			PSPID:      pspID,
		}, nil)
		require.NoError(t, err)
		ev := waitEvent(t, rootIns.Job.ID)
		require.Equal(t, river.EventKindJobCompleted, ev.Kind)
		require.Equal(t, int32(1), stubRail.calls.Load(), "root sweep must run when advisory lock is free despite stale running river_job row")
	})
}
