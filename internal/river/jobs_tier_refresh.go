package riverjobs

import (
	"context"

	"github.com/jonboulle/clockwork"
	"github.com/riverqueue/river"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/modules/merchantconfig"
)

// TierRefreshWorker evaluates one merchant's due earned tiers under the
// active trust rules. A replica serving other rules fails it, and River
// retries it where they are served.
type TierRefreshWorker struct {
	WorkerDefaults[merchantconfig.TierRefreshArgs]
	DB    *db.DB
	Clock clockwork.Clock
}

func (TierRefreshWorker) Kind() string { return merchantconfig.TierRefreshKind }

func (w TierRefreshWorker) Work(ctx context.Context, job *river.Job[merchantconfig.TierRefreshArgs]) error {
	return w.DB.RunInMerchantScope(ctx, billing.MerchantID(job.Args.MerchantID), "earned tier refresh", func(ctx context.Context) error {
		return merchantconfig.RefreshMerchantTiers(ctx, w.DB, job.Args.MerchantID, w.Clock.Now().UTC())
	})
}
