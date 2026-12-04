package riverjobs

import (
	"context"
	"errors"

	"github.com/riverqueue/river"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/psphold"
	"github.com/open-rails/openrails/internal/rails"
	"github.com/open-rails/openrails/internal/reconcile"
)

// PSPHistoryWorker reads one PSP's transaction history back
// (reconcile.Verifier.ReadHistory) until it is read, a run at a time. A held
// PSP (psphold) parks it until its configuration changes.
type PSPHistoryWorker struct {
	WorkerDefaults[reconcile.PSPHistoryArgs]
	Verifier *reconcile.Verifier
	// Rails tells a held NMI PSP.
	Rails *rails.Registry
}

func (PSPHistoryWorker) Kind() string { return reconcile.KindPSPHistory }

func (w *PSPHistoryWorker) Work(ctx context.Context, job *river.Job[reconcile.PSPHistoryArgs]) error {
	if w.Verifier == nil {
		return river.JobCancel(errors.New("psp history: verifier not wired"))
	}
	mid, psp := billing.MerchantID(job.Args.MerchantID), job.Args.PSPID
	if checker, ok := rails.As[rails.WriteReadinessChecker](w.Rails, models.RailNMI); ok {
		var held *psphold.Held
		if err := w.Verifier.DB.RunInMerchantScope(ctx, mid, "psp history", func(ctx context.Context) error {
			_, err := checker.CheckArmed(ctx, rails.PSPTarget{MerchantID: mid, ID: psp, Rail: models.RailNMI})
			held, _ = psphold.As(err)
			return nil
		}); err != nil {
			return err
		}
		if held != nil {
			// The PSP's catch-up reports the hold; this sleeps until a
			// change of its configuration wakes it.
			return psphold.Sleep(ctx, job.JobRow)
		}
	}
	wait, err := w.Verifier.ReadHistory(ctx, mid, psp)
	if err != nil || wait == 0 {
		return err
	}
	return river.JobSnooze(wait)
}
