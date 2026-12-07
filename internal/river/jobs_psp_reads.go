package riverjobs

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/holds"
	"github.com/open-rails/openrails/internal/jobargs"
	"github.com/open-rails/openrails/internal/logx"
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
	// Rails tells a held PSP across any rail implementing WriteReadinessChecker.
	Rails *rails.Registry
}

func (PSPReadsWorker) Kind() string { return jobargs.KindPSPReads }

func (w *PSPReadsWorker) Work(ctx context.Context, job *river.Job[jobargs.PSPReadsArgs]) error {
	if w.Verifier == nil {
		return river.JobCancel(errors.New("psp reads: verifier not wired"))
	}
	if job == nil || job.Args.MerchantID == uuid.Nil || job.Args.PSPID == uuid.Nil {
		return river.JobCancel(errors.New("psp reads: merchant_id and psp_id are required"))
	}
	mid, psp := billing.MerchantID(job.Args.MerchantID), job.Args.PSPID
	workCtx, release, acquired, err := acquirePSPReadLock(ctx, w.Verifier.DB, mid, psp)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		logx.Or(w.Verifier.Log).WarnContext(ctx, "psp reads: lock check failed; snoozing",
			"merchant_id", mid.UUID(), "psp_id", psp, logx.Err(err))
		return river.JobSnooze(pspReadLockErrorSnooze)
	}
	if !acquired {
		// One live run reads a PSP at a time: another PSP reads or catch-up
		// worker currently holds this PSP's advisory lock.
		return river.JobSnooze(pspReadLockContentionSnooze)
	}
	defer release()
	// A run queued Again, its reads done, leaves the PSP's waiting job
	// to sleep for it: one job per PSP waits.
	sleep := func(wait time.Duration) error {
		if job.Args.Again && pspJobs(workCtx, job.JobRow, rivertype.JobStateAvailable, rivertype.JobStatePending,
			rivertype.JobStateRetryable, rivertype.JobStateScheduled) {
			return nil
		}
		return river.JobSnooze(wait)
	}
	held, err := pspCredentialsHeld(workCtx, w.Verifier, w.Rails, mid, psp, "psp reads")
	if err != nil {
		if cause := context.Cause(workCtx); errors.Is(cause, errPSPReadLockLost) {
			logx.Or(w.Verifier.Log).WarnContext(ctx, "psp reads: advisory lock session lost; aborting run",
				"merchant_id", mid.UUID(), "psp_id", psp, logx.Err(cause))
			return cause
		}
		return err
	}
	if held != nil {
		psphold.Note(workCtx, w.Verifier.Log, held)
		if err := w.Verifier.BlockReads(workCtx, holds.PSPCredentials(mid.UUID(), psp, held.Error())); err != nil {
			if cause := context.Cause(workCtx); errors.Is(cause, errPSPReadLockLost) {
				logx.Or(w.Verifier.Log).WarnContext(ctx, "psp reads: advisory lock session lost; aborting run",
					"merchant_id", mid.UUID(), "psp_id", psp, logx.Err(cause))
				return cause
			}
			return err
		}
		return nil
	}
	wait, err := w.Verifier.ReadQueued(workCtx, mid, psp)
	if err != nil {
		if cause := context.Cause(workCtx); errors.Is(cause, errPSPReadLockLost) {
			logx.Or(w.Verifier.Log).WarnContext(ctx, "psp reads: advisory lock session lost; aborting run",
				"merchant_id", mid.UUID(), "psp_id", psp, logx.Err(cause))
			return cause
		}
		return pspReadsErrorOutcome(err)
	}
	if wait == nil {
		return nil
	}
	return sleep(*wait)
}

func pspReadsErrorOutcome(err error) error {
	if reconcile.IsCredentialsRefused(err) {
		return river.JobCancel(err)
	}
	return err
}

// pspCredentialsHeld checks whether psp is held for missing credentials across
// any rail implementing rails.WriteReadinessChecker (NMI, Stripe, CCBill, etc.).
func pspCredentialsHeld(ctx context.Context, v *reconcile.Verifier, reg *rails.Registry, mid billing.MerchantID, psp uuid.UUID, scopeName string) (*psphold.Held, error) {
	if reg == nil || v == nil || v.DB == nil {
		return nil, nil
	}
	var held *psphold.Held
	err := v.DB.RunInMerchantScope(ctx, mid, scopeName, func(ctx context.Context) error {
		held = checkPSPHeldInScope(ctx, v, reg, mid, psp)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return held, nil
}

func checkPSPHeldInScope(ctx context.Context, v *reconcile.Verifier, reg *rails.Registry, mid billing.MerchantID, psp uuid.UUID) *psphold.Held {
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
				held, _ := psphold.As(err)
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
		if held, ok := psphold.As(err); ok {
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
