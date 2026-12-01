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

// PSPReadsWorker reads one PSP's due psp_reads rows in its rail's batches
// (reconcile.Verifier.ReadQueued) and sleeps until its next row is due. A
// held PSP (psphold) parks it a day; a change of the PSP's configuration
// wakes it.
type PSPReadsWorker struct {
	WorkerDefaults[reconcile.PSPReadsArgs]
	Verifier *reconcile.Verifier
	// NMIResolver tells a held NMI PSP.
	NMIResolver railresolve.NMIClientResolver
}

func (PSPReadsWorker) Kind() string { return reconcile.KindPSPReads }

func (w *PSPReadsWorker) Work(ctx context.Context, job *river.Job[reconcile.PSPReadsArgs]) error {
	if w.Verifier == nil {
		return river.JobCancel(errors.New("psp reads: verifier not wired"))
	}
	mid, psp := billing.MerchantID(job.Args.MerchantID), job.Args.PSPID
	if w.NMIResolver != nil {
		var held *psphold.Held
		if err := w.Verifier.DB.RunInMerchantScope(ctx, mid, "psp reads", func(ctx context.Context) error {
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
	wait, err := w.Verifier.ReadQueued(ctx, mid, psp)
	if err != nil || wait == nil {
		return err
	}
	return river.JobSnooze(*wait)
}
