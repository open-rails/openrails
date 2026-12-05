package merchantarchive

import (
	"context"

	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
)

// refuseNumbersPastCounter refuses restored invoices numbered past the
// merchant's restored invoice counter: its next invoice would take one of
// their numbers.
func refuseNumbersPastCounter(ctx context.Context, tx pgx.Tx, id billing.MerchantID) error {
	return refuseRowsAs(ctx, tx, id, "integrity", "invoices",
		"number > COALESCE((SELECT last_number FROM billing.invoice_counters WHERE merchant_id = $1), 0)")
}
