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
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"
	"github.com/riverqueue/river/rivermigrate"
	"github.com/riverqueue/river/rivertype"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/jobargs"
	"github.com/open-rails/openrails/internal/reconcile"
)

func openPSPReadLockIntegrationDB(t *testing.T) (*pgxpool.Pool, *db.DB, string, *slog.Logger) {
	t.Helper()
	dsn := strings.TrimSpace(os.Getenv("OPENRAILS_CRITICAL_DSN"))
	if dsn == "" {
		t.Skip("OPENRAILS_CRITICAL_DSN is not set")
	}
	ctx := t.Context()
	rawPool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(rawPool.Close)

	schema := "psp_read_lock_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
	_, err = rawPool.Exec(ctx, "CREATE SCHEMA "+pgx.Identifier{schema}.Sanitize())
	require.NoError(t, err)
	t.Cleanup(func() {
		_, _ = rawPool.Exec(context.Background(), fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", pgx.Identifier{schema}.Sanitize()))
	})

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	database, err := db.NewWithPGXPool(logger, rawPool, schema)
	require.NoError(t, err)
	return rawPool, database, schema, logger
}

// acquirePSPReadLockUntil polls acquirePSPReadLock on the caller's goroutine
// until acquired or timeout elapses, avoiding background goroutine races or
// leaked lock sessions on timeout.
func acquirePSPReadLockUntil(t *testing.T, ctx context.Context, database *db.DB, mid billing.MerchantID, psp uuid.UUID, timeout time.Duration, msg string) (context.Context, func()) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		workCtx, release, acquired, err := acquirePSPReadLock(ctx, database, mid, psp)
		require.NoError(t, err)
		if acquired {
			return workCtx, release
		}
		if time.Now().After(deadline) {
			t.Fatal(msg)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestPSPReadLockConcurrencyAndIsolation(t *testing.T) {
	rawPool, database, schemaA, logger := openPSPReadLockIntegrationDB(t)
	ctx := t.Context()

	midA := billing.MerchantID(uuid.New())
	midB := billing.MerchantID(uuid.New())
	pspA := uuid.New()
	pspB := uuid.New()

	// Concurrent callers for the exact same (schema, merchant, psp) serialize:
	// exactly one wins and the other gets acquired=false.
	var errs [2]error
	var acquired [2]bool
	var releases [2]func()
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range 2 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			_, rel, ok, err := acquirePSPReadLock(ctx, database, midA, pspA)
			errs[idx] = err
			acquired[idx] = ok
			releases[idx] = rel
		}(i)
	}
	close(start)
	wg.Wait()

	// Register cleanup for every non-nil release before asserting so no lock
	// session can leak even if an assertion fails.
	for i := range releases {
		if releases[i] != nil {
			t.Cleanup(releases[i])
		}
	}

	wins := 0
	var winnerRelease func()
	for i := range errs {
		require.NoError(t, errs[i])
		if acquired[i] {
			wins++
			winnerRelease = releases[i]
		}
	}
	require.Equal(t, 1, wins, "exactly one concurrent caller must hold the lock")
	require.NotNil(t, winnerRelease)

	// Contention on the same (schema, merchant, psp) fails cleanly.
	_, relContended, ok, err := acquirePSPReadLock(ctx, database, midA, pspA)
	require.NoError(t, err)
	require.False(t, ok)
	require.Nil(t, relContended)

	// Different PSP for the same merchant acquires independently.
	_, relOtherPSP, ok, err := acquirePSPReadLock(ctx, database, midA, pspB)
	require.NoError(t, err)
	require.True(t, ok)
	t.Cleanup(relOtherPSP)

	// Different merchant for the same PSP acquires independently.
	_, relOtherMerchant, ok, err := acquirePSPReadLock(ctx, database, midB, pspA)
	require.NoError(t, err)
	require.True(t, ok)
	t.Cleanup(relOtherMerchant)

	// Different schema for the same (merchant, psp) acquires independently.
	schemaB := schemaA + "_other"
	dbOtherSchema, err := db.NewWithPGXPool(logger, rawPool, schemaB)
	require.NoError(t, err)
	_, relOtherSchema, ok, err := acquirePSPReadLock(ctx, dbOtherSchema, midA, pspA)
	require.NoError(t, err)
	require.True(t, ok)
	t.Cleanup(relOtherSchema)

	// Releasing the first lock immediately lets another caller acquire.
	winnerRelease()
	// Calling release a second time must be a safe no-op.
	winnerRelease()

	_, relNext, ok, err := acquirePSPReadLock(ctx, database, midA, pspA)
	require.NoError(t, err)
	require.True(t, ok, "releasing the first lock must immediately allow the next caller to acquire")
	relNext()
}

