package riverjobs

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/merchants"
	"github.com/open-rails/openrails/internal/reconcile"
	"github.com/open-rails/openrails/internal/shared/timeutil"
)

// staleRetryAfter is how long a stale PSP rests after a failed read before
// its catch-up tries again.
const staleRetryAfter = time.Hour

// PSPCatchUpWorker looks at one PSP: records why it cannot be read, or reads
// a stale one's gap before detection resumes (reconcile.Verifier.CatchUp).
type PSPCatchUpWorker struct {
	WorkerDefaults[reconcile.CatchUpArgs]
	Verifier *reconcile.Verifier
}

func (PSPCatchUpWorker) Kind() string { return reconcile.KindPSPCatchUp }

func (w *PSPCatchUpWorker) Work(ctx context.Context, job *river.Job[reconcile.CatchUpArgs]) error {
	if w.Verifier == nil {
		return river.JobCancel(errors.New("psp catch-up: verifier not wired"))
	}
	if job.Args.MerchantID == uuid.Nil || job.Args.PSPID == uuid.Nil {
		return river.JobCancel(errors.New("psp catch-up names no merchant and PSP"))
	}
	mid, psp := billing.MerchantID(job.Args.MerchantID), job.Args.PSPID
	workCtx, release, acquired, err := acquirePSPReadLock(ctx, w.Verifier.DB, mid, psp)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		logx.Or(w.Verifier.Log).WarnContext(ctx, "psp catch-up: lock check failed; snoozing",
			"merchant_id", mid.UUID(), "psp_id", psp, logx.Err(err))
		return river.JobSnooze(pspReadLockErrorSnooze)
	}
	if !acquired {
		// Another live worker (PSP reads or catch-up) is reading this PSP:
		// the gap is read after it.
		return river.JobSnooze(pspReadLockContentionSnooze)
	}
	defer release()
	if cooling, err := pspUnreachableCooldown(workCtx, w.Verifier, mid, psp); err != nil {
		if cause := context.Cause(workCtx); errors.Is(cause, errPSPReadLockLost) {
			logx.Or(w.Verifier.Log).WarnContext(ctx, "psp catch-up: advisory lock session lost; aborting run",
				"merchant_id", mid.UUID(), "psp_id", psp, logx.Err(cause))
			return cause
		}
		return err
	} else if cooling {
		return nil
	}
	err = w.Verifier.CatchUp(workCtx, mid, psp)
	if err != nil {
		if cause := context.Cause(workCtx); errors.Is(cause, errPSPReadLockLost) {
			logx.Or(w.Verifier.Log).WarnContext(ctx, "psp catch-up: advisory lock session lost; aborting run",
				"merchant_id", mid.UUID(), "psp_id", psp, logx.Err(cause))
			return cause
		}
	}
	if reconcile.IsCredentialsRefused(err) {
		return river.JobCancel(err)
	}
	if until, ok := reconcile.BackoffUntil(err); ok {
		return river.JobSnooze(max(time.Until(until), time.Second))
	}
	return err
}

// pspUnreachableCooldown reports whether psp already recorded a transient
// unreachable failure within staleRetryAfter (e.g. a concurrent psp_reads run
// just failed while this catch-up job was queued or waiting on the lock), so
// catch-up respects staleRetryAfter instead of immediately re-probing a down PSP.
func pspUnreachableCooldown(ctx context.Context, v *reconcile.Verifier, mid billing.MerchantID, psp uuid.UUID) (bool, error) {
	if v == nil || v.DB == nil {
		return false, nil
	}
	now := timeutil.FirstClock(v.Clock).Now()
	var cooling bool
	err := v.DB.RunInMerchantConn(merchant.WithID(ctx, mid), func(ctx context.Context) error {
		_, rows, err := reconcile.PSPFreshness(ctx, v.DB.Gen(ctx), mid.UUID(), &psp, now)
		if err != nil || len(rows) != 1 {
			return err
		}
		row := rows[0]
		cooling = row.StaleSince != nil &&
			row.Failure != nil && *row.Failure == string(reconcile.PSPUnreachable) &&
			row.FailedAt != nil && row.FailedAt.After(now.Add(-staleRetryAfter))
		return nil
	})
	return cooling, err
}

// queueCatchUps queues the catch-up of each stale, non-archived PSP that has
// not failed a read within staleRetryAfter. Work grows with the stale PSPs,
// not the subscriptions.
func queueCatchUps(ctx context.Context, database *db.DB, now time.Time) error {
	afterMerchant, afterPSP := uuid.Nil, uuid.Nil
	merch := merchants.Of(database)
	for {
		page, err := database.GenDirectory().ListStalePSPs(ctx, gen.ListStalePSPsParams{
			RetryBefore: now.Add(-staleRetryAfter), AfterMerchantID: afterMerchant, AfterPspID: afterPSP, RowLimit: dunningMerchantBatch,
		})
		if err != nil {
			return fmt.Errorf("catch-ups: list stale PSPs: %w", err)
		}
		if len(page) > 0 {
			live := make([]gen.ListStalePSPsRow, 0, len(page))
			for _, row := range page {
				if merch != nil {
					scope, ok, err := merch.PSPScopeByID(ctx, billing.MerchantID(row.MerchantID), row.PspID)
					if err == nil && ok && scope.Archived {
						continue
					}
				}
				live = append(live, row)
			}
			if len(live) > 0 {
				if err := database.RunInTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
					for _, row := range live {
						if _, err := database.InsertRiverJobTx(ctx, tx, reconcile.CatchUpArgs{MerchantID: row.MerchantID, PSPID: row.PspID}, nil); err != nil {
							return err
						}
					}
					return nil
				}); err != nil {
					return fmt.Errorf("catch-ups: queue: %w", err)
				}
			}
		}
		if len(page) < dunningMerchantBatch {
			return nil
		}
		last := page[len(page)-1]
		afterMerchant, afterPSP = last.MerchantID, last.PspID
	}
}
