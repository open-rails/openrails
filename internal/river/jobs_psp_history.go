package riverjobs

import (
	"context"
	"errors"

	"github.com/riverqueue/river"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/psphold"
	"github.com/open-rails/openrails/internal/railresolve"
	"github.com/open-rails/openrails/internal/reconcile"
)

// PSPHistoryWorker reads one PSP's transaction history back
// (reconcile.Verifier.ReadHistory) until it is read, a run at a time. A held
// PSP (psphold) parks it until its configuration changes.
type PSPHistoryWorker struct {
	WorkerDefaults[reconcile.PSPHistoryArgs]
	Verifier *reconcile.Verifier
	// NMIResolver tells a held NMI PSP.
	NMIResolver railresolve.NMIClientResolver
}

func (PSPHistoryWorker) Kind() string { return reconcile.KindPSPHistory }

func (w *PSPHistoryWorker) Work(ctx context.Context, job *river.Job[reconcile.PSPHistoryArgs]) error {
	if w.Verifier == nil {
		return river.JobCancel(errors.New("psp history: verifier not wired"))
	}
	mid, psp := billing.MerchantID(job.Args.MerchantID), job.Args.PSPID
	if w.NMIResolver != nil {
		var held *psphold.Held
		if err := w.Verifier.DB.RunInMerchantScope(ctx, mid, "psp history", func(ctx context.Context) error {
			_, _, err := w.NMIResolver.ResolveNMIClient(ctx, mid.UUID(), &psp)
			held, _ = psphold.As(err)
			return nil
		}); err != nil {
			return err
		}
		if held != nil {
			// The PSP's catch-up reports the hold; this sleeps until a
			// change of its configuration wakes it.
			return river.JobSnooze(psphold.Recheck)
		}
	}
	wait, err := w.Verifier.ReadHistory(ctx, mid, psp)
	if err != nil || wait == 0 {
		return err
	}
	return river.JobSnooze(wait)
}
