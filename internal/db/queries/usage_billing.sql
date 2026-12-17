-- name: EnsureUsageBillingAccount :one
-- The account bills at its next bill date and is due no later. One without
-- a billing mode is billed in arrears. Its anchor stays the customer's own,
-- none to follow the merchant's billing day.
INSERT INTO billing.receivables AS a (merchant_id, customer_id, currency, billing_mode,
    usage_next_bill_at, usage_period_starts_at, usage_due_at, created_at, updated_at)
VALUES (sqlc.arg(merchant_id), sqlc.arg(customer_id), sqlc.arg(currency), 'arrears',
    sqlc.arg(next_bill_at)::timestamptz, sqlc.arg(period_starts_at)::timestamptz, sqlc.arg(next_bill_at)::timestamptz,
    sqlc.arg(now)::timestamptz, sqlc.arg(now)::timestamptz)
ON CONFLICT (merchant_id, customer_id, currency) DO UPDATE SET
    billing_mode = COALESCE(a.billing_mode, EXCLUDED.billing_mode),
    usage_period_starts_at = CASE WHEN a.usage_next_bill_at IS NULL
        THEN GREATEST(a.usage_period_starts_at, EXCLUDED.usage_period_starts_at) ELSE a.usage_period_starts_at END,
    usage_next_bill_at = COALESCE(a.usage_next_bill_at, EXCLUDED.usage_next_bill_at),
    usage_due_at = LEAST(a.usage_due_at, COALESCE(a.usage_next_bill_at, EXCLUDED.usage_next_bill_at))
RETURNING *;

-- name: UpdateUsageBillingAccount :exec
UPDATE billing.receivables SET
    usage_billing_anchor = CASE WHEN sqlc.arg(set_anchor)::boolean THEN sqlc.narg(anchor)::timestamptz ELSE usage_billing_anchor END,
    usage_next_bill_at = CASE WHEN sqlc.arg(set_anchor)::boolean AND sqlc.narg(anchor)::timestamptz IS DISTINCT FROM usage_billing_anchor
        THEN sqlc.narg(next_bill_at)::timestamptz ELSE usage_next_bill_at END,
    usage_due_at = CASE WHEN sqlc.arg(set_anchor)::boolean AND sqlc.narg(anchor)::timestamptz IS DISTINCT FROM usage_billing_anchor
        THEN LEAST(usage_due_at, sqlc.narg(next_bill_at)::timestamptz) ELSE usage_due_at END,
    usage_minimum_invoice_amount = CASE WHEN sqlc.arg(set_minimum)::boolean THEN sqlc.narg(minimum_invoice_amount)::bigint ELSE usage_minimum_invoice_amount END,
    usage_collection_threshold = CASE WHEN sqlc.arg(set_collection_threshold)::boolean THEN sqlc.narg(collection_threshold)::bigint ELSE usage_collection_threshold END,
    delinquency_grace_days = CASE WHEN sqlc.arg(set_delinquency_grace_days)::boolean THEN sqlc.narg(delinquency_grace_days)::int ELSE delinquency_grace_days END,
    delinquency_floor = CASE WHEN sqlc.arg(set_delinquency_floor)::boolean THEN sqlc.narg(delinquency_floor)::bigint ELSE delinquency_floor END,
    updated_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = sqlc.arg(customer_id)::uuid AND currency = sqlc.arg(currency)::text;

-- name: InheritReceivableCreditLimit :exec
UPDATE billing.receivables SET credit_limit = NULL, updated_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = sqlc.arg(customer_id)::uuid AND currency = sqlc.arg(currency)::text;

-- name: PullUsageDue :exec
-- Checks the account at once: its due date moves to now, written only when
-- it was later.
UPDATE billing.receivables SET usage_due_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = sqlc.arg(customer_id)::uuid AND currency = sqlc.arg(currency)::text
  AND (usage_due_at IS NULL OR usage_due_at > sqlc.arg(now)::timestamptz);

-- name: ListDueUsageAccounts :many
-- CROSS-MERCHANT: the usage accounts due now, in due order. An idle pass reads
-- no row.
SELECT merchant_id, customer_id, currency, usage_due_at::timestamptz AS usage_due_at
FROM billing.receivables
WHERE usage_due_at <= sqlc.arg(now)::timestamptz
  AND (sqlc.narg(after_at)::timestamptz IS NULL
       OR (usage_due_at, merchant_id, customer_id, currency)
          > (sqlc.narg(after_at)::timestamptz, sqlc.narg(after_merchant_id)::uuid, sqlc.narg(after_customer_id)::uuid, sqlc.narg(after_currency)::text))
ORDER BY usage_due_at, merchant_id, customer_id, currency
LIMIT sqlc.arg(row_limit)::int;

