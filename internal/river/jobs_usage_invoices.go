package riverjobs

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/jonboulle/clockwork"
	"github.com/riverqueue/river"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/modules/checkout"
	"github.com/open-rails/openrails/internal/modules/ledger"
	"github.com/open-rails/openrails/internal/shared/apperr"
	"github.com/open-rails/openrails/internal/shared/timeutil"
)

// usagePage bounds one job's due accounts, and its due collections; a full
// page continues in a new job.
const usagePage = 200

// UsageInvoiceWorker is the usage pass across merchants: it bills the usage
// accounts that are due (receivables.usage_due_at), then queues the usage
// invoices whose next charge is due (invoices.next_collection_attempt_at) as
// invoice_collection operations, which their own jobs charge. Both reads are
// indexed on the due instant, so an idle pass reads no row. A merchant's
// collection waits while its write posture is below full. A failed account or invoice stays due and fails the
// job once the others are done.
type UsageInvoiceWorker struct {
	WorkerDefaults[ledger.UsageInvoiceArgs]
	DB     *db.DB
	Ledger *ledger.Service
	Money  *checkout.Collector
	Config *billing.Config
	Clock  clockwork.Clock
	Log    *slog.Logger
}

func (UsageInvoiceWorker) Kind() string { return ledger.KindUsageInvoices }

func (w UsageInvoiceWorker) now() time.Time { return timeutil.FirstClock(w.Clock).Now() }

// DueBy reports a usage account the pass would bill, a consolidated engine
// subscription due for hybrid invoicing, or a collection it would queue, at at.
func (w UsageInvoiceWorker) DueBy(ctx context.Context, at time.Time) (bool, error) {
	q := w.DB.GenDirectory()
	accounts, err := q.ListDueUsageAccounts(ctx, gen.ListDueUsageAccountsParams{Now: at, RowLimit: 1})
	if err != nil || len(accounts) > 0 {
		return len(accounts) > 0, err
	}
	consolidated, err := q.ConsolidatedSubscriptionsDueBy(ctx, at)
	if err != nil || consolidated {
		return consolidated, err
	}
	invoices, err := q.ListDueUsageCollections(ctx, gen.ListDueUsageCollectionsParams{Now: at, RowLimit: 1})
	return len(invoices) > 0, err
}

// Pass is the billing pass's usage scan: its first page.
func (w UsageInvoiceWorker) Pass(ctx context.Context) error {
	return w.run(ctx, ledger.UsageInvoiceArgs{})
}

// Work runs a page the pass continued; the pass logs its own first page.
func (w UsageInvoiceWorker) Work(ctx context.Context, job *river.Job[ledger.UsageInvoiceArgs]) error {
	err := w.run(ctx, job.Args)
	if err != nil {
		w.Log.ErrorContext(ctx, "usage invoices: page failed; what it left stays due", logx.Err(err), "worker", ledger.KindUsageInvoices)
	}
	return err
}

func (w UsageInvoiceWorker) run(ctx context.Context, page ledger.UsageInvoiceArgs) error {
	if w.DB == nil || w.Ledger == nil || w.Money == nil {
		return nil
	}
	logger := w.Log.With("worker", ledger.KindUsageInvoices)
	now := w.now()
	var failed error
	if page.Collect == nil {
		next, err := w.bill(ctx, logger, now, page.Bill)
		failed = err
		if next != nil {
			return errors.Join(failed, continuePass(ctx, ledger.UsageInvoiceArgs{Bill: next}))
		}
	}
	next, err := w.collect(ctx, now, page.Collect)
	failed = errors.Join(failed, err)
	if next != nil {
		return errors.Join(failed, continuePass(ctx, ledger.UsageInvoiceArgs{Collect: next}))
	}
	return failed
}

