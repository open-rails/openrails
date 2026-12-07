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
}

func TestAcquirePSPReadLockNilDBReturnsError(t *testing.T) {
	workCtx, release, acquired, err := acquirePSPReadLock(t.Context(), nil, billing.MerchantID(uuid.New()), uuid.New())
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
}
