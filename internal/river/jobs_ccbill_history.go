package riverjobs

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jonboulle/clockwork"
	"github.com/riverqueue/river"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/rails"
	"github.com/open-rails/openrails/internal/reconcile"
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
	mid, psp := job.Args.MerchantID, job.Args.PSPID
	var wait time.Duration
	err := w.DB.RunInMerchantScope(ctx, billing.MerchantID(mid), "ccbill history", func(ctx context.Context) error {
		armed, provider, arming := w.Pulls.ArmPSP(ctx, billing.MerchantID(mid), psp)
		switch {
		case arming == reconcile.PSPUnarmed:
			return nil
		case arming != reconcile.PSPArmed:
			return fmt.Errorf("psp %s: %w", psp, reconcile.ErrPSPConfigUnavailable)
		}
		hp, ok := rails.As[reconcile.HistoryProvider](w.Pulls.Rails, models.Rail(provider))
		if !ok {
			return nil
		}
		var err error
		wait, err = hp.StepHistory(ctx, reconcile.HistoryStepRequest{
			Armed:      armed,
			DB:         w.DB,
			MerchantID: mid,
			PSPID:      psp,
			Now:        w.Clock.Now(),
		})
		return err
	})
	return ccbillHistoryOutcome(mid, psp, wait, err, w.Clock.Now())
}

func ccbillHistoryOutcome(mid, psp uuid.UUID, wait time.Duration, err error, now time.Time) error {
	if err != nil {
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
