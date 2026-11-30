package riverjobs

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jonboulle/clockwork"
	"github.com/riverqueue/river"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/billingimport"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/integrations/ccbill"
	"github.com/open-rails/openrails/internal/reconcile"
)

// ImportRecoveryWorker reads from their providers what one import did not
// know: its subscriptions' price, start and end, a CCBill end's reason, its
// Solana sales' amount. An NMI subscription is queued for its PSP's batched
// read (reconcile.QueueImportReads), never read here. A CCBill PSP whose
// subscriptions still wait for a price or start has its DataLink history
// read back (CCBillHistoryWorker). The import queues it. A failed read is
// retried with River's backoff.
type ImportRecoveryWorker struct {
	WorkerDefaults[reconcile.ImportRecoveryArgs]
	DB     *db.DB
	Clock  clockwork.Clock
	Solana billingimport.SolanaReader
	// Pulls arms a CCBill PSP's DataLink; without Merchants, CCBill is not read.
	Pulls reconcile.MerchantFetcherBuilder
}

func (ImportRecoveryWorker) Kind() string { return reconcile.KindImportRecovery }

func (w *ImportRecoveryWorker) Work(ctx context.Context, job *river.Job[reconcile.ImportRecoveryArgs]) error {
	mid := job.Args.MerchantID
	err := w.DB.RunInMerchantScope(ctx, billing.MerchantID(mid), "import recovery", func(ctx context.Context) error {
		now := w.Clock.Now().UTC()
		var err error
		if len(job.Args.Subscriptions) > 0 {
			err = reconcile.QueueImportReads(ctx, w.DB, mid, job.Args.Subscriptions, now)
		}
		if len(job.Args.Purchases) > 0 {
			err = errors.Join(err, billingimport.RecoverUnpricedPurchases(ctx, w.DB, mid, job.Args.Purchases, w.Solana, now))
		}
		if w.Pulls.Merchants != nil && len(job.Args.Subscriptions) > 0 {
			waiting, cerr := reconcile.RecoverCCBillUnknowns(ctx, w.DB, mid, job.Args.Subscriptions, func(ctx context.Context, psp uuid.UUID) (*ccbill.DataLinkClient, error) {
				return w.Pulls.CCBillDataLink(ctx, billing.MerchantID(mid), psp)
			}, now)
			err = errors.Join(err, cerr, queueCCBillHistory(ctx, w.DB, mid, waiting, job.Attempt <= 1))
		}
		return err
	})
	if err != nil {
		return fmt.Errorf("import recovery: merchant %s: %w", mid, err)
	}
	return nil
}
