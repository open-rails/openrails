package riverjobs

import (
	"context"

	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/modules/money"
)

// UsageBalancesWorker checks balances whose pending usage is the event
// store's after the transaction that moved them, and retries while the store
// is out of reach.
type UsageBalancesWorker struct {
	WorkerDefaults[money.UsageBalancesArgs]
	DB    *db.DB
	Money *money.MoneyService
}

func (UsageBalancesWorker) Kind() string { return money.KindUsageBalances }

func (w UsageBalancesWorker) Work(ctx context.Context, job *river.Job[money.UsageBalancesArgs]) error {
	a := job.Args
	return w.DB.RunInMerchantScope(ctx, billing.MerchantID(a.MerchantID), "usage balances", func(ctx context.Context) error {
		return w.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
			return w.Money.CheckUsageBalances(ctx, w.DB.NewWithPgxTx(tx), a)
		})
	})
}
