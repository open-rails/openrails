package riverjobs

import (
	"context"

	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/balancedeadline"
	identity "github.com/open-rails/openrails/internal/billingidentity"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/modules/money"
)

// BalanceDeadlineWorker checks a crossing against the current balance under
// the customer lock. The queued time only says when to check.
type BalanceDeadlineWorker struct {
	WorkerDefaults[balancedeadline.Args]
	DB    *db.DB
	Money *money.MoneyService
}

func (BalanceDeadlineWorker) Kind() string { return balancedeadline.Kind }

func (w BalanceDeadlineWorker) Work(ctx context.Context, job *river.Job[balancedeadline.Args]) error {
	a := job.Args
	if wait := a.At.Sub(workerNow(w.Money.Clock())); wait > 0 {
		return river.JobSnooze(wait)
	}
	return w.DB.RunInMerchantScope(ctx, billing.MerchantID(a.MerchantID), "balance deadline", func(ctx context.Context) error {
		return w.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
			return w.Money.CheckBalanceDeadline(ctx, w.DB.NewWithPgxTx(tx), identity.CustomerID(a.CustomerID), a.Currency)
		})
	})
}
