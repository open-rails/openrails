package ledger

import (
	"context"
	"errors"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/internal/db/gen"
)

// amountDue is what the customer owes in currency, its receivable's
// amount_due, read in one row: the only exposure source. Nothing is owed in
// a merchant's unit.
func amountDue(ctx context.Context, q *gen.Queries, merchantID, customer uuid.UUID, currency string) (int64, error) {
	if IsMerchantUnit(currency) {
		return 0, nil
	}
	row, err := q.GetReceivable(ctx, gen.GetReceivableParams{MerchantID: merchantID, CustomerID: customer, Currency: currency})
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, nil
	}
	return row.AmountDue, err
}
