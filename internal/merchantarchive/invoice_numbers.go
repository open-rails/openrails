package merchantarchive

import (
	"context"
	"errors"
	"math"
	"strconv"

	"github.com/jackc/pgx/v5"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
)

// restartInvoiceNumbers puts the next allocation past the restored invoices
// and the values PostgreSQL has already allocated anywhere in this schema.
func restartInvoiceNumbers(ctx context.Context, tx pgx.Tx, q *gen.Queries, id billing.MerchantID) error {
	restored, err := q.HighestRestoredInvoiceNumber(ctx, id.UUID())
	if err != nil || restored == 0 {
		return err
	}
	// Take the sequence's DDL lock before reading last_value, which includes
	// numbers reserved by other sessions. NO CYCLE preserves its existing mode.
	if _, err := tx.Exec(ctx, "ALTER SEQUENCE billing.invoice_number_seq NO CYCLE"); err != nil {
		return err
	}
	var reserved int64
	if err := tx.QueryRow(ctx, "SELECT last_value FROM billing.invoice_number_seq").Scan(&reserved); err != nil {
		return err
	}
	floor := max(restored, reserved)
	if floor == math.MaxInt64 {
		return errors.New("restore cannot allocate an invoice number beyond the invoice sequence limit")
	}
	// A transactional restart also invalidates existing backend caches.
	_, err = tx.Exec(ctx, "ALTER SEQUENCE billing.invoice_number_seq RESTART WITH "+strconv.FormatInt(floor+1, 10))
	return err
}
