package riverjobs

import (
	"context"

	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/jobargs"
	"github.com/open-rails/openrails/internal/modules/ledger"
)

// BalanceDeadlineWorker checks a crossing against the current balance under
// the customer lock. The queued time only says when to check.
type BalanceDeadlineWorker struct {
	WorkerDefaults[jobargs.BalanceDeadlineArgs]
	DB     *db.DB
	Ledger *ledger.Service
}

func (BalanceDeadlineWorker) Kind() string { return jobargs.KindBalanceDeadline }

func (w BalanceDeadlineWorker) Work(ctx context.Context, job *river.Job[jobargs.BalanceDeadlineArgs]) error {
	a := job.Args
	if wait := a.At.Sub(workerNow(w.Ledger.Clock())); wait > 0 {
		return river.JobSnooze(wait)
	}
	return w.DB.RunInMerchantScope(ctx, billing.MerchantID(a.MerchantID), "balance deadline", func(ctx context.Context) error {
		return w.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
			return w.Ledger.CheckBalanceDeadline(ctx, w.DB.NewWithPgxTx(tx), billing.CustomerID(a.CustomerID), a.Currency)
		})
	})
}
