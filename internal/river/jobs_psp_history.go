package riverjobs

import (
	"context"
	"errors"

	"github.com/google/uuid"
	"github.com/riverqueue/river"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/holds"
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
	held, err := pspCredentialsHeld(ctx, w.Verifier, w.Rails, mid, psp, "psp history")
	if err != nil {
		return err
	}
	if held != nil {
		// The PSP's catch-up reports the hold; this sleeps until a
		// change of its configuration wakes it.
		return holds.SleepPSPHeld(ctx, job.JobRow)
	}
	wait, err := w.Verifier.ReadHistory(ctx, mid, psp)
	if err != nil {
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
