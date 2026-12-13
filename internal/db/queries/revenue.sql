-- Revenue's facts on invoice lines: the service a paid line sells, set by
-- fulfilment, and an early end, set by the end hooks. Revenue itself is
-- computed on read (internal/modules/ledger).

-- name: SetInvoiceLineService :execrows
-- Records the service a paid line sells, once, and the access window that
-- serves it when the line does not name it yet: its end hooks find the line
-- by it.
UPDATE billing.invoice_lines
SET service_starts_at = sqlc.arg(starts_at)::timestamptz, service_ends_at = sqlc.arg(ends_at)::timestamptz,
    service_ended_at = CASE WHEN sqlc.narg(ended_at)::timestamptz < sqlc.arg(ends_at)::timestamptz
        THEN GREATEST(sqlc.narg(ended_at)::timestamptz, sqlc.arg(starts_at)::timestamptz) END,
    product_access_id = COALESCE(product_access_id, sqlc.narg(product_access_id)::uuid)
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid AND service_starts_at IS NULL;

-- name: EndSubscriptionLines :exec
-- A subscription that ended early ends the service of its lines still
-- serving then: only ever earlier.
UPDATE billing.invoice_lines
SET service_ended_at = GREATEST(sqlc.arg(ended_at)::timestamptz, service_starts_at)
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND subscription_id = sqlc.arg(subscription_id)::uuid
  AND service_starts_at IS NOT NULL AND service_ends_at > sqlc.arg(ended_at)::timestamptz
  AND (service_ended_at IS NULL OR service_ended_at > GREATEST(sqlc.arg(ended_at)::timestamptz, service_starts_at));

-- name: EndInvoiceSubscriptionLines :exec
-- The same for lines that name their subscription only on their invoice.
UPDATE billing.invoice_lines l
SET service_ended_at = GREATEST(sqlc.arg(ended_at)::timestamptz, l.service_starts_at)
FROM billing.invoices i
WHERE i.merchant_id = sqlc.arg(merchant_id)::uuid AND i.subscription_id = sqlc.arg(subscription_id)::uuid
  AND i.origin = 'subscription'
  AND l.merchant_id = i.merchant_id AND l.invoice_id = i.id AND l.subscription_id IS NULL
  AND l.service_starts_at IS NOT NULL AND l.service_ends_at > sqlc.arg(ended_at)::timestamptz
  AND (l.service_ended_at IS NULL OR l.service_ended_at > GREATEST(sqlc.arg(ended_at)::timestamptz, l.service_starts_at));

-- name: EndAccessLines :exec
-- An access window revoked or deleted early ends the service of the lines
-- that sold it: only ever earlier.
UPDATE billing.invoice_lines
SET service_ended_at = GREATEST(sqlc.arg(ended_at)::timestamptz, service_starts_at)
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND product_access_id = sqlc.arg(product_access_id)::uuid
  AND service_starts_at IS NOT NULL AND service_ends_at > sqlc.arg(ended_at)::timestamptz
  AND (service_ended_at IS NULL OR service_ended_at > GREATEST(sqlc.arg(ended_at)::timestamptz, service_starts_at));

-- name: EndSubscriptionProductLines :exec
-- An immediate item removal with access revoked ends the service of that
-- product's lines on the subscription: only ever earlier.
UPDATE billing.invoice_lines l
SET service_ended_at = GREATEST(sqlc.arg(ended_at)::timestamptz, l.service_starts_at)
FROM billing.invoices i
WHERE i.merchant_id = sqlc.arg(merchant_id)::uuid
  AND l.merchant_id = i.merchant_id AND l.invoice_id = i.id
  AND COALESCE(l.subscription_id, i.subscription_id) = sqlc.arg(subscription_id)::uuid
  AND l.product_id = sqlc.arg(product_id)::uuid
  AND l.service_starts_at IS NOT NULL AND l.service_ends_at > sqlc.arg(ended_at)::timestamptz
  AND (l.service_ended_at IS NULL OR l.service_ended_at > GREATEST(sqlc.arg(ended_at)::timestamptz, l.service_starts_at));

-- name: EndPaymentInvoiceLines :exec
-- A refunded payment whose access is revoked ends the service of its invoice
-- lines still serving then: only ever earlier.
UPDATE billing.invoice_lines l
SET service_ended_at = GREATEST(sqlc.arg(ended_at)::timestamptz, l.service_starts_at)
FROM billing.invoices i
WHERE i.merchant_id = sqlc.arg(merchant_id)::uuid
  AND l.merchant_id = i.merchant_id AND l.invoice_id = i.id
  AND (i.payment_id = sqlc.arg(payment_id)::uuid
       OR EXISTS (SELECT 1 FROM billing.payments p
                  WHERE p.merchant_id = i.merchant_id AND p.id = sqlc.arg(payment_id)::uuid
                    AND p.invoice_id = i.id AND p.deleted_at IS NULL))
  AND l.service_starts_at IS NOT NULL AND l.service_ends_at > sqlc.arg(ended_at)::timestamptz
  AND (l.service_ended_at IS NULL OR l.service_ended_at > GREATEST(sqlc.arg(ended_at)::timestamptz, l.service_starts_at));

-- name: ListInvoiceReceipts :many
-- The payments that brought an invoice money: positive charges that moved it at
-- a rail or were received outside OpenRails, the invoice's own payment first,
-- then by when each was taken.
SELECT p.* FROM billing.payments p
JOIN billing.invoices o ON o.merchant_id = p.merchant_id AND o.id = p.invoice_id
WHERE p.merchant_id = sqlc.arg(merchant_id)::uuid AND p.invoice_id = sqlc.arg(invoice_id)::uuid
  AND p.amount > 0 AND p.reversal_kind IS NULL AND p.deleted_at IS NULL
ORDER BY COALESCE(p.id = o.payment_id, false) DESC, p.occurred_at, p.id;

-- name: GetPurchaseAccessByPayment :one
-- The access a payment bought of a product, once its grant exists.
SELECT * FROM billing.product_access
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND payment_id = sqlc.arg(payment_id)::uuid
  AND product_id = sqlc.arg(product_id)::uuid AND source_type = 'purchase' AND deleted_at IS NULL
ORDER BY starts_at, id
LIMIT 1;

-- name: ListProductAccessEnds :many
-- Access windows' ends, deleted ones included: what their schedules follow.
SELECT id, revoked_at, deleted_at, ends_at FROM billing.product_access
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = ANY(sqlc.arg(ids)::uuid[])
ORDER BY id;
