package riverjobs

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/holds"
	"github.com/open-rails/openrails/internal/jobargs"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/rails"
	"github.com/open-rails/openrails/internal/reconcile"
	"github.com/open-rails/openrails/internal/shared/timeutil"
)

const vaultHydrationPartialRetryDelay = 30 * time.Second

// PSPVaultHydrationWorker streams one PSP's customer vaults page-by-page in
// bounded runs (reconcile.Verifier.StepVaultHydration), handing off its
// pagination cursor to a continuation job until the roster completes. A held
// PSP (holds.PSPHeld) parks until its configuration changes.
type PSPVaultHydrationWorker struct {
	WorkerDefaults[reconcile.PSPVaultHydrationArgs]
	Verifier *reconcile.Verifier
	// Rails tells a held PSP across any rail implementing WriteReadinessChecker.
	Rails *rails.Registry
}

func (PSPVaultHydrationWorker) Kind() string { return reconcile.KindPSPVaultHydration }

func (w *PSPVaultHydrationWorker) Work(ctx context.Context, job *river.Job[reconcile.PSPVaultHydrationArgs]) error {
	if w.Verifier == nil {
		return river.JobCancel(errors.New("psp vault hydration: verifier not wired"))
	}
	if job == nil || job.Args.MerchantID == uuid.Nil || job.Args.PSPID == uuid.Nil {
		return river.JobCancel(errors.New("psp vault hydration: merchant_id and psp_id are required"))
	}
	if job.Args.PagesRead >= jobargs.MaxVaultHydrationPages {
		logx.Or(w.Verifier.Log).WarnContext(ctx, "psp vault hydration: exceeded cumulative page ceiling; canceling job",
			"merchant_id", job.Args.MerchantID, "psp_id", job.Args.PSPID, "pages_read", job.Args.PagesRead)
		return river.JobCancel(fmt.Errorf("psp vault hydration: exceeded %d pages across continuations", jobargs.MaxVaultHydrationPages))
	}
	// Guard against a duplicate root sweep starting concurrently with an active
	// continuation pass for the same (merchant_id, psp_id).
	if job.Args.Cursor == "" && job.JobRow != nil && pspJobs(ctx, job.JobRow,
		rivertype.JobStateAvailable, rivertype.JobStatePending,
		rivertype.JobStateRunning, rivertype.JobStateRetryable,
		rivertype.JobStateScheduled) {
		return nil
	}
	mid, psp := billing.MerchantID(job.Args.MerchantID), job.Args.PSPID
	held, err := pspCredentialsHeld(ctx, w.Verifier, w.Rails, mid, psp, "psp vault hydration")
	if err != nil {
		return err
	}
	if held != nil {
		return holds.SleepPSPHeld(ctx, job.JobRow)
	}
	res, wait, err := w.Verifier.StepVaultHydration(ctx, mid, psp, job.Args.Cursor, false)
	if err != nil {
		if reconcile.IsCredentialsRefused(err) {
			return river.JobCancel(err)
		}
		if res.Pages > 0 && res.NextCursor != "" && res.NextCursor != job.Args.Cursor {
			return w.scheduleContinuation(ctx, job.Args, res, timeutil.FirstClock(w.Verifier.Clock).Now().Add(vaultHydrationPartialRetryDelay), err)
		}
		return err
	}
	if wait > 0 {
		if res.Pages > 0 && res.NextCursor != "" && res.NextCursor != job.Args.Cursor {
			return w.scheduleContinuation(ctx, job.Args, res, timeutil.FirstClock(w.Verifier.Clock).Now().Add(wait), nil)
		}
		return river.JobSnooze(wait)
	}
	if res.HasMore && res.NextCursor != "" {
		nextPages := job.Args.PagesRead + res.Pages
		if nextPages >= jobargs.MaxVaultHydrationPages {
			logx.Or(w.Verifier.Log).WarnContext(ctx, "psp vault hydration: exceeded cumulative page ceiling; refusing continuation",
				"merchant_id", job.Args.MerchantID, "psp_id", job.Args.PSPID, "pages_read", nextPages)
			return river.JobCancel(fmt.Errorf("psp vault hydration: exceeded %d pages across continuations", jobargs.MaxVaultHydrationPages))
		}
		next := job.Args
		next.Cursor = res.NextCursor
		next.PagesRead = nextPages
		return continuePass(ctx, next)
	}
	return nil
}

func (w *PSPVaultHydrationWorker) scheduleContinuation(ctx context.Context, prev reconcile.PSPVaultHydrationArgs, res reconcile.VaultHydrationResult, at time.Time, fallbackErr error) error {
	nextPages := prev.PagesRead + res.Pages
	if nextPages >= jobargs.MaxVaultHydrationPages {
		logx.Or(w.Verifier.Log).WarnContext(ctx, "psp vault hydration: exceeded cumulative page ceiling during partial handoff; canceling job",
			"merchant_id", prev.MerchantID, "psp_id", prev.PSPID, "pages_read", nextPages)
		return river.JobCancel(fmt.Errorf("psp vault hydration: exceeded %d pages across continuations", jobargs.MaxVaultHydrationPages))
	}
	client, err := river.ClientFromContextSafely[pgx.Tx](ctx)
	if err != nil {
		if fallbackErr != nil {
			return fallbackErr
		}
		return river.JobSnooze(max(at.Sub(timeutil.FirstClock(w.Verifier.Clock).Now()), time.Second))
	}
	next := prev
	next.Cursor = res.NextCursor
	next.PagesRead = nextPages
	opts := next.InsertOpts()
	opts.ScheduledAt = at
	if _, err := client.Insert(ctx, next, &opts); err != nil {
		return fmt.Errorf("continue %s: %w", next.Kind(), err)
	}
	return nil
}
