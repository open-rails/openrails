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
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/eventstore"
	"github.com/open-rails/openrails/internal/failures"
	"github.com/open-rails/openrails/internal/usagedelivery"
)

const KindUsageDeliverySweep = "openrails.usage_delivery_pending"

// UsageDeliveryWorker writes the accepted payload and releases it after an
// acknowledgment. The billing pass can recover any delivery a job leaves.
type UsageDeliveryWorker struct {
	WorkerDefaults[usagedelivery.Args]
	DB    *db.DB
	Clock clockwork.Clock
}

func (UsageDeliveryWorker) Kind() string { return usagedelivery.Kind }

func (w UsageDeliveryWorker) Work(ctx context.Context, job *river.Job[usagedelivery.Args]) error {
	err := w.deliver(ctx, job.Args)
	if errors.Is(err, eventstore.ErrUnavailable) {
		return river.JobSnooze(30 * time.Second)
	}
	return err
}

func (w UsageDeliveryWorker) deliver(ctx context.Context, args usagedelivery.Args) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	return w.DB.RunInMerchantScope(ctx, billing.MerchantID(args.MerchantID), "usage delivery", func(ctx context.Context) error {
		return usagedelivery.Deliver(ctx, w.DB, args)
	})
}

func (w UsageDeliveryWorker) DueBy(ctx context.Context, before time.Time) (bool, error) {
	return w.DB.GenDirectory().UsageDeliveriesDueBefore(ctx, before)
}

func (w UsageDeliveryWorker) Pass(ctx context.Context) error {
	if store := w.DB.EventStore(); store != nil && store.Availability() != nil {
		return nil
	}
	const batch = 100
	q := w.DB.GenDirectory()
	args := gen.ListDueUsageDeliveriesParams{Before: workerNow(w.Clock).Add(-time.Minute), RowLimit: batch}
	failed := failures.New("usage deliveries")
	for {
		rows, err := q.ListDueUsageDeliveries(ctx, args)
		if err != nil {
			return fmt.Errorf("list pending usage deliveries: %w", err)
		}
		for _, row := range rows {
			failed.Add(row.ID.String(), w.deliver(ctx, usagedelivery.Args{MerchantID: row.MerchantID, DeliveryID: row.ID}))
			if ctx.Err() != nil {
				return failed.Err()
			}
		}
		if len(rows) < batch {
			return failed.Err()
		}
		last := rows[len(rows)-1]
		args.AfterAt, args.AfterMerchantID, args.AfterID = &last.CreatedAt, &last.MerchantID, &last.ID
	}
}
