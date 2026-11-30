package riverjobs

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jonboulle/clockwork"
	"github.com/riverqueue/river"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/reconcile"
)

// KindCCBillHistory reads a CCBill PSP's DataLink history back for what its
// imported subscriptions did not record.
const KindCCBillHistory = "openrails.ccbill_history"

// CCBillHistoryArgs names the PSP; one is outstanding per PSP.
type CCBillHistoryArgs struct {
	MerchantID uuid.UUID `json:"merchant_id" river:"unique"`
	PSPID      uuid.UUID `json:"psp_id" river:"unique"`
}

func (CCBillHistoryArgs) Kind() string { return KindCCBillHistory }

func (CCBillHistoryArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{Queue: QueueBilling, UniqueOpts: river.UniqueOpts{ByArgs: true, ByState: outstanding}}
}

// CCBillHistoryWorker reads the PSP's history a step at a time
// (reconcile.CCBillHistoryStep), snoozing between a live account's requests.
type CCBillHistoryWorker struct {
	WorkerDefaults[CCBillHistoryArgs]
	DB    *db.DB
	Clock clockwork.Clock
	Pulls reconcile.MerchantFetcherBuilder
}

func (CCBillHistoryWorker) Kind() string { return KindCCBillHistory }

func (w *CCBillHistoryWorker) Work(ctx context.Context, job *river.Job[CCBillHistoryArgs]) error {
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

// queueCCBillHistory queues each PSP's history read. restart reads it back
// again from now: the subscriptions an import just landed may have begun
// after the cursor.
func queueCCBillHistory(ctx context.Context, d *db.DB, mid uuid.UUID, psps []uuid.UUID, restart bool) error {
	if len(psps) == 0 {
		return nil
	}
	return d.RunInTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		q := d.NewWithPgxTx(tx).Gen(ctx)
		for _, psp := range psps {
			if restart {
				if err := q.DeletePSPHistoryWatermark(ctx, gen.DeletePSPHistoryWatermarkParams{MerchantID: mid, PspID: psp}); err != nil {
					return err
				}
			}
			args := CCBillHistoryArgs{MerchantID: mid, PSPID: psp}
			opts := args.InsertOpts()
			if _, err := d.InsertRiverJobTx(ctx, tx, args, &opts); err != nil {
				return fmt.Errorf("queue the ccbill history read: %w", err)
			}
		}
		return nil
	})
}
