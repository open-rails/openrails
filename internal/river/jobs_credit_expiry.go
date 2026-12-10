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
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/modules/ledger"
	"github.com/open-rails/openrails/internal/shared/apperr"
)

const (
	KindCreditExpiry  = "openrails.credit_expiry"
	creditExpiryBatch = 200
)

// CreditExpiryWorker scans elapsed grant deadlines with unspent credit, a
// credit allowance's ledger.AllowanceFoldDelay after its window ends, so the
// window's late usage still draws it. A failed balance stays due while the
// pass continues to other balances.
type CreditExpiryWorker struct {
	DB     *db.DB
	Ledger *ledger.Service
	Log    *slog.Logger
}

func (w CreditExpiryWorker) DueBy(ctx context.Context, at time.Time) (bool, error) {
	return w.DB.GenDirectory().CreditExpiryDueBy(ctx, gen.CreditExpiryDueByParams{Now: at, AllowanceNow: at.Add(-ledger.AllowanceFoldDelay)})
}

func (w CreditExpiryWorker) Pass(ctx context.Context) error {
	now := workerNow(w.Ledger.Clock())
	args := gen.ListDueCreditExpiriesParams{Now: now, AllowanceNow: now.Add(-ledger.AllowanceFoldDelay), RowLimit: creditExpiryBatch}
	type balance struct {
		merchant, customer uuid.UUID
		currency           string
	}
	seen := map[balance]bool{}
	failed := apperr.NewTally("credit expiries")
	for {
		due, err := w.DB.GenDirectory().ListDueCreditExpiries(ctx, args)
		if err != nil {
			return errors.Join(failed.Err(), err)
		}
		for _, row := range due {
			if err := ctx.Err(); err != nil {
				return errors.Join(failed.Err(), err)
			}
			key := balance{row.MerchantID, row.CustomerID, row.Currency}
			if seen[key] {
				continue
			}
			seen[key] = true
			err := w.DB.RunInMerchantScope(ctx, billing.MerchantID(row.MerchantID), "credit expiry", func(ctx context.Context) error {
				return w.DB.MerchantTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
					return w.Ledger.ExpireWalletGrantsInTx(ctx, w.DB.NewWithPgxTx(tx), billing.CustomerID(row.CustomerID), row.Currency, now)
				})
			})
			// A lapse waiting on usage past what OpenRails counts keeps its
			// grant, reported by its incident; the pass goes on.
			if errors.Is(err, db.ErrUsageTotalOverflow) {
				if w.Log != nil {
					w.Log.WarnContext(ctx, "credit expiry waits: usage total overflow", "merchant", row.MerchantID, "customer", row.CustomerID, "currency", row.Currency, "error", err)
				}
				err = nil
			}
			failed.Add(fmt.Sprintf("%s/%s/%s", row.MerchantID, row.CustomerID, row.Currency), err)
		}
		if len(due) < creditExpiryBatch {
			return failed.Err()
		}
		last := due[len(due)-1]
		args.AfterAt, args.AfterMerchantID, args.AfterID = &last.ExpiresAt, &last.MerchantID, &last.ID
	}
}
