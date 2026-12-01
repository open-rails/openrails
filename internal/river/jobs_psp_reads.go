package riverjobs

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"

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
	if pspJobs(ctx, job.JobRow, true, rivertype.JobStateRunning) {
		// One run reads a PSP at a time: a later one (Again) waits.
		return river.JobSnooze(time.Second)
	}
	// A run queued Again, its reads done, leaves the PSP's waiting job
	// to sleep for it: one job per PSP waits.
	sleep := func(wait time.Duration) error {
		if job.Args.Again && pspJobs(ctx, job.JobRow, false, rivertype.JobStateAvailable, rivertype.JobStatePending,
			rivertype.JobStateRetryable, rivertype.JobStateScheduled) {
			return nil
		}
		return river.JobSnooze(wait)
	}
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
			if job.Args.Again {
				return sleep(psphold.Recheck)
			}
			return psphold.Sleep(ctx, job.JobRow)
		}
	}
	wait, err := w.Verifier.ReadQueued(ctx, mid, psp)
	if err != nil || wait == nil {
		return err
	}
	return sleep(*wait)
}

// pspJobs reports another job of job's kind for its merchant and PSP in
// states: only an earlier one when earlier.
func pspJobs(ctx context.Context, job *rivertype.JobRow, earlier bool, states ...rivertype.JobState) bool {
	client, err := river.ClientFromContextSafely[pgx.Tx](ctx)
	if err != nil {
		return false
	}
	var args struct {
		MerchantID string `json:"merchant_id"`
		PSPID      string `json:"psp_id"`
	}
	if json.Unmarshal(job.EncodedArgs, &args) != nil {
		return false
	}
	where := "args->>'merchant_id' = @merchant_id AND args->>'psp_id' = @psp_id AND id <> @id"
	if earlier {
		where = "args->>'merchant_id' = @merchant_id AND args->>'psp_id' = @psp_id AND id < @id"
	}
	found, err := client.JobList(ctx, river.NewJobListParams().Kinds(job.Kind).States(states...).
		Where(where, river.NamedArgs{"merchant_id": args.MerchantID, "psp_id": args.PSPID, "id": job.ID}).First(1))
	return err == nil && len(found.Jobs) > 0
}
