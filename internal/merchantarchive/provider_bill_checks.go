package merchantarchive

import (
	"context"

	"github.com/jackc/pgx/v5"
	"github.com/open-rails/openrails/billing"
)

// Provider identity is financial history. Schema foreign keys retain the rows;
// these checks also bind their frozen JSON and customer to the same merchant book.
var providerBillReferenceChecks = []rowCheck{
	{"invoices", `(collection_owner<>'engine' AND psp_id IS NULL)
 OR (payment_id IS NOT NULL AND NOT EXISTS (SELECT 1 FROM billing.payments p
 WHERE p.merchant_id=$1 AND p.id=invoices.payment_id AND p.invoice_id=invoices.id
 AND p.customer_id=invoices.customer_id AND p.currency=invoices.currency))`},
	{"provider_schedules", `NOT EXISTS (SELECT 1 FROM billing.subscriptions s WHERE s.merchant_id=$1
 AND s.id=provider_schedules.subscription_id AND s.customer_id=provider_schedules.customer_id AND s.psp_id=provider_schedules.psp_id)
 OR (initial_invoice_id IS NOT NULL AND NOT EXISTS (SELECT 1 FROM billing.invoices o WHERE o.merchant_id=$1 AND o.id=provider_schedules.initial_invoice_id
 AND o.customer_id=provider_schedules.customer_id AND o.psp_id=provider_schedules.psp_id
 AND o.collection_owner=accepted_bill->>'Owner' AND o.currency=accepted_bill->>'Currency'))
 OR subscription_id::text IS DISTINCT FROM accepted_bill->>'SubscriptionID'
 OR customer_id::text IS DISTINCT FROM accepted_bill->>'CustomerID' OR psp_id::text IS DISTINCT FROM accepted_bill->>'PSPID'
 OR EXISTS (SELECT 1 FROM jsonb_array_elements(CASE WHEN jsonb_typeof(accepted_bill->'Lines')='array' THEN accepted_bill->'Lines' ELSE '[]'::jsonb END) x(line)
 WHERE NOT EXISTS (SELECT 1 FROM billing.prices p JOIN billing.products pr ON pr.merchant_id=$1 AND pr.id=p.product_id
 WHERE p.merchant_id=$1 AND p.id::text=x.line->>'PriceID' AND pr.id::text=x.line->>'ProductID'))`},
}

func validateProviderBillReferences(ctx context.Context, tx pgx.Tx, id billing.MerchantID) error {
	for _, check := range providerBillReferenceChecks {
		if err := refuseRows(ctx, tx, id, check.table, check.predicate); err != nil {
			return err
		}
	}
	return nil
}
