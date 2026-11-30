package merchantarchive

import (
	"context"
	"strconv"

	"github.com/jackc/pgx/v5"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
)

// restartInvoiceNumbers puts the next allocation past the restored invoices
// and every value any session has reserved. It runs last: nextval waits on its
// lock until the restore commits.
func restartInvoiceNumbers(ctx context.Context, tx pgx.Tx, q *gen.Queries, id billing.MerchantID) error {
	restored, err := q.HighestRestoredInvoiceNumber(ctx, id.UUID())
	if err != nil || restored == 0 {
		return err
	}
	// Lock the sequence before reading last_value, which counts other
	// sessions' cached reservations. NO CYCLE is its existing mode.
	if _, err := tx.Exec(ctx, "ALTER SEQUENCE billing.invoice_number_seq NO CYCLE"); err != nil {
		return err
	}
	var reserved int64
	if err := tx.QueryRow(ctx, "SELECT last_value FROM billing.invoice_number_seq").Scan(&reserved); err != nil {
		return err
	}
	// Unlike setval, a restart replaces the sequence's storage, so every
	// session drops its cached values at its next nextval.
	_, err = tx.Exec(ctx, "ALTER SEQUENCE billing.invoice_number_seq RESTART WITH "+strconv.FormatInt(max(restored, reserved)+1, 10))
	return err
}
