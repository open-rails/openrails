package riverjobs

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/jobargs"
	"github.com/open-rails/openrails/internal/rails"
	"github.com/open-rails/openrails/internal/reconcile"
)

const (
	residualSweepPartialRetryDelay = 30 * time.Second
	residualSweepNotReadySnooze    = 5 * time.Minute
)

// PSPResidualSweepWorker runs the Phase 3 post-history residual sweep for one
// PSP in bounded batches (reconcile.Verifier.StepResidualSweep), handing off
// its subscription-ID cursor to a continuation job until all candidates are
// processed. A held PSP (holds.PSPHeld) parks until its configuration changes.
type PSPResidualSweepWorker struct {
	WorkerDefaults[reconcile.PSPResidualSweepArgs]
	Verifier *reconcile.Verifier
	// Rails tells a held PSP across any rail implementing WriteReadinessChecker.
	Rails *rails.Registry
}

func (PSPResidualSweepWorker) Kind() string { return reconcile.KindPSPResidualSweep }

func (w *PSPResidualSweepWorker) Work(ctx context.Context, job *river.Job[reconcile.PSPResidualSweepArgs]) error {
	p := PagedContinuationWorker[reconcile.PSPResidualSweepArgs, reconcile.ResidualSweepResult]{
		Label:             "psp residual sweep",
		Unit:              "batches",
		CountLogKey:       "batches_read",
		MaxCount:          jobargs.MaxResidualSweepBatches,
		PartialRetryDelay: residualSweepPartialRetryDelay,
		Verifier:          w.Verifier,
		Rails:             w.Rails,
		Lock:              acquirePSPResidualSweepLock,
		Scope:             func(a reconcile.PSPResidualSweepArgs) (uuid.UUID, uuid.UUID) { return a.MerchantID, a.PSPID },
		Count:             func(a reconcile.PSPResidualSweepArgs) int { return a.BatchesRead },
		IsRoot:            func(a reconcile.PSPResidualSweepArgs) bool { return a.AfterID == uuid.Nil },
		Step: func(ctx context.Context, mid billing.MerchantID, psp uuid.UUID, a reconcile.PSPResidualSweepArgs) (reconcile.ResidualSweepResult, time.Duration, error) {
			return w.Verifier.StepResidualSweepPass(ctx, mid, psp, a.AfterID, a.IncompletePass, false)
		},
		HasProgress: func(a reconcile.PSPResidualSweepArgs, r reconcile.ResidualSweepResult) bool {
			return r.Batches > 0 && r.LastID != uuid.Nil && r.LastID != a.AfterID
		},
		HasMore: func(a reconcile.PSPResidualSweepArgs, r reconcile.ResidualSweepResult) bool {
			return r.HasMore && r.LastID != uuid.Nil && r.LastID != a.AfterID
		},
		Next: func(a reconcile.PSPResidualSweepArgs, r reconcile.ResidualSweepResult) (reconcile.PSPResidualSweepArgs, int) {
			nextBatches := a.BatchesRead + max(r.Batches, 1)
			a.AfterID = r.LastID
			a.BatchesRead = nextBatches
			a.IncompletePass = a.IncompletePass || r.ProbeErrors > 0 || r.SkippedGuard6 > 0
			return a, nextBatches
		},
		NotReadySnooze: func(r reconcile.ResidualSweepResult) time.Duration {
			if r.NotReady && r.NotReadyRetryable {
				return residualSweepNotReadySnooze
			}
			return 0
		},
	}
	return p.Work(ctx, job)
}
