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
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/jobargs"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/merchantdocs"
	"github.com/open-rails/openrails/internal/merchants"
	"github.com/open-rails/openrails/internal/migrate"
	"github.com/open-rails/openrails/internal/rails"
	"github.com/open-rails/openrails/internal/reconcile"
)

type stubResidualSweepBackoffErr struct {
	until time.Time
}

func (e stubResidualSweepBackoffErr) Error() string           { return "rate limited" }
func (e stubResidualSweepBackoffErr) BackoffUntil() time.Time { return e.until }

type stubResidualSweepRail struct {
	rails.StaticRail
	mu    sync.Mutex
	calls atomic.Int32
	fn    func(ctx context.Context, req reconcile.ResidualSweepRequest) (reconcile.ResidualSweepResult, error)
}

func (r *stubResidualSweepRail) ArmPull(_ context.Context, _ billing.MerchantID, _ merchants.PSPScope, _ reconcile.ArmOptions) reconcile.ArmedRail {
	return reconcile.ArmedRail{Prober: stubVaultNoopProber{}}
}

func (r *stubResidualSweepRail) StepResidualSweep(ctx context.Context, req reconcile.ResidualSweepRequest) (reconcile.ResidualSweepResult, error) {
	r.calls.Add(1)
	r.mu.Lock()
	fn := r.fn
	r.mu.Unlock()
	if fn == nil {
		return reconcile.ResidualSweepResult{}, nil
	}
	return fn(ctx, req)
}

