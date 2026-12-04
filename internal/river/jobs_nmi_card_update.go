package riverjobs

import (
	"context"

	"github.com/riverqueue/river"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/modules/webhooks"
)

// NMICardUpdateWorker reads one vault an NMI Account Updater summary named
// and applies its cards' new details (webhooks.NMICardUpdater).
type NMICardUpdateWorker struct {
	WorkerDefaults[webhooks.NMICardUpdateArgs]
	DB      *db.DB
	Updater webhooks.NMICardUpdateApplier
}

func (NMICardUpdateWorker) Kind() string { return webhooks.KindNMICardUpdate }

func (w *NMICardUpdateWorker) Work(ctx context.Context, job *river.Job[webhooks.NMICardUpdateArgs]) error {
	return w.DB.RunInMerchantScope(ctx, billing.MerchantID(job.Args.MerchantID), "nmi card update", func(ctx context.Context) error {
		return w.Updater.Apply(ctx, job.Args)
	})
}
