package riverjobs

import (
	"context"
	"errors"

	"github.com/google/uuid"
	"github.com/riverqueue/river"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/holds"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/rails"
	"github.com/open-rails/openrails/internal/reconcile"
)

// PSPHistoryWorker reads one PSP's transaction history back
// (reconcile.Verifier.ReadHistory) until it is read, a run at a time. A held
// PSP (holds.PSPHeld) parks it until its configuration changes.
type PSPHistoryWorker struct {
	WorkerDefaults[reconcile.PSPHistoryArgs]
	Verifier *reconcile.Verifier
	// Rails tells a held PSP across any rail implementing WriteReadinessChecker.
	Rails *rails.Registry
}

func (PSPHistoryWorker) Kind() string { return reconcile.KindPSPHistory }

func (w *PSPHistoryWorker) Work(ctx context.Context, job *river.Job[reconcile.PSPHistoryArgs]) error {
	if w.Verifier == nil {
		return river.JobCancel(errors.New("psp history: verifier not wired"))
	}
	if job == nil || job.Args.MerchantID == uuid.Nil || job.Args.PSPID == uuid.Nil {
		return river.JobCancel(errors.New("psp history: merchant_id and psp_id are required"))
	}
	mid, psp := billing.MerchantID(job.Args.MerchantID), job.Args.PSPID
	workCtx, release, acquired, err := acquirePSPHistoryLock(ctx, w.Verifier.DB, mid, psp)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		logx.Or(w.Verifier.Log).WarnContext(ctx, "psp history: lock check failed; snoozing",
			"merchant_id", mid.UUID(), "psp_id", psp, logx.Err(err))
		return river.JobSnooze(pspReadLockErrorSnooze)
	}
	if !acquired {
		// One live history worker runs per PSP at a time: another worker
		// currently holds this PSP's history advisory lock.
		return river.JobSnooze(pspReadLockContentionSnooze)
	}
	defer release()
	held, err := pspCredentialsHeld(workCtx, w.Verifier, w.Rails, mid, psp, "psp history")
	if err != nil {
		if cause := context.Cause(workCtx); errors.Is(cause, errPSPReadLockLost) {
			logx.Or(w.Verifier.Log).WarnContext(ctx, "psp history: advisory lock session lost; aborting run",
				"merchant_id", mid.UUID(), "psp_id", psp, logx.Err(cause))
			return cause
		}
		return err
	}
	if held != nil {
		// The PSP's catch-up reports the hold; this sleeps until a
		// change of its configuration wakes it.
		return holds.SleepPSPHeld(workCtx, job.JobRow)
	}
	wait, err := w.Verifier.ReadHistory(workCtx, mid, psp)
	if err != nil {
		if cause := context.Cause(workCtx); errors.Is(cause, errPSPReadLockLost) {
			logx.Or(w.Verifier.Log).WarnContext(ctx, "psp history: advisory lock session lost; aborting run",
				"merchant_id", mid.UUID(), "psp_id", psp, logx.Err(cause))
			return cause
		}
		if reconcile.IsCredentialsRefused(err) {
			return river.JobCancel(err)
		}
		return err
	}
	if wait == 0 {
		return nil
	}
	return river.JobSnooze(wait)
}
