package riverjobs

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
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
	if pspJobs(ctx, job.JobRow, true, rivertype.JobStateRunning) || readingPSP(ctx, job.JobRow, reconcile.KindPSPCatchUp) {
		// One run reads a PSP at a time: a later one (Again), or one the
		// PSP's catch-up is reading beside, waits.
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
	where := "args->>'merchant_id' = @merchant_id AND args->>'psp_id' = @psp_id AND id <> @id"
	if earlier {
		where = "args->>'merchant_id' = @merchant_id AND args->>'psp_id' = @psp_id AND id < @id"
	}
	return pspJobOf(ctx, job, job.Kind, where, nil, states...)
}

// readingPSP reports a running job of kind, the PSP's other reader, that
// began before job: the later of the two waits, so a PSP's rows are never
// read twice at once.
func readingPSP(ctx context.Context, job *rivertype.JobRow, kind string) bool {
	if job.AttemptedAt == nil {
		return false
	}
	where := "args->>'merchant_id' = @merchant_id AND args->>'psp_id' = @psp_id AND (attempted_at < @attempted_at OR (attempted_at = @attempted_at AND id < @id))"
	return pspJobOf(ctx, job, kind, where, river.NamedArgs{"attempted_at": *job.AttemptedAt}, rivertype.JobStateRunning)
}

// pspJobOf reports a job of kind for job's merchant and PSP in states that
// where (with job's merchant_id, psp_id and id, and extra) selects.
func pspJobOf(ctx context.Context, job *rivertype.JobRow, kind, where string, extra river.NamedArgs, states ...rivertype.JobState) bool {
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
	named := river.NamedArgs{"merchant_id": args.MerchantID, "psp_id": args.PSPID, "id": job.ID}
	maps.Copy(named, extra)
	found, err := client.JobList(ctx, river.NewJobListParams().Kinds(kind).States(states...).Where(where, named).First(1))
	return err == nil && len(found.Jobs) > 0
}