// bill checks one page of due usage accounts after after; it returns where
// the next page starts when this one was full.
func (w UsageInvoiceWorker) bill(ctx context.Context, logger *slog.Logger, now time.Time, after *ledger.UsageAccountKey) (*ledger.UsageAccountKey, error) {
	args := gen.ListDueUsageAccountsParams{Now: now, RowLimit: usagePage}
	if after != nil {
		args.AfterAt, args.AfterMerchantID, args.AfterCustomerID, args.AfterCurrency = &after.DueAt, &after.MerchantID, &after.CustomerID, &after.Currency
	}
	due, err := w.DB.GenDirectory().ListDueUsageAccounts(ctx, args)
	if err != nil {
		return nil, fmt.Errorf("list due usage accounts: %w", err)
	}
	billed := 0
	failed := apperr.NewTally("usage accounts")
	for _, row := range due {
		err := w.DB.RunInMerchantScope(ctx, billing.MerchantID(row.MerchantID), "usage billing", func(ctx context.Context) error {
			ok, err := w.Ledger.BillDueUsageAccount(ctx, row.CustomerID, row.Currency, now)
			if ok {
				billed++
			}
			return err
		})
		// An account whose usage is past what OpenRails counts stays due,
		// reported by its incident; the pass goes on.
		if errors.Is(err, db.ErrUsageTotalOverflow) {
			logger.WarnContext(ctx, "usage billing waits: usage total overflow", "merchant", row.MerchantID, "customer", row.CustomerID, "currency", row.Currency, "error", err)
			err = nil
		}
		failed.Add(fmt.Sprintf("%s/%s/%s", row.MerchantID, row.CustomerID, row.Currency), err)
		if ctx.Err() != nil {
			return nil, errors.Join(failed.Err(), ctx.Err())
		}
	}
	if len(due) < usagePage {
		// Also wake up accounts with due consolidated engine subscriptions that
		// recorded zero metered usage events during the period.
		consolidated, cerr := w.DB.GenDirectory().ListDueConsolidatedAccounts(ctx, gen.ListDueConsolidatedAccountsParams{
			Now:      now,
			RowLimit: usagePage,
		})
		if cerr != nil {
			return nil, errors.Join(failed.Err(), fmt.Errorf("list due consolidated accounts: %w", cerr))
		}
		for _, row := range consolidated {
			err := w.DB.RunInMerchantScope(ctx, billing.MerchantID(row.MerchantID), "consolidated usage billing", func(ctx context.Context) error {
				ok, err := w.Ledger.BillDueConsolidatedAccount(ctx, row.CustomerID, row.Currency, now)
				if ok {
					billed++
				}
				return err
			})
			failed.Add(fmt.Sprintf("%s/%s/%s", row.MerchantID, row.CustomerID, row.Currency), err)
			if ctx.Err() != nil {
				return nil, errors.Join(failed.Err(), ctx.Err())
			}
		}
		if billed > 0 {
			logger.InfoContext(ctx, "usage invoices billed", "invoices", billed)
		}
		return nil, failed.Err()
	}
	if billed > 0 {
		logger.InfoContext(ctx, "usage invoices billed", "invoices", billed)
	}
	last := due[len(due)-1]
	return &ledger.UsageAccountKey{DueAt: last.UsageDueAt, MerchantID: last.MerchantID, CustomerID: last.CustomerID, Currency: last.Currency}, failed.Err()
}

// collect stages one page of due collections after after; it returns where
// the next page starts when this one was full. Stage-first: invoice_collection
// actions enqueue regardless of write posture and park on hold.controls until
// released.
func (w UsageInvoiceWorker) collect(ctx context.Context, now time.Time, after *ledger.UsageInvoiceKey) (*ledger.UsageInvoiceKey, error) {
	args := gen.ListDueUsageCollectionsParams{Now: now, RowLimit: usagePage}
	if after != nil {
		args.AfterAt, args.AfterMerchantID, args.AfterID = &after.DueAt, &after.MerchantID, &after.InvoiceID
	}
	due, err := w.DB.GenDirectory().ListDueUsageCollections(ctx, args)
	if err != nil {
		return nil, fmt.Errorf("list due usage collections: %w", err)
	}
	failed := apperr.NewTally("usage invoices")
	for _, row := range due {
		err := w.DB.RunInMerchantScope(ctx, billing.MerchantID(row.MerchantID), "usage collection", func(ctx context.Context) error {
			return w.Money.CollectDueUsageInvoice(ctx, billing.CustomerID(row.CustomerID), row.ID)
		})
		failed.Add(fmt.Sprintf("%s/%s", row.MerchantID, row.ID), err)
		if ctx.Err() != nil {
			return nil, errors.Join(failed.Err(), ctx.Err())
		}
	}
	if len(due) < usagePage {
		return nil, failed.Err()
	}
	last := due[len(due)-1]
	return &ledger.UsageInvoiceKey{DueAt: last.NextCollectionAttemptAt, MerchantID: last.MerchantID, InvoiceID: last.ID}, failed.Err()
}
