package merchantarchive

import (
	"context"

	"github.com/jackc/pgx/v5"
	"github.com/open-rails/openrails/billing"
)

// Provider identity is financial history. Schema foreign keys retain the rows;
// these checks also bind each payment and invoice to its customer's book.
var providerBillReferenceChecks = []rowCheck{
	{"invoices", `(collection_owner<>'engine' AND psp_id IS NULL)
 OR (payment_id IS NOT NULL AND NOT EXISTS (SELECT 1 FROM billing.payments p
 WHERE p.merchant_id=$1 AND p.id=invoices.payment_id AND p.invoice_id=invoices.id
 AND p.customer_id=invoices.customer_id AND p.currency=invoices.currency))`},
}

func validateProviderBillReferences(ctx context.Context, tx pgx.Tx, id billing.MerchantID) error {
	for _, check := range providerBillReferenceChecks {
		if err := refuseRows(ctx, tx, id, check.table, check.predicate); err != nil {
			return err
		}
	}
	return nil
}
