package riverjobs

import (
	"context"
	"errors"

	"github.com/riverqueue/river"

	"github.com/open-rails/openrails/billing"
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
	if job == nil {
		return river.JobCancel(errors.New("psp history: merchant_id and psp_id are required"))
	}
	mid, psp := billing.MerchantID(job.Args.MerchantID), job.Args.PSPID
	return runPSPJob(ctx, pspJobConfig{
		label:      "psp history",
		db:         w.Verifier.DB,
		log:        w.Verifier.Log,
		verifier:   w.Verifier,
		rails:      w.Rails,
		lock:       acquirePSPHistoryLock,
		merchantID: job.Args.MerchantID,
		pspID:      psp,
		jobRow:     job.JobRow,
		checkHeld:  true,
		onError:    pspReadsErrorOutcome,
	}, func(workCtx context.Context) error {
		wait, err := w.Verifier.ReadHistory(workCtx, mid, psp)
		if err != nil {
			return err
		}
		if wait == 0 {
			return nil
		}
		return river.JobSnooze(wait)
	})
}
