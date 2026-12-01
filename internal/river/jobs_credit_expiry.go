package riverjobs

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	identity "github.com/open-rails/openrails/internal/billingidentity"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/failures"
	"github.com/open-rails/openrails/internal/modules/money"
)

const (
	KindCreditExpiry  = "openrails.credit_expiry"
	creditExpiryBatch = 200
)

// CreditExpiryWorker scans elapsed lot deadlines with unspent credit. A
// failed balance stays due while the pass continues to other balances.
type CreditExpiryWorker struct {
	DB    *db.DB
	Money *money.MoneyService
	Log   *slog.Logger
}

func (w CreditExpiryWorker) DueBy(ctx context.Context, at time.Time) (bool, error) {
	return w.DB.GenDirectory().CreditExpiryDueBy(ctx, at)
}

func (w CreditExpiryWorker) Pass(ctx context.Context) error {
	now := workerNow(w.Money.Clock())
	args := gen.ListDueCreditExpiriesParams{Now: now, RowLimit: creditExpiryBatch}
	type balance struct {
		merchant, customer uuid.UUID
		currency           string
	}
	seen := map[balance]bool{}
	failed := failures.New("credit expiries")
	for {
		due, err := w.DB.GenDirectory().ListDueCreditExpiries(ctx, args)
		if err != nil {
			return errors.Join(failed.Err(), err)
		}
		for _, row := range due {
			if err := ctx.Err(); err != nil {
				return errors.Join(failed.Err(), err)
			}
			key := balance{row.MerchantID, row.CustomerID, row.Unit}
			if seen[key] {
				continue
			}
			seen[key] = true
			err := w.DB.RunInMerchantScope(ctx, billing.MerchantID(row.MerchantID), "credit expiry", func(ctx context.Context) error {
				return w.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
					return w.Money.ExpireCreditLotsInTx(ctx, w.DB.NewWithPgxTx(tx), identity.CustomerID(row.CustomerID), row.Unit, now)
				})
			})
			failed.Add(fmt.Sprintf("%s/%s/%s", row.MerchantID, row.CustomerID, row.Unit), err)
		}
		if len(due) < creditExpiryBatch {
			return failed.Err()
		}
		last := due[len(due)-1]
		args.AfterAt, args.AfterMerchantID, args.AfterID = &last.ExpiresAt, &last.MerchantID, &last.ID
	}
}
