package riverjobs

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/holds"
	"github.com/open-rails/openrails/internal/jobargs"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/rails"
	"github.com/open-rails/openrails/internal/reconcile"
	"github.com/open-rails/openrails/internal/shared/timeutil"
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
	if w.Verifier == nil {
		return river.JobCancel(errors.New("psp residual sweep: verifier not wired"))
	}
	if job == nil || job.Args.MerchantID == uuid.Nil || job.Args.PSPID == uuid.Nil {
		return river.JobCancel(errors.New("psp residual sweep: merchant_id and psp_id are required"))
	}
	if job.Args.BatchesRead >= jobargs.MaxResidualSweepBatches {
		logx.Or(w.Verifier.Log).WarnContext(ctx, "psp residual sweep: exceeded cumulative batch ceiling; canceling job",
			"merchant_id", job.Args.MerchantID, "psp_id", job.Args.PSPID, "batches_read", job.Args.BatchesRead)
		return river.JobCancel(fmt.Errorf("psp residual sweep: exceeded %d batches across continuations", jobargs.MaxResidualSweepBatches))
	}
	mid, psp := billing.MerchantID(job.Args.MerchantID), job.Args.PSPID
	workCtx, release, acquired, err := acquirePSPResidualSweepLock(ctx, w.Verifier.DB, mid, psp)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		logx.Or(w.Verifier.Log).WarnContext(ctx, "psp residual sweep: lock check failed; snoozing",
			"merchant_id", mid.UUID(), "psp_id", psp, logx.Err(err))
		return river.JobSnooze(pspReadLockErrorSnooze)
	}
	if !acquired {
		// One live residual sweep worker runs per PSP at a time: another worker
		// currently holds this PSP's residual sweep advisory lock.
		return river.JobSnooze(pspReadLockContentionSnooze)
	}
	defer release()
	// Guard against a duplicate root sweep starting when a continuation pass is
	// already queued or scheduled for the same (merchant_id, psp_id). Active
	// runs are serialized by the per-PSP advisory lock above, so JobStateRunning
	// is intentionally omitted to avoid mutual cancellation and stale-row wedges.
	if job.Args.AfterID == uuid.Nil && job.JobRow != nil && pspJobs(workCtx, job.JobRow,
		rivertype.JobStateAvailable, rivertype.JobStatePending,
		rivertype.JobStateRetryable, rivertype.JobStateScheduled) {
		return nil
	}
	held, err := pspCredentialsHeld(workCtx, w.Verifier, w.Rails, mid, psp, "psp residual sweep")
	if err != nil {
		if cause := context.Cause(workCtx); errors.Is(cause, errPSPReadLockLost) {
			logx.Or(w.Verifier.Log).WarnContext(ctx, "psp residual sweep: advisory lock session lost; aborting run",
				"merchant_id", mid.UUID(), "psp_id", psp, logx.Err(cause))
			return cause
		}
		return err
	}
	if held != nil {
		return holds.SleepPSPHeld(workCtx, job.JobRow)
	}
	res, wait, err := w.Verifier.StepResidualSweepPass(workCtx, mid, psp, job.Args.AfterID, job.Args.IncompletePass, false)
	nextIncomplete := job.Args.IncompletePass || res.ProbeErrors > 0 || res.SkippedGuard6 > 0
	if err != nil {
		if cause := context.Cause(workCtx); errors.Is(cause, errPSPReadLockLost) {
			logx.Or(w.Verifier.Log).WarnContext(ctx, "psp residual sweep: advisory lock session lost; aborting run",
				"merchant_id", mid.UUID(), "psp_id", psp, logx.Err(cause))
			return cause
		}
		if reconcile.IsCredentialsRefused(err) {
			return river.JobCancel(err)
		}
		if res.Batches > 0 && res.LastID != uuid.Nil && res.LastID != job.Args.AfterID {
			return w.scheduleContinuation(workCtx, job.Args, res, nextIncomplete, timeutil.FirstClock(w.Verifier.Clock).Now().Add(residualSweepPartialRetryDelay), err)
		}
		return err
	}
	if res.NotReady && res.NotReadyRetryable {
		return river.JobSnooze(residualSweepNotReadySnooze)
	}
	if wait > 0 {
		if res.Batches > 0 && res.LastID != uuid.Nil && res.LastID != job.Args.AfterID {
			return w.scheduleContinuation(workCtx, job.Args, res, nextIncomplete, timeutil.FirstClock(w.Verifier.Clock).Now().Add(wait), nil)
		}
		return river.JobSnooze(wait)
	}
	if res.HasMore && res.LastID != uuid.Nil && res.LastID != job.Args.AfterID {
		nextBatches := job.Args.BatchesRead + max(res.Batches, 1)
		if nextBatches >= jobargs.MaxResidualSweepBatches {
			logx.Or(w.Verifier.Log).WarnContext(ctx, "psp residual sweep: exceeded cumulative batch ceiling; refusing continuation",
				"merchant_id", job.Args.MerchantID, "psp_id", job.Args.PSPID, "batches_read", nextBatches)
			return river.JobCancel(fmt.Errorf("psp residual sweep: exceeded %d batches across continuations", jobargs.MaxResidualSweepBatches))
		}
		next := job.Args
		next.AfterID = res.LastID
		next.BatchesRead = nextBatches
		next.IncompletePass = nextIncomplete
		return continuePass(workCtx, next)
	}
	return nil
}

func (w *PSPResidualSweepWorker) scheduleContinuation(ctx context.Context, prev reconcile.PSPResidualSweepArgs, res reconcile.ResidualSweepResult, incompletePass bool, at time.Time, fallbackErr error) error {
	nextBatches := prev.BatchesRead + max(res.Batches, 1)
	if nextBatches >= jobargs.MaxResidualSweepBatches {
		logx.Or(w.Verifier.Log).WarnContext(ctx, "psp residual sweep: exceeded cumulative batch ceiling during partial handoff; canceling job",
			"merchant_id", prev.MerchantID, "psp_id", prev.PSPID, "batches_read", nextBatches)
		return river.JobCancel(fmt.Errorf("psp residual sweep: exceeded %d batches across continuations", jobargs.MaxResidualSweepBatches))
	}
	client, err := river.ClientFromContextSafely[pgx.Tx](ctx)
	if err != nil {
		if fallbackErr != nil {
			return fallbackErr
		}
		return river.JobSnooze(max(at.Sub(timeutil.FirstClock(w.Verifier.Clock).Now()), time.Second))
	}
	next := prev
	next.AfterID = res.LastID
	next.BatchesRead = nextBatches
	next.IncompletePass = incompletePass
	opts := next.InsertOpts()
	opts.ScheduledAt = at
	if _, err := client.Insert(ctx, next, &opts); err != nil {
		return fmt.Errorf("continue %s: %w", next.Kind(), err)
	}
	return nil
}