-- name: MarkUsageAccountsDue :exec
-- The merchant's usage terms changed: each of its accounts in a configured
-- currency whose arrears reach the resulting collection threshold with enough
-- unbilled to bill, or with unbilled charges and no bill date, is checked on
-- the next pass. Its arrears are what it owes and its pending usage beyond
-- its balance; what is unbilled, its draft usage invoice's due and that
-- pending usage. accounts holds each account's effective threshold and
-- pending usage, bound by money.MarkUsageAccountsDue.
WITH s AS (
    SELECT m.merchant_id, m.customer_id, m.currency, m.usage_next_bill_at, m.usage_minimum_invoice_amount, a.effective_threshold, m.amount_due AS owed,
        GREATEST(a.pending - COALESCE((SELECT w.balance FROM billing.credit_balances w
            WHERE w.merchant_id = m.merchant_id AND w.customer_id = m.customer_id AND w.currency = m.currency), 0), 0) AS pending,
        (SELECT COALESCE(sum(i.total - i.amount_paid), 0) FROM billing.invoices i
            WHERE i.merchant_id = m.merchant_id AND i.customer_id = m.customer_id AND i.currency = m.currency
              AND i.origin = 'usage' AND i.status = 'draft') AS drafted
    FROM jsonb_to_recordset(sqlc.arg(accounts)::jsonb) AS a(customer_id uuid, currency text, effective_threshold bigint, pending bigint)
    JOIN billing.receivables m ON m.merchant_id = sqlc.arg(merchant_id)::uuid AND m.customer_id = a.customer_id AND m.currency = a.currency
)
UPDATE billing.receivables m SET usage_due_at = LEAST(m.usage_due_at, sqlc.arg(now)::timestamptz)
FROM s
WHERE m.merchant_id = s.merchant_id AND m.customer_id = s.customer_id AND m.currency = s.currency AND (
    (s.owed + s.pending >= s.effective_threshold
        AND s.owed + s.pending > 0
        AND s.owed + s.pending >= COALESCE(s.usage_minimum_invoice_amount,(sqlc.arg(minimums)::jsonb->>s.currency)::bigint,0)
        AND s.drafted + s.pending >= GREATEST(1,COALESCE(s.usage_minimum_invoice_amount,(sqlc.arg(minimums)::jsonb->>s.currency)::bigint,0))) OR
    (s.usage_next_bill_at IS NULL AND s.drafted + s.pending > 0));

-- name: RebuildUsageDue :exec
-- A restored merchant's usage accounts are due again: at the due date they
-- were exported with, their bill date if sooner, or at once with a draft
-- that has something due and no bill date.
UPDATE billing.receivables s SET usage_due_at = LEAST(s.usage_due_at, s.usage_next_bill_at,
    CASE WHEN s.usage_next_bill_at IS NULL AND EXISTS (SELECT 1 FROM billing.invoices i
        WHERE i.merchant_id = s.merchant_id AND i.customer_id = s.customer_id AND i.currency = s.currency
          AND i.origin = 'usage' AND i.status = 'draft' AND i.amount_paid < i.total) THEN sqlc.arg(now)::timestamptz END)
WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid
  AND (s.usage_due_at IS NOT NULL OR s.usage_next_bill_at IS NOT NULL OR EXISTS (SELECT 1 FROM billing.invoices i
      WHERE i.merchant_id = s.merchant_id AND i.customer_id = s.customer_id AND i.currency = s.currency
        AND i.origin = 'usage' AND i.status = 'draft' AND i.amount_paid < i.total));

-- name: CompleteUsageBillingCheck :exec
-- A check done: the account is next due at its bill date, null with nothing
-- pending; a scheduled bill that ran starts the next period.
UPDATE billing.receivables SET
    usage_next_bill_at = sqlc.narg(next_bill_at)::timestamptz, usage_due_at = sqlc.narg(due_at)::timestamptz,
    usage_period_starts_at = COALESCE(sqlc.narg(period_starts_at)::timestamptz, usage_period_starts_at),
    updated_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = sqlc.arg(customer_id)::uuid AND currency = sqlc.arg(currency)::text;

-- name: ListCustomerUsageBilling :many
SELECT customer_id, currency, usage_billing_anchor, usage_next_bill_at, usage_minimum_invoice_amount,
    usage_collection_threshold, delinquency_grace_days, delinquency_floor
FROM billing.receivables
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = ANY(sqlc.arg(customer_ids)::uuid[])
    AND (usage_period_starts_at IS NOT NULL OR usage_billing_anchor IS NOT NULL OR usage_minimum_invoice_amount IS NOT NULL
        OR usage_collection_threshold IS NOT NULL OR delinquency_grace_days IS NOT NULL OR delinquency_floor IS NOT NULL)
ORDER BY customer_id, currency;

-- name: LockUsagePolicy :exec
SELECT pg_advisory_lock(hashtext(current_database()),hashtext(sqlc.arg(policy_key)::text));

-- name: LockMerchantConfigurationShared :exec
SELECT pg_advisory_lock_shared(hashtext(current_database()),hashtext(sqlc.arg(lock_key)::text));

-- name: GetUsagePriorPeriod :one
-- The latest pricing period the account recorded usage in that started
-- before before: where usage dated before its current period belongs.
SELECT period_starts_at, period_ends_at FROM billing.usage_totals
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = sqlc.arg(customer_id)::uuid AND currency = sqlc.arg(currency)::text
  AND period_starts_at < sqlc.arg(before)::timestamptz
ORDER BY period_starts_at DESC, period_ends_at DESC
LIMIT 1;

-- name: ListAccountPolicyInputs :many
-- The own credit terms of the merchant's accounts with settings in the
-- currencies (or one customer's).
SELECT s.customer_id, s.currency, s.credit_limit, s.usage_minimum_invoice_amount, s.usage_collection_threshold
FROM billing.receivables s
WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid AND s.currency = ANY(sqlc.arg(currencies)::text[])
  AND s.billing_mode IS NOT NULL
  AND (sqlc.narg(customer_id)::uuid IS NULL OR s.customer_id = sqlc.narg(customer_id)::uuid)
ORDER BY s.customer_id, s.currency;