func TestPSPReadLockCrashReleasesDespiteStaleRunningRiverJob(t *testing.T) {
	rawPool, database, schema, logger := openPSPReadLockIntegrationDB(t)
	ctx := t.Context()

	// Apply real River schema into the disposable schema and insert a stale
	// running openrails.psp_reads job row (simulating a SIGKILLed pod).
	migrator, err := rivermigrate.New(riverpgxv5.New(rawPool), &rivermigrate.Config{Schema: schema, Logger: logger})
	require.NoError(t, err)
	_, err = migrator.Migrate(ctx, rivermigrate.DirectionUp, nil)
	require.NoError(t, err)

	mid := billing.MerchantID(uuid.New())
	psp := uuid.New()
	encodedArgs, err := json.Marshal(jobargs.PSPReadsArgs{MerchantID: mid.UUID(), PSPID: psp})
	require.NoError(t, err)
	_, err = rawPool.Exec(ctx,
		fmt.Sprintf(`INSERT INTO %s.river_job (kind, args, state, attempt, max_attempts, attempted_at, scheduled_at)
			VALUES ($1, $2::jsonb, 'running', 1, 25, now() - interval '2 minutes', now() - interval '2 minutes')`,
			pgx.Identifier{schema}.Sanitize()),
		jobargs.KindPSPReads, encodedArgs)
	require.NoError(t, err)

	// Worker 1 acquires the session advisory lock.
	_, conn1, release1, ok, err := acquirePSPReadLockConn(ctx, database, mid, psp)
	require.NoError(t, err)
	require.True(t, ok)
	t.Cleanup(release1)

	// While worker 1's session is alive, worker 2 cannot acquire.
	_, _, ok, err = acquirePSPReadLock(ctx, database, mid, psp)
	require.NoError(t, err)
	require.False(t, ok)

	// Crash simulation: abruptly close worker 1's underlying TCP socket without
	// calling pg_advisory_unlock or sending a graceful Terminate message.
	require.NoError(t, conn1.PgConn().Conn().Close())

	// Worker 2 must acquire the lock within milliseconds even though the stale
	// state='running' row remains in river_job.
	_, rel2 := acquirePSPReadLockUntil(t, ctx, database, mid, psp, 2*time.Second,
		"abrupt session drop must free the advisory lock immediately despite stale running river_job row")
	defer rel2()

	// Confirm the stale river_job row is still state='running'.
	var runningCount int
	err = rawPool.QueryRow(ctx,
		fmt.Sprintf(`SELECT count(*) FROM %s.river_job WHERE kind = $1 AND state = 'running'`, pgx.Identifier{schema}.Sanitize()),
		jobargs.KindPSPReads).Scan(&runningCount)
	require.NoError(t, err)
	require.Equal(t, 1, runningCount)
}

