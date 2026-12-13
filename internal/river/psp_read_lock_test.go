package riverjobs

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/jobargs"
	"github.com/open-rails/openrails/internal/reconcile"
)

func TestPSPReadLockKeyDeterministicAndScoped(t *testing.T) {
	midA := uuid.New()
	midB := uuid.New()
	pspA := uuid.New()
	pspB := uuid.New()

	keyA := pspReadLockKey("billing", midA, pspA)
	require.Equal(t, keyA, pspReadLockKey("billing", midA, pspA), "same inputs must hash identically")
	require.NotEqual(t, keyA, pspReadLockKey("tenant_billing", midA, pspA), "different schemas must not collide")
	require.NotEqual(t, keyA, pspReadLockKey("billing", midB, pspA), "different merchants must not collide")
	require.NotEqual(t, keyA, pspReadLockKey("billing", midA, pspB), "different PSPs must not collide")
	require.Equal(t, time.Second, pspReadLockContentionSnooze, "contention snooze must remain 1s")
	require.Equal(t, 10*time.Second, pspReadLockKeepaliveInterval, "keepalive interval must be 10s")

	histA := pspHistoryLockKey("billing", midA, pspA)
	require.Equal(t, histA, pspHistoryLockKey("billing", midA, pspA), "same history lock inputs must hash identically")
	require.NotEqual(t, histA, keyA, "history and read locks for the same PSP must use distinct keys")
	require.NotEqual(t, histA, pspHistoryLockKey("tenant_billing", midA, pspA), "different schemas must not collide")
	require.NotEqual(t, histA, pspHistoryLockKey("billing", midB, pspA), "different merchants must not collide")
	require.NotEqual(t, histA, pspHistoryLockKey("billing", midA, pspB), "different PSPs must not collide")

	txnA := pspTransactionsLockKey("billing", midA, pspA)
	vaultA := pspVaultHydrationLockKey("billing", midA, pspA)
	sweepA := pspResidualSweepLockKey("billing", midA, pspA)
	allKeys := []int64{keyA, histA, txnA, vaultA, sweepA}
	seen := make(map[int64]bool, len(allKeys))
	for _, k := range allKeys {
		require.False(t, seen[k], "distinct worker families for the same PSP must have distinct advisory lock keys")
		seen[k] = true
	}
	require.NotEqual(t, txnA, pspTransactionsLockKey("billing", midA, pspB))
	require.NotEqual(t, vaultA, pspVaultHydrationLockKey("billing", midA, pspB))
	require.NotEqual(t, sweepA, pspResidualSweepLockKey("billing", midA, pspB))
}

func TestAcquirePSPReadLockNilDBReturnsError(t *testing.T) {
	workCtx, release, acquired, err := acquirePSPReadLock(t.Context(), nil, billing.MerchantID(uuid.New()), uuid.New())
	require.Error(t, err)
	require.False(t, acquired)
	require.Nil(t, workCtx)
	require.Nil(t, release)

	workCtx, release, acquired, err = acquirePSPHistoryLock(t.Context(), nil, billing.MerchantID(uuid.New()), uuid.New())
	require.Error(t, err)
	require.False(t, acquired)
	require.Nil(t, workCtx)
	require.Nil(t, release)
}

