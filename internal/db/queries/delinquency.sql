-- Arrears delinquency, computed from usage invoices (internal/modules/delinquency):
-- the overdue invoices it is read from, the inputs of each customer's policy,
-- and the customers time may have moved since the last passes.

-- name: ListCustomerOverdueUsageInvoices :many
-- One customer's usage invoices in a currency still owed at at and due before
-- it, oldest first: admission's one indexed read (invoices_usage_open_idx).
SELECT o.id, o.due_at::timestamptz AS due_at, (o.total - o.amount_paid)::bigint AS due, o.status, o.created_at
FROM billing.invoices o
WHERE o.merchant_id = sqlc.arg(merchant_id)::uuid AND o.customer_id = sqlc.arg(customer_id)::uuid
  AND o.currency = sqlc.arg(currency)::text
  AND o.origin = 'usage' AND o.status = 'open' AND o.amount_paid < o.total
  AND o.due_at < sqlc.arg(at)::timestamptz
ORDER BY o.due_at, o.id;

-- name: ListOverdueUsageInvoices :many
-- The usage invoices still owed at at and due before it, of the named
-- customers or, with customer_ids NULL, of every customer: at most the
-- merchant's receivables past due.
SELECT o.customer_id, o.currency, o.id, o.due_at::timestamptz AS due_at, (o.total - o.amount_paid)::bigint AS due, o.status, o.created_at
FROM billing.invoices o
WHERE o.merchant_id = sqlc.arg(merchant_id)::uuid
  AND (sqlc.narg(customer_ids)::uuid[] IS NULL OR o.customer_id = ANY(sqlc.narg(customer_ids)::uuid[]))
  AND o.origin = 'usage' AND o.status = 'open' AND o.amount_paid < o.total
  AND o.due_at < sqlc.arg(at)::timestamptz
ORDER BY o.customer_id, o.currency, o.due_at, o.id;

-- name: ListOverdueUsageMerchants :many
-- CROSS-MERCHANT: the merchants owed an open usage invoice past its due date.
SELECT m.id FROM billing.merchants m
WHERE m.deleted_at IS NULL
  AND EXISTS (SELECT 1 FROM billing.invoices o
              WHERE o.merchant_id = m.id AND o.status = 'open' AND o.payment_status <> 'processing' AND o.due_at < sqlc.arg(now)::timestamptz AND o.origin = 'usage')
ORDER BY m.id;

-- name: ListDelinquencyCandidates :many
-- The customers and currencies of the merchant's open usage invoices due in
-- any window (lo, hi]: those whose delinquency time may have moved in it, by
-- an invoice falling due or a grace window running out
-- (invoices_due_at_open_idx).
SELECT DISTINCT o.customer_id, o.currency
FROM unnest(sqlc.arg(lo)::timestamptz[], sqlc.arg(hi)::timestamptz[]) AS w (lo, hi)
JOIN billing.invoices o ON o.merchant_id = sqlc.arg(merchant_id)::uuid AND o.status = 'open' AND o.payment_status <> 'processing' AND o.due_at IS NOT NULL
  AND o.due_at > w.lo AND o.due_at <= w.hi
WHERE o.origin = 'usage' AND o.amount_paid < o.total
ORDER BY o.customer_id, o.currency;

-- name: ListCustomerDelinquencyTerms :many
-- The named customers' own delinquency grace and floor, by currency.
SELECT customer_id, currency, delinquency_grace_days, delinquency_floor
FROM billing.receivables
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = ANY(sqlc.arg(customer_ids)::uuid[])
  AND (delinquency_grace_days IS NOT NULL OR delinquency_floor IS NOT NULL)
ORDER BY customer_id, currency;

-- name: ListDelinquencyGraceDays :many
-- Every grace a customer of the merchant has of its own.
SELECT DISTINCT delinquency_grace_days::int AS grace_days
FROM billing.receivables
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND delinquency_grace_days IS NOT NULL
ORDER BY 1;