func TestPSPReadLockKeepaliveFencesWorkerOnSessionLoss(t *testing.T) {
	rawPool, database, _, _ := openPSPReadLockIntegrationDB(t)
	ctx := t.Context()

	prevInterval := pspReadLockKeepaliveInterval
	pspReadLockKeepaliveInterval = 25 * time.Millisecond
	t.Cleanup(func() { pspReadLockKeepaliveInterval = prevInterval })

	mid := billing.MerchantID(uuid.New())
	psp := uuid.New()

	workCtx, conn, release, ok, err := acquirePSPReadLockConn(ctx, database, mid, psp)
	require.NoError(t, err)
	require.True(t, ok)
	t.Cleanup(release)

	// Read backend PID from pg_locks for this exact advisory lock key rather
	// than touching conn concurrently with the keepalive goroutine.
	key := pspReadLockKey(database.DataPool().Schema(), mid.UUID(), psp)
	var backendPID int32
	require.NoError(t, rawPool.QueryRow(ctx,
		`SELECT pid FROM pg_locks
		 WHERE locktype = 'advisory' AND objsubid = 1 AND granted
		   AND ((classid::bigint << 32) | (objid::bigint & x'ffffffff'::bigint)) = $1::bigint`,
		key).Scan(&backendPID))

	// Wait through at least one healthy keepalive tick and verify workCtx stays live.
	time.Sleep(80 * time.Millisecond)
	require.NoError(t, workCtx.Err(), "healthy keepalive must keep workCtx live")

	// Terminate the lock session server-side (synchronous PG 14+ wait) and
	// verify the keepalive immediately cancels workCtx with errPSPReadLockLost.
	var terminated bool
	require.NoError(t, rawPool.QueryRow(ctx, "SELECT pg_terminate_backend($1, 5000)", backendPID).Scan(&terminated))
	require.True(t, terminated)

	select {
	case <-workCtx.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("terminating the lock session must cancel workCtx promptly")
	}
	require.ErrorIs(t, context.Cause(workCtx), errPSPReadLockLost)

	release()
	require.True(t, conn.IsClosed())
}

func TestPSPReadLockBrokenSessionReleaseDoesNotLeakLock(t *testing.T) {
	rawPool, database, _, _ := openPSPReadLockIntegrationDB(t)
	ctx := t.Context()

	mid := billing.MerchantID(uuid.New())
	psp := uuid.New()

	// Case 1: backend terminated server-side (synchronously) before release()
	// calls pg_advisory_unlock.
	_, conn1, release1, ok, err := acquirePSPReadLockConn(ctx, database, mid, psp)
	require.NoError(t, err)
	require.True(t, ok)

	key := pspReadLockKey(database.DataPool().Schema(), mid.UUID(), psp)
	var backendPID int32
	require.NoError(t, rawPool.QueryRow(ctx,
		`SELECT pid FROM pg_locks
		 WHERE locktype = 'advisory' AND objsubid = 1 AND granted
		   AND ((classid::bigint << 32) | (objid::bigint & x'ffffffff'::bigint)) = $1::bigint`,
		key).Scan(&backendPID))
	var terminated bool
	require.NoError(t, rawPool.QueryRow(ctx, "SELECT pg_terminate_backend($1, 5000)", backendPID).Scan(&terminated))
	require.True(t, terminated)

	// Calling release() on the terminated connection must fail unlock cleanly,
	// close the connection, and never panic or leak a lock.
	release1()
	require.True(t, conn1.IsClosed(), "broken lock session must be closed on release")

	// Case 2: underlying TCP socket closed client-side before release().
	_, conn2, release2, ok, err := acquirePSPReadLockConn(ctx, database, mid, psp)
	require.NoError(t, err)
	require.True(t, ok)
	require.NoError(t, conn2.PgConn().Conn().Close())

	release2()
	require.True(t, conn2.IsClosed(), "severed lock session must be closed on release")

	// Fresh acquisition succeeds immediately and the query pool remains healthy
	// with zero lingering advisory locks for this key.
	_, rel3 := acquirePSPReadLockUntil(t, ctx, database, mid, psp, 2*time.Second,
		"lock must be cleanly acquirable after broken-session releases")
	rel3()

	var one int
	require.NoError(t, rawPool.QueryRow(ctx, "SELECT 1").Scan(&one))
	require.Equal(t, 1, one)
}

