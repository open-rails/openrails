package riverjobs

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jonboulle/clockwork"
	"github.com/riverqueue/river"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/hostevents"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/rails"
	"github.com/open-rails/openrails/internal/reconcile"
	"github.com/open-rails/openrails/internal/shared/timeutil"
)

// CCBillHistoryWorker reads the PSP's history a step at a time through the
// rail's HistoryProvider capability, snoozing between a live account's
// requests.
type CCBillHistoryWorker struct {
	WorkerDefaults[reconcile.CCBillHistoryArgs]
	DB    *db.DB
	Clock clockwork.Clock
	Pulls reconcile.MerchantFetcherBuilder
}

func (CCBillHistoryWorker) Kind() string { return reconcile.KindCCBillHistory }

func (w *CCBillHistoryWorker) Work(ctx context.Context, job *river.Job[reconcile.CCBillHistoryArgs]) error {
	if w.DB == nil {
		return river.JobCancel(errors.New("ccbill history: db not wired"))
	}
	if job == nil || job.Args.MerchantID == uuid.Nil || job.Args.PSPID == uuid.Nil {
		return river.JobCancel(errors.New("ccbill history: merchant_id and psp_id are required"))
	}
	mid, psp := job.Args.MerchantID, job.Args.PSPID
	now := timeutil.FirstClock(w.Clock).Now()
	var wait time.Duration
	err := w.DB.RunInMerchantScope(ctx, billing.MerchantID(mid), "ccbill history", func(ctx context.Context) error {
		armed, provider, arming := w.Pulls.ArmPSP(ctx, billing.MerchantID(mid), psp)
		switch {
		case arming == reconcile.PSPUnarmed || arming == reconcile.PSPDisabled:
			return nil
		case arming != reconcile.PSPArmed:
			return fmt.Errorf("psp %s: %w", psp, reconcile.ErrPSPConfigUnavailable)
		}
		hp, ok := rails.As[reconcile.HistoryProvider](w.Pulls.Rails, models.Rail(provider))
		if !ok {
			return nil
		}
		var err error
		wait, err = hp.StepHistory(hostevents.WithSuppressed(ctx), reconcile.HistoryStepRequest{
			Armed:      armed,
			DB:         w.DB,
			MerchantID: mid,
			PSPID:      psp,
			Now:        now,
		})
		if reconcile.IsCredentialsRefused(err) {
			if recErr := reconcile.RecordPSPRead(ctx, w.DB, mid, psp, now, err); recErr != nil {
				logx.Or(w.DB.Log).WarnContext(ctx, "ccbill history: record credentials refusal failed", "merchant_id", mid, "psp_id", psp, logx.Err(recErr))
			}
		}
		return err
	})
	return ccbillHistoryOutcome(mid, psp, wait, err, timeutil.FirstClock(w.Clock).Now())
}

func ccbillHistoryOutcome(mid, psp uuid.UUID, wait time.Duration, err error, now time.Time) error {
	if err != nil {
		if reconcile.IsCredentialsRefused(err) {
			// Rejected credentials (including CCBill AuthLockoutError, which
			// also implements BackoffUntil) must not snooze 1h forever
			// re-tripping CCBill's lockout.
			return river.JobCancel(fmt.Errorf("ccbill history: merchant %s psp %s: %w", mid, psp, err))
		}
		if until, ok := reconcile.BackoffUntil(err); ok {
			return river.JobSnooze(max(until.Sub(now), time.Second))
		}
		return fmt.Errorf("ccbill history: merchant %s psp %s: %w", mid, psp, err)
	}
	if wait > 0 {
		return river.JobSnooze(wait)
	}
	return nil
}