func TestPSPResidualSweepWorkerGuardsAndContinuationHandoff(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("OPENRAILS_CRITICAL_DSN"))
	if dsn == "" {
		t.Skip("OPENRAILS_CRITICAL_DSN is not set")
	}
	ctx := t.Context()
	rawPool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(rawPool.Close)

	schema := "residual_worker_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:18]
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
	_, err = database.DataPool().Exec(ctx,
		`INSERT INTO billing.merchants (id, slug, status, environment, writes, destructive_armed) VALUES ($1, $2, 'active', 'test', 'full', true)`,
		mid.UUID(), "rw-"+uuid.NewString()[:8])
	require.NoError(t, err)

	fs := merchantdocs.NewFileSource()
	fs.Put(mid, merchantdocs.Set{
		HasMerchant: true,
		Merchant:    merchantdocs.Doc[merchantdocs.Merchant]{Value: merchantdocs.Merchant{DisplayName: "RW"}},
		PSPs: map[string]merchantdocs.Doc[merchantdocs.PSP]{
			"nmi-main": {
				Value: merchantdocs.PSP{
					Rail:        "nmi",
					Environment: "test",
					AccountID:   "gw_rw_main",
					Secrets:     map[string]string{"security_key": "sec_rw"},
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
	pspID := merchants.PspID("nmi", "test", "gw_rw_main")

	now := time.Now().UTC().Truncate(time.Second)
	// Seed Phase 1 roster mark + completed Phase 2b history marks so readiness passes!
	require.NoError(t, database.RunInMerchantConn(merchant.WithID(ctx, mid), func(ctx context.Context) error {
		q := database.Gen(ctx)
		if err := q.UpsertPSPRosterMark(ctx, gen.UpsertPSPRosterMarkParams{
			MerchantID: mid.UUID(), PspID: pspID, WatermarkAt: now,
		}); err != nil {
			return err
		}
		if err := q.UpsertPSPHistoryMark(ctx, gen.UpsertPSPHistoryMarkParams{
			MerchantID: mid.UUID(), PspID: pspID, EventDomain: reconcile.HistoryCursor, WatermarkAt: reconcile.HistoryFloor,
		}); err != nil {
			return err
		}
		return q.UpsertPSPHistoryMark(ctx, gen.UpsertPSPHistoryMarkParams{
			MerchantID: mid.UUID(), PspID: pspID, EventDomain: reconcile.HistoryRows, WatermarkAt: reconcile.HistoryFloor.Add(10 * 24 * time.Hour),
		})
	}))

	stubRail := &stubResidualSweepRail{StaticRail: rails.StaticRailFor(models.RailNMI)}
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
	river.AddWorker(workers, &PSPResidualSweepWorker{Verifier: verifier})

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
	t.Cleanup(func() { _ = client.Stop(context.Background()) })

	waitJobEvent := func(jobID int64) *river.Event {
		t.Helper()
		deadline := time.After(10 * time.Second)
		for {
			select {
			case ev := <-events:
				if ev.Job != nil && ev.Job.ID == jobID {
					return ev
				}
			case <-deadline:
				t.Fatalf("timed out waiting for job %d", jobID)
			}
		}
	}

	cleanupJobs := func() {
		t.Helper()
		_, err := rawPool.Exec(ctx, `DELETE FROM `+schema+`.river_job`)
		require.NoError(t, err)
	}

	idBatch1 := uuid.MustParse("01900000-0000-7000-8000-000000000001")
	idBatch2 := uuid.MustParse("01900000-0000-7000-8000-000000000002")
	idBatch3 := uuid.MustParse("01900000-0000-7000-8000-000000000003")

	t.Run("cumulative_batch_ceiling_cancels_job_before_and_after_step", func(t *testing.T) {
		cleanupJobs()
		beforeCalls := stubRail.calls.Load()

		ins, err := client.Insert(ctx, reconcile.PSPResidualSweepArgs{
			MerchantID:  mid.UUID(),
			PSPID:       pspID,
			AfterID:     idBatch1,
			BatchesRead: jobargs.MaxResidualSweepBatches,
		}, nil)
		require.NoError(t, err)
		ev := waitJobEvent(ins.Job.ID)
		require.Equal(t, river.EventKindJobCancelled, ev.Kind)
		require.Equal(t, beforeCalls, stubRail.calls.Load(), "must cancel immediately without invoking rail")

		stubRail.mu.Lock()
		stubRail.fn = func(context.Context, reconcile.ResidualSweepRequest) (reconcile.ResidualSweepResult, error) {
			return reconcile.ResidualSweepResult{Batches: 1, LastID: idBatch2, HasMore: true}, nil
		}
		stubRail.mu.Unlock()
		ins2, err := client.Insert(ctx, reconcile.PSPResidualSweepArgs{
			MerchantID:  mid.UUID(),
			PSPID:       pspID,
			AfterID:     idBatch1,
			BatchesRead: jobargs.MaxResidualSweepBatches - 1,
		}, nil)
		require.NoError(t, err)
		ev2 := waitJobEvent(ins2.Job.ID)
		require.Equal(t, river.EventKindJobCancelled, ev2.Kind)
	})

	t.Run("mid_step_backoff_and_error_hand_off_last_id_to_scheduled_continuation", func(t *testing.T) {
		cleanupJobs()
		stubRail.mu.Lock()
		stubRail.fn = func(context.Context, reconcile.ResidualSweepRequest) (reconcile.ResidualSweepResult, error) {
			return reconcile.ResidualSweepResult{
				Batches: 1, Probed: 8, SoftDeleted: 8, LastID: idBatch1, HasMore: true,
			}, stubResidualSweepBackoffErr{until: now.Add(5 * time.Minute)}
		}
		stubRail.mu.Unlock()

		ins, err := client.Insert(ctx, reconcile.PSPResidualSweepArgs{
			MerchantID: mid.UUID(), PSPID: pspID,
		}, nil)
		require.NoError(t, err)
		ev := waitJobEvent(ins.Job.ID)
		require.Equal(t, river.EventKindJobCompleted, ev.Kind)

		listed, err := client.JobList(ctx, river.NewJobListParams().Kinds(reconcile.KindPSPResidualSweep).States(rivertype.JobStateScheduled))
		require.NoError(t, err)
		require.Len(t, listed.Jobs, 1, "partial backoff must schedule continuation job")
		var gotArgs reconcile.PSPResidualSweepArgs
		require.NoError(t, json.Unmarshal(listed.Jobs[0].EncodedArgs, &gotArgs))
		require.Equal(t, idBatch1, gotArgs.AfterID)
		require.Equal(t, 1, gotArgs.BatchesRead)

		cleanupJobs()
		stubRail.mu.Lock()
		stubRail.fn = func(context.Context, reconcile.ResidualSweepRequest) (reconcile.ResidualSweepResult, error) {
			return reconcile.ResidualSweepResult{
				Batches: 1, Probed: 8, SoftDeleted: 8, LastID: idBatch2, HasMore: true,
			}, errors.New("upstream 502")
		}
		stubRail.mu.Unlock()

		insErr, err := client.Insert(ctx, reconcile.PSPResidualSweepArgs{
			MerchantID: mid.UUID(), PSPID: pspID, AfterID: idBatch1, BatchesRead: 1,
		}, nil)
		require.NoError(t, err)
		evErr := waitJobEvent(insErr.Job.ID)
		require.Equal(t, river.EventKindJobCompleted, evErr.Kind)

		listedErr, err := client.JobList(ctx, river.NewJobListParams().Kinds(reconcile.KindPSPResidualSweep).States(rivertype.JobStateScheduled))
		require.NoError(t, err)
		require.Len(t, listedErr.Jobs, 1, "partial error must schedule continuation job from LastID")
		var gotErrArgs reconcile.PSPResidualSweepArgs
		require.NoError(t, json.Unmarshal(listedErr.Jobs[0].EncodedArgs, &gotErrArgs))
		require.Equal(t, idBatch2, gotErrArgs.AfterID)
		require.Equal(t, 2, gotErrArgs.BatchesRead)
	})

	t.Run("duplicate_root_sweep_exits_cleanly_while_continuation_is_active", func(t *testing.T) {
		cleanupJobs()
		beforeCalls := stubRail.calls.Load()

		contOpts := (reconcile.PSPResidualSweepArgs{}).InsertOpts()
		contOpts.ScheduledAt = now.Add(time.Hour)
		_, err := client.Insert(ctx, reconcile.PSPResidualSweepArgs{
			MerchantID: mid.UUID(), PSPID: pspID, AfterID: idBatch3, BatchesRead: 3,
		}, &contOpts)
		require.NoError(t, err)

		rootIns, err := client.Insert(ctx, reconcile.PSPResidualSweepArgs{
			MerchantID: mid.UUID(), PSPID: pspID,
		}, nil)
		require.NoError(t, err)
		ev := waitJobEvent(rootIns.Job.ID)
		require.Equal(t, river.EventKindJobCompleted, ev.Kind)
		require.Equal(t, beforeCalls, stubRail.calls.Load(), "root sweep must skip when continuation is active")
	})

	t.Run("credentials_refused_cancels_job", func(t *testing.T) {
		cleanupJobs()
		stubRail.mu.Lock()
		stubRail.fn = func(context.Context, reconcile.ResidualSweepRequest) (reconcile.ResidualSweepResult, error) {
			return reconcile.ResidualSweepResult{}, rails.ErrKeyRefused
		}
		stubRail.mu.Unlock()

		ins, err := client.Insert(ctx, reconcile.PSPResidualSweepArgs{
			MerchantID: mid.UUID(), PSPID: pspID,
		}, nil)
		require.NoError(t, err)
		ev := waitJobEvent(ins.Job.ID)
		require.Equal(t, river.EventKindJobCancelled, ev.Kind)

		// Clear credentials_refused from psp_sync_state while preserving seeded watermarks for subsequent subtests.
		_, err = rawPool.Exec(ctx, `UPDATE `+schema+`.psp_sync_state SET failing_since = NULL, failed_at = NULL, failure = NULL WHERE merchant_id = $1 AND psp_id = $2`, mid.UUID(), pspID)
		require.NoError(t, err)
	})

	t.Run("multi_batch_incomplete_pass_prevents_premature_done_mark", func(t *testing.T) {
		cleanupJobs()
		// Reset durable residual sweep state to Queued on psp_sync_state.
		_, err := rawPool.Exec(ctx,
			`INSERT INTO `+schema+`.psp_sync_state (merchant_id, psp_id, residual_sweep_state)
			 VALUES ($1, $2, $3)
			 ON CONFLICT (merchant_id, psp_id, card_vault_id) DO UPDATE
			 SET residual_sweep_state = EXCLUDED.residual_sweep_state, updated_at = now()`,
			mid.UUID(), pspID, jobargs.ResidualSweepQueued)
		require.NoError(t, err)

		var batch2Done atomic.Bool
		stubRail.mu.Lock()
		stubRail.fn = func(_ context.Context, req reconcile.ResidualSweepRequest) (reconcile.ResidualSweepResult, error) {
			if req.AfterID == uuid.Nil {
				// Batch 1 encounters 1 per-row probe error and hands off HasMore=true.
				return reconcile.ResidualSweepResult{
					Batches: 1, Probed: 5, ProbeErrors: 1, LastID: idBatch1, HasMore: true,
				}, nil
			}
			// Batch 2 completes cleanly with ProbeErrors=0, HasMore=false.
			batch2Done.Store(true)
			return reconcile.ResidualSweepResult{
				Batches: 1, Probed: 3, SoftDeleted: 3, LastID: idBatch2, HasMore: false,
			}, nil
		}
		stubRail.mu.Unlock()

		ins, err := client.Insert(ctx, reconcile.PSPResidualSweepArgs{
			MerchantID: mid.UUID(), PSPID: pspID,
		}, nil)
		require.NoError(t, err)
		ev1 := waitJobEvent(ins.Job.ID)
		require.Equal(t, river.EventKindJobCompleted, ev1.Kind)

		// Wait for batch 2 continuation job to complete!
		deadline := time.Now().Add(10 * time.Second)
		for !batch2Done.Load() && time.Now().Before(deadline) {
			time.Sleep(25 * time.Millisecond)
		}
		require.True(t, batch2Done.Load(), "batch 2 continuation must run")

		// Wait until no residual sweep jobs remain active/available/running.
		require.Eventually(t, func() bool {
			listed, lerr := client.JobList(ctx, river.NewJobListParams().Kinds(reconcile.KindPSPResidualSweep).States(
				rivertype.JobStateAvailable, rivertype.JobStatePending, rivertype.JobStateRunning,
			))
			return lerr == nil && len(listed.Jobs) == 0
		}, 5*time.Second, 25*time.Millisecond)

		// Because batch 1 had ProbeErrors > 0, IncompletePass=true must prevent
		// batch 2 from prematurely advancing durable state to ResidualSweepDone!
		var state string
		require.NoError(t, rawPool.QueryRow(ctx,
			`SELECT residual_sweep_state FROM `+schema+`.psp_sync_state WHERE merchant_id = $1 AND psp_id = $2`,
			mid.UUID(), pspID).Scan(&state))
		require.Equal(t, jobargs.ResidualSweepQueued, state, "multi-batch pass with earlier ProbeErrors must NOT stamp ResidualSweepDone")
	})

	t.Run("pending_import_reads_snoozes_instead_of_completing_job", func(t *testing.T) {
		cleanupJobs()
		// Insert a pending Phase 1 import read row into billing.psp_reads.
		prodID, custID, subID := uuid.New(), uuid.New(), uuid.New()
		_, err := rawPool.Exec(ctx, `INSERT INTO `+schema+`.products (merchant_id, id, key, display_name, tier_rank, archived) VALUES ($1, $2, 'p-snooze', 'P', 0, false)`, mid.UUID(), prodID)
		require.NoError(t, err)
		_, err = rawPool.Exec(ctx, `INSERT INTO `+schema+`.customers (merchant_id, id) VALUES ($1, $2)`, mid.UUID(), custID)
		require.NoError(t, err)
		_, err = rawPool.Exec(ctx, `
			INSERT INTO `+schema+`.subscriptions (id, merchant_id, customer_id, product_id, psp_id, rail, collection_policy, card_subscription, status, created_at, updated_at)
			VALUES ($1, $2, $3, $4, $5, 'nmi', 'nmi_schedule', true, 'active', $6, $6)`,
			subID, mid.UUID(), custID, prodID, pspID, now)
		require.NoError(t, err)
		_, err = rawPool.Exec(ctx, `
			INSERT INTO `+schema+`.psp_reads (merchant_id, subscription_id, psp_id, reasons, due_at)
			VALUES ($1, $2, $3, '{import}', $4)`,
			mid.UUID(), subID, pspID, now)
		require.NoError(t, err)
		t.Cleanup(func() {
			_, _ = rawPool.Exec(context.Background(), `DELETE FROM `+schema+`.psp_reads WHERE merchant_id = $1 AND subscription_id = $2`, mid.UUID(), subID)
		})

		beforeCalls := stubRail.calls.Load()
		ins, err := client.Insert(ctx, reconcile.PSPResidualSweepArgs{
			MerchantID: mid.UUID(), PSPID: pspID,
		}, nil)
		require.NoError(t, err)

		// River snoozes the job to JobStateScheduled (not Completed) without invoking rail!
		require.Eventually(t, func() bool {
			got, gerr := client.JobGet(ctx, ins.Job.ID)
			return gerr == nil && got.State == rivertype.JobStateScheduled
		}, 5*time.Second, 25*time.Millisecond, "pending Phase 1 import reads must snooze the worker instead of completing")
		require.Equal(t, beforeCalls, stubRail.calls.Load(), "snoozed NotReady job must not invoke rail")
	})
}