func TestPSPHistoryLockConcurrencyAndIsolationFromReadLock(t *testing.T) {
	rawPool, database, schemaA, logger := openPSPReadLockIntegrationDB(t)
	ctx := t.Context()

	midA := billing.MerchantID(uuid.New())
	midB := billing.MerchantID(uuid.New())
	pspA := uuid.New()
	pspB := uuid.New()

	// Concurrent openrails.psp_history callers for the same (schema, merchant, psp)
	// serialize: exactly one acquires and the second returns acquired=false.
	var errs [2]error
	var acquired [2]bool
	var releases [2]func()
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range 2 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			_, rel, ok, err := acquirePSPHistoryLock(ctx, database, midA, pspA)
			errs[idx] = err
			acquired[idx] = ok
			releases[idx] = rel
		}(i)
	}
	close(start)
	wg.Wait()

	for i := range releases {
		if releases[i] != nil {
			t.Cleanup(releases[i])
		}
	}

	wins := 0
	var winnerRelease func()
	for i := range errs {
		require.NoError(t, errs[i])
		if acquired[i] {
			wins++
			winnerRelease = releases[i]
		}
	}
	require.Equal(t, 1, wins, "exactly one concurrent history worker must hold the lock")
	require.NotNil(t, winnerRelease)

	// A second PSPHistoryWorker.Work call while the lock is held snoozes cleanly.
	worker := &PSPHistoryWorker{Verifier: &reconcile.Verifier{DB: database, Log: logger}}
	workErr := worker.Work(ctx, &river.Job[reconcile.PSPHistoryArgs]{
		JobRow: &rivertype.JobRow{ID: 42, Kind: reconcile.KindPSPHistory},
		Args:   reconcile.PSPHistoryArgs{MerchantID: midA.UUID(), PSPID: pspA},
	})
	var snooze *rivertype.JobSnoozeError
	require.ErrorAs(t, workErr, &snooze)
	require.Equal(t, pspReadLockContentionSnooze, snooze.Duration)

	// Holding the history lock must NOT block acquirePSPReadLock for the same PSP.
	_, relRead, ok, err := acquirePSPReadLock(ctx, database, midA, pspA)
	require.NoError(t, err)
	require.True(t, ok, "psp_history lock must not block psp_reads / psp_catch_up for the same PSP")
	t.Cleanup(relRead)

	// Independent PSP, merchant, and schema each acquire independently.
	_, relOtherPSP, ok, err := acquirePSPHistoryLock(ctx, database, midA, pspB)
	require.NoError(t, err)
	require.True(t, ok)
	t.Cleanup(relOtherPSP)

	_, relOtherMerchant, ok, err := acquirePSPHistoryLock(ctx, database, midB, pspA)
	require.NoError(t, err)
	require.True(t, ok)
	t.Cleanup(relOtherMerchant)

	dbOtherSchema, err := db.NewWithPGXPool(logger, rawPool, schemaA+"_other")
	require.NoError(t, err)
	_, relOtherSchema, ok, err := acquirePSPHistoryLock(ctx, dbOtherSchema, midA, pspA)
	require.NoError(t, err)
	require.True(t, ok)
	t.Cleanup(relOtherSchema)

	// Releasing lets the next history worker acquire immediately.
	winnerRelease()
	_, relNext, ok, err := acquirePSPHistoryLock(ctx, database, midA, pspA)
	require.NoError(t, err)
	require.True(t, ok)
	relNext()
}

