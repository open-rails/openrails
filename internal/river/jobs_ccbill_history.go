package riverjobs

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jonboulle/clockwork"
	"github.com/riverqueue/river"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/reconcile"
)

// CCBillHistoryWorker reads the PSP's history a step at a time
// (reconcile.CCBillHistoryStep), snoozing between a live account's requests.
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
		dl, err := w.Pulls.CCBillDataLink(ctx, billing.MerchantID(mid), psp)
		if errors.Is(err, reconcile.ErrCCBillUnarmed) {
			return nil
		}
		if err != nil {
			return err
		}
		wait, err = reconcile.CCBillHistoryStep(ctx, w.DB, mid, psp, dl, w.Clock.Now())
		return err
	})
	if err != nil {
		return fmt.Errorf("ccbill history: merchant %s psp %s: %w", mid, psp, err)
	}
	if wait > 0 {
		return river.JobSnooze(wait)
	}
	return nil
}
