//go:build integration

package riverjobs

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jonboulle/clockwork"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/eventstore"
	"github.com/open-rails/openrails/internal/jobargs"
	"github.com/open-rails/openrails/internal/migrate"
	"github.com/open-rails/openrails/internal/modules/ledger"
)

func TestUsageBackfillWorkerTerminalFailureAndOrphanRecovery(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("OPENRAILS_CRITICAL_DSN"))
	if dsn == "" {
		dsn = strings.TrimSpace(os.Getenv("OPENRAILS_E2E_DSN"))
	}
	if dsn == "" {
		t.Skip("OPENRAILS_CRITICAL_DSN / OPENRAILS_E2E_DSN is not set")
	}
	ctx := t.Context()
	rawPool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(rawPool.Close)

	suffix := strings.ReplaceAll(uuid.NewString(), "-", "")[:14]
	schema := "backfill_rec_" + suffix
	riverSchema := schema + "_river"
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	require.NoError(t, migrate.Apply(ctx, rawPool, migrate.Options{Schema: schema, RiverSchema: riverSchema, Logger: logger}))
	t.Cleanup(func() {
		_, _ = rawPool.Exec(context.Background(), fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", pgx.Identifier{riverSchema}.Sanitize()))
		_, _ = rawPool.Exec(context.Background(), fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", pgx.Identifier{schema}.Sanitize()))
	})

	database, err := db.NewWithPGXPool(logger, rawPool, schema)
	require.NoError(t, err)

	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	clock := clockwork.NewFakeClockAt(now)
	mid := billing.MerchantID(uuid.New())
	tbl := func(name string) string { return pgx.Identifier{schema, name}.Sanitize() }

	_, err = rawPool.Exec(ctx, `INSERT INTO `+tbl("merchants")+` (id, slug, status, writes, destructive_armed) VALUES ($1, $2, 'active', 'full', true)`,
		mid.UUID(), "bf-"+suffix)
	require.NoError(t, err)

	insertBackfillRow := func(status string, createdAt time.Time, startedAt *time.Time) uuid.UUID {
		t.Helper()
		id := uuid.New()
		_, ierr := rawPool.Exec(ctx, `INSERT INTO `+tbl("usage_backfill_jobs")+`
			(merchant_id, id, reason, status, total_events, created_at, started_at)
			VALUES ($1, $2, 'backfill test', $3, 1, $4, $5)`,
			mid.UUID(), id, status, createdAt, startedAt)
		require.NoError(t, ierr)
		return id
	}

	readBackfillRow := func(id uuid.UUID) (status string, completedAt *time.Time, lastError *string) {
		t.Helper()
		require.NoError(t, rawPool.QueryRow(ctx,
			`SELECT status, completed_at, last_error FROM `+tbl("usage_backfill_jobs")+` WHERE merchant_id = $1 AND id = $2`,
			mid.UUID(), id).Scan(&status, &completedAt, &lastError))
		return status, completedAt, lastError
	}

	worker := &UsageBackfillWorker{
		DB:     database,
		Ledger: ledger.NewService(database, nil, clock),
		Clock:  clock,
		Log:    logger,
	}

	// 1. store == nil (JobCancel) marks business row failed immediately.
	noStoreID := insertBackfillRow("queued", now, nil)
	err = worker.Work(ctx, &river.Job[jobargs.UsageBackfillArgs]{
		JobRow: &rivertype.JobRow{Attempt: 1, MaxAttempts: jobargs.UsageBackfillMaxAttempts},
		Args:   jobargs.UsageBackfillArgs{MerchantID: mid.UUID(), BackfillID: noStoreID},
	})
	require.Error(t, err)
	status, completedAt, lastErr := readBackfillRow(noStoreID)
	require.Equal(t, string(billing.UsageBackfillFailed), status)
	require.NotNil(t, completedAt)
	require.NotNil(t, lastErr)
	require.NotEmpty(t, *lastErr)

	// Attach an available event store stub for completion / start failure tests.
	database.SetEventStore(&eventstore.Store{})

	// 2. Final attempt (5/5) CompleteUsageBackfillJob failure marks business row failed
	//    (refused_count=2 violates accepted_count + refused_count <= total_events=1).
	completeFailID := insertBackfillRow("queued", now, nil)
	err = worker.Work(ctx, &river.Job[jobargs.UsageBackfillArgs]{
		JobRow: &rivertype.JobRow{Attempt: jobargs.UsageBackfillMaxAttempts, MaxAttempts: jobargs.UsageBackfillMaxAttempts},
		Args: jobargs.UsageBackfillArgs{
			MerchantID: mid.UUID(),
			BackfillID: completeFailID,
			EarlyRefusals: []billing.UsageEventRefusal{
				{Index: 0, ID: "e1", Status: 400},
				{Index: 1, ID: "e2", Status: 400},
			},
		},
	})
	require.Error(t, err)
	status, completedAt, lastErr = readBackfillRow(completeFailID)
	require.Equal(t, string(billing.UsageBackfillFailed), status, "final attempt completion failure must mark row failed")
	require.NotNil(t, completedAt)
	require.NotNil(t, lastErr)
	require.Contains(t, *lastErr, "usage_backfill_jobs_counts_check")

	// 3. Final attempt (5/5) with an already-canceled ctx still records failed via detached ctx.
	canceledID := insertBackfillRow("queued", now, nil)
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	err = worker.Work(canceledCtx, &river.Job[jobargs.UsageBackfillArgs]{
		JobRow: &rivertype.JobRow{Attempt: jobargs.UsageBackfillMaxAttempts, MaxAttempts: jobargs.UsageBackfillMaxAttempts},
		Args:   jobargs.UsageBackfillArgs{MerchantID: mid.UUID(), BackfillID: canceledID},
	})
	require.Error(t, err)
	status, completedAt, lastErr = readBackfillRow(canceledID)
	require.Equal(t, string(billing.UsageBackfillFailed), status, "canceled ctx on final attempt must still mark row failed")
	require.NotNil(t, completedAt)
	require.NotNil(t, lastErr)

	// 4. Orphan reconciliation via CleanupExpiredDataWorker reconciles stale nonterminal
	//    rows whose River job is discarded, cancelled, or absent, while leaving active
	//    and young rows untouched.
	staleAt := now.Add(-2 * time.Hour)
	youngAt := now.Add(-10 * time.Minute)

	orphanDiscardedID := insertBackfillRow("running", staleAt, &staleAt)
	orphanCancelledID := insertBackfillRow("queued", staleAt, nil)
	orphanAbsentID := insertBackfillRow("running", staleAt, &staleAt)
	activeRunningID := insertBackfillRow("running", staleAt, &staleAt)
	youngQueuedID := insertBackfillRow("queued", youngAt, nil)

	riverJobsTbl := pgx.Identifier{riverSchema, "river_job"}.Sanitize()
	riverStateType := pgx.Identifier{riverSchema, "river_job_state"}.Sanitize()
	insertRiverJob := func(backfillID uuid.UUID, state string) {
		t.Helper()
		rawArgs, merr := json.Marshal(jobargs.UsageBackfillArgs{MerchantID: mid.UUID(), BackfillID: backfillID})
		require.NoError(t, merr)
		var finalizedAt *time.Time
		if state == "discarded" || state == "cancelled" || state == "completed" {
			finalizedAt = &staleAt
		}
		_, ierr := rawPool.Exec(ctx,
			`INSERT INTO `+riverJobsTbl+` (kind, state, args, attempt, max_attempts, priority, queue, created_at, scheduled_at, finalized_at)
			 VALUES ($1, $2::`+riverStateType+`, $3::jsonb, 5, 5, 1, $4, $5, $5, $6)`,
			jobargs.KindUsageBackfill, state, rawArgs, QueueBilling, staleAt, finalizedAt)
		require.NoError(t, ierr)
	}
	insertRiverJob(orphanDiscardedID, "discarded")
	insertRiverJob(orphanCancelledID, "cancelled")
	insertRiverJob(activeRunningID, "running")

	cleanupWorker := CleanupExpiredDataWorker{
		DB:          database,
		RiverSchema: riverSchema,
		Clock:       clock,
		Config:      DefaultCleanupConfig(),
		Log:         logger,
	}
	next, err := cleanupWorker.sweep(ctx, nil)
	require.NoError(t, err)
	require.Nil(t, next)

	for _, id := range []uuid.UUID{orphanDiscardedID, orphanCancelledID, orphanAbsentID} {
		st, comp, lerr := readBackfillRow(id)
		require.Equal(t, string(billing.UsageBackfillFailed), st, "orphaned backfill %s must be marked failed", id)
		require.NotNil(t, comp)
		require.NotNil(t, lerr)
		require.NotEmpty(t, *lerr)
	}

	st, comp, _ := readBackfillRow(activeRunningID)
	require.Equal(t, string(billing.UsageBackfillRunning), st, "backfill with active River job must remain running")
	require.Nil(t, comp)

	st, comp, _ = readBackfillRow(youngQueuedID)
	require.Equal(t, string(billing.UsageBackfillQueued), st, "young backfill within timeout must remain queued")
	require.Nil(t, comp)
}