func TestPSPWorkersAdvisoryLockContentionSnooze(t *testing.T) {
	_, database, _, logger := openPSPReadLockIntegrationDB(t)
	ctx := t.Context()

	mid := billing.MerchantID(uuid.New())
	psp := uuid.New()

	t.Run("ccbill_history snoozes on history lock contention", func(t *testing.T) {
		_, release, ok, err := acquirePSPHistoryLock(ctx, database, mid, psp)
		require.NoError(t, err)
		require.True(t, ok)
		defer release()

		worker := &CCBillHistoryWorker{DB: database}
		workErr := worker.Work(ctx, &river.Job[reconcile.CCBillHistoryArgs]{
			JobRow: &rivertype.JobRow{ID: 101, Kind: reconcile.KindCCBillHistory},
			Args:   reconcile.CCBillHistoryArgs{MerchantID: mid.UUID(), PSPID: psp},
		})
		var snooze *rivertype.JobSnoozeError
		require.ErrorAs(t, workErr, &snooze)
		require.Equal(t, pspReadLockContentionSnooze, snooze.Duration)
	})

	t.Run("psp_transactions snoozes on transactions lock contention without blocking reads", func(t *testing.T) {
		_, release, ok, err := acquirePSPTransactionsLock(ctx, database, mid, psp)
		require.NoError(t, err)
		require.True(t, ok)
		defer release()

		worker := &PSPTransactionsWorker{Verifier: &reconcile.Verifier{DB: database, Log: logger}}
		workErr := worker.Work(ctx, &river.Job[reconcile.PSPTransactionsArgs]{
			JobRow: &rivertype.JobRow{ID: 102, Kind: reconcile.KindPSPTransactions},
			Args:   reconcile.PSPTransactionsArgs{MerchantID: mid.UUID(), PSPID: psp},
		})
		var snooze *rivertype.JobSnoozeError
		require.ErrorAs(t, workErr, &snooze)
		require.Equal(t, pspReadLockContentionSnooze, snooze.Duration)

		_, relRead, ok, err := acquirePSPReadLock(ctx, database, mid, psp)
		require.NoError(t, err)
		require.True(t, ok, "transactions lock must not block read lock for the same PSP")
		relRead()
	})

	t.Run("psp_vault_hydration snoozes on vault hydration lock contention without blocking reads", func(t *testing.T) {
		_, release, ok, err := acquirePSPVaultHydrationLock(ctx, database, mid, psp)
		require.NoError(t, err)
		require.True(t, ok)
		defer release()

		worker := &PSPVaultHydrationWorker{Verifier: &reconcile.Verifier{DB: database, Log: logger}}
		workErr := worker.Work(ctx, &river.Job[reconcile.PSPVaultHydrationArgs]{
			JobRow: &rivertype.JobRow{ID: 103, Kind: reconcile.KindPSPVaultHydration},
			Args:   reconcile.PSPVaultHydrationArgs{MerchantID: mid.UUID(), PSPID: psp},
		})
		var snooze *rivertype.JobSnoozeError
		require.ErrorAs(t, workErr, &snooze)
		require.Equal(t, pspReadLockContentionSnooze, snooze.Duration)

		_, relRead, ok, err := acquirePSPReadLock(ctx, database, mid, psp)
		require.NoError(t, err)
		require.True(t, ok, "vault hydration lock must not block read lock for the same PSP")
		relRead()
	})

	t.Run("psp_residual_sweep snoozes on residual sweep lock contention without blocking reads", func(t *testing.T) {
		_, release, ok, err := acquirePSPResidualSweepLock(ctx, database, mid, psp)
		require.NoError(t, err)
		require.True(t, ok)
		defer release()

		worker := &PSPResidualSweepWorker{Verifier: &reconcile.Verifier{DB: database, Log: logger}}
		workErr := worker.Work(ctx, &river.Job[reconcile.PSPResidualSweepArgs]{
			JobRow: &rivertype.JobRow{ID: 104, Kind: reconcile.KindPSPResidualSweep},
			Args:   reconcile.PSPResidualSweepArgs{MerchantID: mid.UUID(), PSPID: psp},
		})
		var snooze *rivertype.JobSnoozeError
		require.ErrorAs(t, workErr, &snooze)
		require.Equal(t, pspReadLockContentionSnooze, snooze.Duration)

		_, relRead, ok, err := acquirePSPReadLock(ctx, database, mid, psp)
		require.NoError(t, err)
		require.True(t, ok, "residual sweep lock must not block read lock for the same PSP")
		relRead()
	})
}
