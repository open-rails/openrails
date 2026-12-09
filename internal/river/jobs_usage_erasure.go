package riverjobs

import (
	"context"
	"errors"
	"time"

	"github.com/riverqueue/river"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/erasure"
	"github.com/open-rails/openrails/internal/eventstore"
)

// UsageErasureWorker erases a customer's personal data from the event store.
// Without a store there is none.
type UsageErasureWorker struct {
	WorkerDefaults[erasure.UsageArgs]
	DB *db.DB
}

func (UsageErasureWorker) Kind() string { return erasure.KindUsage }

func (w UsageErasureWorker) Work(ctx context.Context, job *river.Job[erasure.UsageArgs]) error {
	store := w.DB.EventStore()
	if store == nil {
		return nil
	}
	if errors.Is(store.Availability(), eventstore.ErrUnavailable) {
		return river.JobSnooze(30 * time.Second)
	}
	err := w.DB.RunInMerchantScope(ctx, billing.MerchantID(job.Args.MerchantID), "usage erasure", func(ctx context.Context) error {
		return erasure.EraseUsage(ctx, store, job.Args.CustomerID, job.Args.CustomerKey)
	})
	if errors.Is(err, eventstore.ErrUnavailable) {
		return river.JobSnooze(30 * time.Second)
	}
	return err
}
