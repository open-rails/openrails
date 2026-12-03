package riverjobs

import (
	"context"

	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/erasure"
)

// UsageErasureWorker erases a customer's personal data from the event store.
// Without a store there is none.
type UsageErasureWorker struct {
	WorkerDefaults[erasure.UsageArgs]
	DB *db.DB
}

func (UsageErasureWorker) Kind() string { return erasure.UsageKind }

func (w UsageErasureWorker) Work(ctx context.Context, job *river.Job[erasure.UsageArgs]) error {
	store := w.DB.EventStore()
	if store == nil {
		return nil
	}
	return w.DB.RunInMerchantScope(ctx, billing.MerchantID(job.Args.MerchantID), "usage erasure", func(ctx context.Context) error {
		return w.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
			return erasure.EraseUsage(ctx, gen.New(tx), store, job.Args.MerchantID, job.Args.CustomerID)
		})
	})
}
