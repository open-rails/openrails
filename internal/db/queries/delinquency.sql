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
  AND o.origin = 'usage' AND o.status IN ('open', 'processing') AND o.amount_paid < o.total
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
  AND o.origin = 'usage' AND o.status IN ('open', 'processing') AND o.amount_paid < o.total
  AND o.due_at < sqlc.arg(at)::timestamptz
ORDER BY o.customer_id, o.currency, o.due_at, o.id;

-- name: ListCustomerPolicyInputs :many
-- What binds each named customer's billing policy in its currency, settings
-- or not.
SELECT c.id AS customer_id, COALESCE(k.currency, '')::text AS currency, c.billing_policy, ms.tier, COALESCE(pt.net_paid_amount, 0)::bigint AS net_paid_amount, pt.first_paid_at, pt.earned_tier,
    (pt.customer_id IS NOT NULL AND pt.earned_tier IS NULL)::boolean AS tier_waiting
FROM unnest(sqlc.arg(customer_ids)::uuid[], sqlc.arg(currencies)::text[]) AS k (customer_id, currency)
JOIN billing.customers c ON c.merchant_id = sqlc.arg(merchant_id)::uuid AND c.id = k.customer_id
LEFT JOIN billing.money_settings ms ON ms.merchant_id = c.merchant_id AND ms.customer_id = c.id AND ms.currency = k.currency
LEFT JOIN billing.customer_paid_totals pt ON pt.merchant_id = c.merchant_id AND pt.customer_id = c.id AND pt.currency = k.currency;

-- name: ListOverdueUsageMerchants :many
-- CROSS-MERCHANT: the merchants owed an open usage invoice past its due date.
SELECT m.id FROM billing.merchants m
WHERE EXISTS (SELECT 1 FROM billing.invoices o
              WHERE o.merchant_id = m.id AND o.status = 'open' AND o.due_at < sqlc.arg(now)::timestamptz AND o.origin = 'usage')
ORDER BY m.id;

-- name: ListDelinquencyCandidates :many
-- The customers and currencies of the merchant's open usage invoices due in
-- any window (lo, hi]: those whose delinquency time may have moved in it, by
-- an invoice falling due or a grace window running out
-- (invoices_due_at_open_idx).
SELECT DISTINCT o.customer_id, o.currency
FROM unnest(sqlc.arg(lo)::timestamptz[], sqlc.arg(hi)::timestamptz[]) AS w (lo, hi)
JOIN billing.invoices o ON o.merchant_id = sqlc.arg(merchant_id)::uuid AND o.status = 'open' AND o.due_at IS NOT NULL
  AND o.due_at > w.lo AND o.due_at <= w.hi
WHERE o.origin = 'usage' AND o.amount_paid < o.total
ORDER BY o.customer_id, o.currency;
