package riverjobs

import (
	"context"

	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/modules/ledger"
)

// UsageBalancesWorker checks balances whose pending usage is the event
// store's after the transaction that moved them, and retries while the store
// is out of reach.
type UsageBalancesWorker struct {
	WorkerDefaults[ledger.UsageBalancesArgs]
	DB     *db.DB
	Ledger *ledger.Service
}

func (UsageBalancesWorker) Kind() string { return ledger.KindUsageBalances }

func (w UsageBalancesWorker) Work(ctx context.Context, job *river.Job[ledger.UsageBalancesArgs]) error {
	a := job.Args
	return w.DB.RunInMerchantScope(ctx, billing.MerchantID(a.MerchantID), "usage balances", func(ctx context.Context) error {
		if a.Usage {
			return w.Ledger.CheckUsageBalancesScreened(ctx, a)
		}
		return w.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
			return w.Ledger.CheckUsageBalances(ctx, w.DB.NewWithPgxTx(tx), a)
		})
	})
}