func TestPSPWorkersFailClosedWhenLockCheckFails(t *testing.T) {
	mid := uuid.New()
	psp := uuid.New()

	t.Run("psp_reads snoozes on lock error", func(t *testing.T) {
		worker := &PSPReadsWorker{Verifier: &reconcile.Verifier{}}
		err := worker.Work(t.Context(), &river.Job[jobargs.PSPReadsArgs]{
			JobRow: &rivertype.JobRow{ID: 1, Kind: jobargs.KindPSPReads},
			Args:   jobargs.PSPReadsArgs{MerchantID: mid, PSPID: psp},
		})
		var snooze *rivertype.JobSnoozeError
		require.ErrorAs(t, err, &snooze)
		require.Equal(t, pspReadLockErrorSnooze, snooze.Duration)
	})

	t.Run("psp_reads returns context error when canceled", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		worker := &PSPReadsWorker{Verifier: &reconcile.Verifier{}}
		err := worker.Work(ctx, &river.Job[jobargs.PSPReadsArgs]{
			JobRow: &rivertype.JobRow{ID: 2, Kind: jobargs.KindPSPReads},
			Args:   jobargs.PSPReadsArgs{MerchantID: mid, PSPID: psp},
		})
		require.ErrorIs(t, err, context.Canceled)
	})

	t.Run("psp_catch_up snoozes on lock error", func(t *testing.T) {
		worker := &PSPCatchUpWorker{Verifier: &reconcile.Verifier{}}
		err := worker.Work(t.Context(), &river.Job[reconcile.CatchUpArgs]{
			JobRow: &rivertype.JobRow{ID: 3, Kind: reconcile.KindPSPCatchUp},
			Args:   reconcile.CatchUpArgs{MerchantID: mid, PSPID: psp},
		})
		var snooze *rivertype.JobSnoozeError
		require.ErrorAs(t, err, &snooze)
		require.Equal(t, pspReadLockErrorSnooze, snooze.Duration)
	})

	t.Run("psp_catch_up returns context error when canceled", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		worker := &PSPCatchUpWorker{Verifier: &reconcile.Verifier{}}
		err := worker.Work(ctx, &river.Job[reconcile.CatchUpArgs]{
			JobRow: &rivertype.JobRow{ID: 4, Kind: reconcile.KindPSPCatchUp},
			Args:   reconcile.CatchUpArgs{MerchantID: mid, PSPID: psp},
		})
		require.ErrorIs(t, err, context.Canceled)
	})

	t.Run("psp_history snoozes on lock error", func(t *testing.T) {
		worker := &PSPHistoryWorker{Verifier: &reconcile.Verifier{}}
		err := worker.Work(t.Context(), &river.Job[reconcile.PSPHistoryArgs]{
			JobRow: &rivertype.JobRow{ID: 5, Kind: reconcile.KindPSPHistory},
			Args:   reconcile.PSPHistoryArgs{MerchantID: mid, PSPID: psp},
		})
		var snooze *rivertype.JobSnoozeError
		require.ErrorAs(t, err, &snooze)
		require.Equal(t, pspReadLockErrorSnooze, snooze.Duration)
	})

	t.Run("psp_history returns context error when canceled", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		worker := &PSPHistoryWorker{Verifier: &reconcile.Verifier{}}
		err := worker.Work(ctx, &river.Job[reconcile.PSPHistoryArgs]{
			JobRow: &rivertype.JobRow{ID: 6, Kind: reconcile.KindPSPHistory},
			Args:   reconcile.PSPHistoryArgs{MerchantID: mid, PSPID: psp},
		})
		require.ErrorIs(t, err, context.Canceled)
	})

	t.Run("ccbill_history snoozes on lock error", func(t *testing.T) {
		worker := &CCBillHistoryWorker{DB: &db.DB{}}
		err := worker.Work(t.Context(), &river.Job[reconcile.CCBillHistoryArgs]{
			JobRow: &rivertype.JobRow{ID: 7, Kind: reconcile.KindCCBillHistory},
			Args:   reconcile.CCBillHistoryArgs{MerchantID: mid, PSPID: psp},
		})
		var snooze *rivertype.JobSnoozeError
		require.ErrorAs(t, err, &snooze)
		require.Equal(t, pspReadLockErrorSnooze, snooze.Duration)
	})

	t.Run("psp_transactions snoozes on lock error", func(t *testing.T) {
		worker := &PSPTransactionsWorker{Verifier: &reconcile.Verifier{}}
		err := worker.Work(t.Context(), &river.Job[reconcile.PSPTransactionsArgs]{
			JobRow: &rivertype.JobRow{ID: 8, Kind: reconcile.KindPSPTransactions},
			Args:   reconcile.PSPTransactionsArgs{MerchantID: mid, PSPID: psp},
		})
		var snooze *rivertype.JobSnoozeError
		require.ErrorAs(t, err, &snooze)
		require.Equal(t, pspReadLockErrorSnooze, snooze.Duration)
	})

	t.Run("psp_vault_hydration snoozes on lock error", func(t *testing.T) {
		worker := &PSPVaultHydrationWorker{Verifier: &reconcile.Verifier{}}
		err := worker.Work(t.Context(), &river.Job[reconcile.PSPVaultHydrationArgs]{
			JobRow: &rivertype.JobRow{ID: 9, Kind: reconcile.KindPSPVaultHydration},
			Args:   reconcile.PSPVaultHydrationArgs{MerchantID: mid, PSPID: psp},
		})
		var snooze *rivertype.JobSnoozeError
		require.ErrorAs(t, err, &snooze)
		require.Equal(t, pspReadLockErrorSnooze, snooze.Duration)
	})

	t.Run("psp_residual_sweep snoozes on lock error", func(t *testing.T) {
		worker := &PSPResidualSweepWorker{Verifier: &reconcile.Verifier{}}
		err := worker.Work(t.Context(), &river.Job[reconcile.PSPResidualSweepArgs]{
			JobRow: &rivertype.JobRow{ID: 10, Kind: reconcile.KindPSPResidualSweep},
			Args:   reconcile.PSPResidualSweepArgs{MerchantID: mid, PSPID: psp},
		})
		var snooze *rivertype.JobSnoozeError
		require.ErrorAs(t, err, &snooze)
		require.Equal(t, pspReadLockErrorSnooze, snooze.Duration)
	})
}
