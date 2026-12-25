package riverjobs

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/holds"
	"github.com/open-rails/openrails/internal/jobargs"
	"github.com/open-rails/openrails/internal/rails"
	"github.com/open-rails/openrails/internal/reconcile"
)

// PSPReadsWorker reads one PSP's due psp_reads rows in its rail's batches
// (reconcile.Verifier.ReadQueued) and sleeps until its next row is due. A
// held PSP's (holds.PSPHeld) rows wait on its credentials and the job ends: the
// cause's release wakes it.
type PSPReadsWorker struct {
	WorkerDefaults[jobargs.PSPReadsArgs]
	Verifier *reconcile.Verifier
	// Rails tells a held PSP across any rail implementing WriteReadinessChecker.
	Rails *rails.Registry
}

func (PSPReadsWorker) Kind() string { return jobargs.KindPSPReads }

func (w *PSPReadsWorker) Work(ctx context.Context, job *river.Job[jobargs.PSPReadsArgs]) error {
	if w.Verifier == nil {
		return river.JobCancel(errors.New("psp reads: verifier not wired"))
	}
	if job == nil {
		return river.JobCancel(errors.New("psp reads: merchant_id and psp_id are required"))
	}
	mid, psp := billing.MerchantID(job.Args.MerchantID), job.Args.PSPID
	return runPSPJob(ctx, pspJobConfig{
		label:      "psp reads",
		db:         w.Verifier.DB,
		log:        w.Verifier.Log,
		verifier:   w.Verifier,
		rails:      w.Rails,
		lock:       acquirePSPReadLock,
		merchantID: job.Args.MerchantID,
		pspID:      psp,
		jobRow:     job.JobRow,
		checkHeld:  true,
		onHeld: func(workCtx context.Context, held *holds.PSPHeld) error {
			holds.NotePSPHeld(workCtx, w.Verifier.Log, held)
			return w.Verifier.BlockReads(workCtx, holds.PSPCredentials(mid.UUID(), psp, held.Error()))
		},
		onError: pspReadsErrorOutcome,
	}, func(workCtx context.Context) error {
		wait, err := w.Verifier.ReadQueued(workCtx, mid, psp)
		if err != nil {
			return err
		}
		if wait == nil {
			return nil
		}
		// A follow-up run, its reads done, leaves the PSP's waiting job
		// to sleep for it: one job per PSP waits.
		if job.Args.After != 0 && pspJobs(workCtx, job.JobRow, rivertype.JobStateAvailable, rivertype.JobStatePending,
			rivertype.JobStateRetryable, rivertype.JobStateScheduled) {
			return nil
		}
		return river.JobSnooze(*wait)
	})
}

func pspReadsErrorOutcome(err error) error {
	if reconcile.IsCredentialsRefused(err) {
		return river.JobCancel(err)
	}
	return err
}

// pspCredentialsHeld checks whether psp is held for missing credentials across
// any rail implementing rails.WriteReadinessChecker (NMI, Stripe, CCBill, etc.).
func pspCredentialsHeld(ctx context.Context, v *reconcile.Verifier, reg *rails.Registry, mid billing.MerchantID, psp uuid.UUID, scopeName string) (*holds.PSPHeld, error) {
	if reg == nil || v == nil || v.DB == nil {
		return nil, nil
	}
	var held *holds.PSPHeld
	err := v.DB.RunInMerchantScope(ctx, mid, scopeName, func(ctx context.Context) error {
		held = checkPSPHeldInScope(ctx, v, reg, mid, psp)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return held, nil
}

func checkPSPHeldInScope(ctx context.Context, v *reconcile.Verifier, reg *rails.Registry, mid billing.MerchantID, psp uuid.UUID) *holds.PSPHeld {
	if reg == nil {
		return nil
	}
	if v != nil && v.Builder.Merchants != nil {
		if scope, ok, err := v.Builder.Merchants.PSPScopeByID(ctx, mid, psp); err == nil && ok && scope.Rail != "" {
			if scope.Archived {
				return nil
			}
			rail := models.Rail(scope.Rail)
			if checker, ok := rails.As[rails.WriteReadinessChecker](reg, rail); ok {
				_, err := checker.CheckArmed(ctx, rails.PSPTarget{MerchantID: mid, ID: psp, Rail: rail})
				held, _ := holds.AsPSPHeld(err)
				return held
			}
			return nil
		}
	}
	for _, r := range reg.All() {
		checker, ok := r.(rails.WriteReadinessChecker)
		if !ok {
			continue
		}
		_, err := checker.CheckArmed(ctx, rails.PSPTarget{MerchantID: mid, ID: psp, Rail: r.ID()})
		if held, ok := holds.AsPSPHeld(err); ok {
			return held
		}
	}
	return nil
}

// pspJobs reports another job of job's kind for its merchant and PSP in
// states; one it cannot list is none.
func pspJobs(ctx context.Context, job *rivertype.JobRow, states ...rivertype.JobState) bool {
	client, err := river.ClientFromContextSafely[pgx.Tx](ctx)
	if err != nil {
		return false
	}
	var args struct {
		MerchantID string `json:"merchant_id"`
		PSPID      string `json:"psp_id"`
	}
	if err := json.Unmarshal(job.EncodedArgs, &args); err != nil {
		return false
	}
	named := river.NamedArgs{"merchant_id": args.MerchantID, "psp_id": args.PSPID, "id": job.ID}
	found, err := client.JobList(ctx, river.NewJobListParams().
		Kinds(job.Kind).
		States(states...).
		Where("args->>'merchant_id' = @merchant_id AND args->>'psp_id' = @psp_id AND id <> @id", named).
		First(1))
	return err == nil && len(found.Jobs) > 0
}
