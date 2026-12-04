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
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/holds"
	"github.com/open-rails/openrails/internal/jobargs"
	"github.com/open-rails/openrails/internal/psphold"
	"github.com/open-rails/openrails/internal/rails"
	"github.com/open-rails/openrails/internal/reconcile"
)

// PSPReadsWorker reads one PSP's due psp_reads rows in its rail's batches
// (reconcile.Verifier.ReadQueued) and sleeps until its next row is due. A
// held PSP's (psphold) rows wait on its credentials and the job ends: the
// cause's release wakes it.
type PSPReadsWorker struct {
	WorkerDefaults[jobargs.PSPReadsArgs]
	Verifier *reconcile.Verifier
	// Rails tells a held NMI PSP.
	Rails *rails.Registry
}

func (PSPReadsWorker) Kind() string { return jobargs.KindPSPReads }

func (w *PSPReadsWorker) Work(ctx context.Context, job *river.Job[jobargs.PSPReadsArgs]) error {
	if w.Verifier == nil {
		return river.JobCancel(errors.New("psp reads: verifier not wired"))
	}
	mid, psp := billing.MerchantID(job.Args.MerchantID), job.Args.PSPID
	if readingPSP(ctx, job.JobRow, jobargs.KindPSPReads, reconcile.KindPSPCatchUp) {
		// One run reads a PSP at a time: a run that began while another run
		// of the job, or the PSP's catch-up, was reading waits, whichever
		// job was queued first.
		return river.JobSnooze(time.Second)
	}
	// A run queued Again, its reads done, leaves the PSP's waiting job
	// to sleep for it: one job per PSP waits.
	sleep := func(wait time.Duration) error {
		if job.Args.Again && pspJobs(ctx, job.JobRow, rivertype.JobStateAvailable, rivertype.JobStatePending,
			rivertype.JobStateRetryable, rivertype.JobStateScheduled) {
			return nil
		}
		return river.JobSnooze(wait)
	}
	if checker, ok := rails.As[rails.WriteReadinessChecker](w.Rails, models.RailNMI); ok {
		var held *psphold.Held
		if err := w.Verifier.DB.RunInMerchantScope(ctx, mid, "psp reads", func(ctx context.Context) error {
			_, err := checker.CheckArmed(ctx, rails.PSPTarget{MerchantID: mid, ID: psp, Rail: models.RailNMI})
			held, _ = psphold.As(err)
			return nil
		}); err != nil {
			return err
		}
		if held != nil {
			psphold.Note(ctx, w.Verifier.Log, held)
			return w.Verifier.BlockReads(ctx, holds.PSPCredentials(mid.UUID(), psp, held.Error()))
		}
	}
	wait, err := w.Verifier.ReadQueued(ctx, mid, psp)
	if err != nil || wait == nil {
		return err
	}
	return sleep(*wait)
}

// pspJobs reports another job of job's kind for its merchant and PSP in
// states; one it cannot list is none.
func pspJobs(ctx context.Context, job *rivertype.JobRow, states ...rivertype.JobState) bool {
	found, err := pspJobOf(ctx, job, []string{job.Kind}, "args->>'merchant_id' = @merchant_id AND args->>'psp_id' = @psp_id AND id <> @id", nil, states...)
	return found && err == nil
}

// readingPSP reports a running job of kinds for job's PSP whose run began
// before job's: the later run waits, so a PSP's rows are never read twice at
// once. The run that began first reads, not the job queued first. It fails
// closed: a run that cannot tell waits.
func readingPSP(ctx context.Context, job *rivertype.JobRow, kinds ...string) bool {
	if job.AttemptedAt == nil {
		return true
	}
	where := "args->>'merchant_id' = @merchant_id AND args->>'psp_id' = @psp_id AND (attempted_at < @attempted_at OR (attempted_at = @attempted_at AND id < @id))"
	found, err := pspJobOf(ctx, job, kinds, where, river.NamedArgs{"attempted_at": *job.AttemptedAt}, rivertype.JobStateRunning)
	return found || err != nil
}

// pspJobOf reports a job of kinds for job's merchant and PSP in states that
// where (with job's merchant_id, psp_id and id, and extra) selects.
func pspJobOf(ctx context.Context, job *rivertype.JobRow, kinds []string, where string, extra river.NamedArgs, states ...rivertype.JobState) (bool, error) {
	client, err := river.ClientFromContextSafely[pgx.Tx](ctx)
	if err != nil {
		return false, err
	}
	var args struct {
		MerchantID string `json:"merchant_id"`
		PSPID      string `json:"psp_id"`
	}
	if err := json.Unmarshal(job.EncodedArgs, &args); err != nil {
		return false, err
	}
	named := river.NamedArgs{"merchant_id": args.MerchantID, "psp_id": args.PSPID, "id": job.ID}
	maps.Copy(named, extra)
	found, err := client.JobList(ctx, river.NewJobListParams().Kinds(kinds...).States(states...).Where(where, named).First(1))
	if err != nil {
		return false, err
	}
	return len(found.Jobs) > 0, nil
}
