package riverjobs

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/failures"
	"github.com/open-rails/openrails/internal/modules/ledger"
)

const (
	KindUsagePosting = "openrails.usage_posting"

	// usagePostingBatch is how many due customers one read takes. The read is
	// indexed on due_at, so a pass costs what is due, never what has usage.
	usagePostingBatch = 200
)

// UsagePostingWorker is the period-end posting: each customer whose usage
// period ended (its draft usage invoice's, or its oldest pending usage's)
// posts it and is billed, and one whose failed usage's grace windows ended
// posts their charge into its draft, on the money service's clock. An idle pass reads no
// row. A customer whose posting failed stays due and fails the pass once the
// others are done.
type UsagePostingWorker struct {
	DB     *db.DB
	Ledger *ledger.Service
	Log    *slog.Logger
}

// DueBy reports a customer whose usage was due to post by at.
func (w UsagePostingWorker) DueBy(ctx context.Context, at time.Time) (bool, error) {
	due, err := w.DB.GenDirectory().ListDueUsagePostings(ctx, gen.ListDueUsagePostingsParams{DueAt: at.UTC(), RowLimit: 1})
	return len(due) > 0, err
}

func (w UsagePostingWorker) Pass(ctx context.Context) error {
	now := w.Ledger.Clock().Now()
	args := gen.ListDueUsagePostingsParams{DueAt: now, RowLimit: usagePostingBatch}
	failed := failures.New("usage postings")
	for {
		due, err := w.DB.GenDirectory().ListDueUsagePostings(ctx, args)
		if err != nil {
			return errors.Join(failed.Err(), err)
		}
		for _, row := range due {
			err := w.DB.RunInMerchantScope(ctx, billing.MerchantID(row.MerchantID), "usage posting", func(ctx context.Context) error {
				_, err := w.Ledger.PostDueUsage(ctx, row.CustomerID, row.Currency, now)
				return err
			})
			// An overflowed total blocks its own account, reported by its
			// incident; the pass goes on and does not fail for it.
			if errors.Is(err, db.ErrUsageTotalOverflow) {
				if w.Log != nil {
					w.Log.WarnContext(ctx, "usage posting refused: total overflow", "merchant", row.MerchantID, "customer", row.CustomerID, "currency", row.Currency, "error", err)
				}
				err = nil
			}
			failed.Add(fmt.Sprintf("%s/%s/%s", row.MerchantID, row.CustomerID, row.Currency), err)
			if ctx.Err() != nil {
				return errors.Join(failed.Err(), ctx.Err())
			}
		}
		if len(due) < usagePostingBatch {
			return failed.Err()
		}
		last := due[len(due)-1]
		args.AfterDueAt, args.AfterMerchantID, args.AfterCustomerID, args.AfterCurrency = &last.DueAt, &last.MerchantID, &last.CustomerID, &last.Currency
	}
}
