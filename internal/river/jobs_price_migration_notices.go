package riverjobs

import (
	"context"
	"errors"

	"github.com/google/uuid"
	"github.com/riverqueue/river"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
)

// PriceMigrationNoticesWorker tells a migration's subscribers of their move,
// a bounded run per job: one that stops short queues the next from where it
// stopped. Each notice is sent once, so a retried job sends only what is
// missing.
type PriceMigrationNoticesWorker struct {
	WorkerDefaults[subscriptions.PriceMigrationNoticesArgs]
	Migrations *subscriptions.PriceMigrationService
}

func (w *PriceMigrationNoticesWorker) Work(ctx context.Context, job *river.Job[subscriptions.PriceMigrationNoticesArgs]) error {
	if w.Migrations == nil {
		return river.JobCancel(errors.New("price migration notices worker is not wired"))
	}
	if job == nil || job.Args.MerchantID == uuid.Nil || job.Args.PriceMigrationID == uuid.Nil {
		return river.JobCancel(errors.New("price migration notices: merchant_id and price_migration_id are required"))
	}
	ctx = merchant.WithID(ctx, billing.MerchantID(job.Args.MerchantID))
	last, done, err := w.Migrations.Notify(ctx, billing.PriceMigrationID(job.Args.PriceMigrationID), job.Args.After, job.Args.SubscriptionID)
	if err != nil || done {
		return err
	}
	next := job.Args
	next.After = last
	return continuePass(ctx, next)
}
