-- name: EnsureUsageBillingAccount :one
-- The account bills at its next bill date and is due no later.
INSERT INTO billing.money_settings (merchant_id, customer_id, currency, billing_mode,
    usage_billing_anchor, usage_next_bill_at, usage_due_at, created_at, updated_at)
VALUES (sqlc.arg(merchant_id), sqlc.arg(customer_id), sqlc.arg(currency), 'arrears',
    sqlc.arg(anchor)::timestamptz, sqlc.arg(next_bill_at)::timestamptz, sqlc.arg(next_bill_at)::timestamptz,
    sqlc.arg(now)::timestamptz, sqlc.arg(now)::timestamptz)
ON CONFLICT (merchant_id, customer_id, currency) DO UPDATE SET
    usage_billing_anchor = COALESCE(billing.money_settings.usage_billing_anchor, EXCLUDED.usage_billing_anchor),
    usage_next_bill_at = COALESCE(billing.money_settings.usage_next_bill_at, EXCLUDED.usage_next_bill_at),
    usage_due_at = LEAST(billing.money_settings.usage_due_at, COALESCE(billing.money_settings.usage_next_bill_at, EXCLUDED.usage_next_bill_at))
RETURNING *;

-- name: UpdateUsageBillingAccount :exec
UPDATE billing.money_settings SET
    usage_billing_anchor = CASE WHEN sqlc.arg(set_anchor)::boolean THEN sqlc.narg(anchor)::timestamptz ELSE usage_billing_anchor END,
    usage_next_bill_at = CASE WHEN sqlc.arg(set_anchor)::boolean THEN sqlc.narg(next_bill_at)::timestamptz ELSE usage_next_bill_at END,
    usage_due_at = CASE WHEN sqlc.arg(set_anchor)::boolean THEN LEAST(usage_due_at, sqlc.narg(next_bill_at)::timestamptz) ELSE usage_due_at END,
    usage_minimum_invoice_amount = CASE WHEN sqlc.arg(set_minimum)::boolean THEN sqlc.narg(minimum_invoice_amount)::bigint ELSE usage_minimum_invoice_amount END,
    updated_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = sqlc.arg(customer_id)::uuid AND currency = sqlc.arg(currency)::text;

-- name: InheritMoneyAccountCreditLimit :exec
UPDATE billing.money_settings SET credit_limit_override = false, updated_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = sqlc.arg(customer_id)::uuid AND currency = sqlc.arg(currency)::text;

-- name: FlagUsageCollectionDue :exec
-- Bill the period so far at once, whatever the threshold.
UPDATE billing.money_settings SET usage_collection_due = true, usage_due_at = LEAST(usage_due_at, sqlc.arg(now)::timestamptz)
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = sqlc.arg(customer_id)::uuid AND currency = sqlc.arg(currency)::text;

-- name: ListDueUsageAccounts :many
-- CROSS-MERCHANT: the usage accounts due now, in due order. An idle pass reads
-- no row.
SELECT merchant_id, customer_id, currency, usage_due_at::timestamptz AS usage_due_at
FROM billing.money_settings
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
-- the next pass. accounts holds each account's effective threshold, bound by
-- money.MarkUsageAccountsDue.
WITH s AS (
    SELECT m.merchant_id, m.customer_id, m.currency, m.usage_next_bill_at, m.usage_minimum_invoice_amount, a.effective_threshold,
        (SELECT COALESCE(max(i.owed_through_at), '-infinity'::timestamptz) FROM billing.invoices i
            WHERE i.merchant_id = m.merchant_id AND i.customer_id = m.customer_id AND i.currency = m.currency AND i.origin = 'usage') AS owed_through_at
    FROM jsonb_to_recordset(sqlc.arg(accounts)::jsonb) AS a(customer_id uuid, currency text, effective_threshold bigint)
    JOIN billing.money_settings m ON m.merchant_id = sqlc.arg(merchant_id)::uuid AND m.customer_id = a.customer_id AND m.currency = a.currency
)
UPDATE billing.money_settings m SET usage_due_at = LEAST(m.usage_due_at, sqlc.arg(now)::timestamptz)
FROM s
WHERE m.merchant_id = s.merchant_id AND m.customer_id = s.customer_id AND m.currency = s.currency AND (
    EXISTS (SELECT 1 FROM billing.balances ar
        WHERE ar.merchant_id=s.merchant_id AND ar.customer_id=s.customer_id AND ar.currency=s.currency
        AND ar.owed >= s.effective_threshold
        AND ar.owed > 0
        AND ar.owed >= COALESCE(s.usage_minimum_invoice_amount,(sqlc.arg(minimums)::jsonb->>s.currency)::bigint,0)
        AND (SELECT COALESCE(SUM(x.owed),0) FROM billing.balance_transactions x
            WHERE x.merchant_id=s.merchant_id AND x.customer_id=s.customer_id AND x.currency=s.currency
            AND x.type IN ('owed_accrual','owed_reopened') AND x.owed > 0 AND x.created_at > s.owed_through_at)
            >= GREATEST(1,COALESCE(s.usage_minimum_invoice_amount,(sqlc.arg(minimums)::jsonb->>s.currency)::bigint,0))) OR
    (s.usage_next_bill_at IS NULL AND EXISTS (SELECT 1 FROM billing.balance_transactions x
        WHERE x.merchant_id=s.merchant_id AND x.customer_id=s.customer_id AND x.currency=s.currency
        AND x.type IN ('owed_accrual','owed_reopened') AND x.owed > 0 AND x.created_at > s.owed_through_at)));

-- name: RebuildUsageDue :exec
-- A restored merchant's usage accounts are due again: at their bill date, or
-- at once when they were due to bill or have unbilled charges and no date.
UPDATE billing.money_settings s SET usage_due_at = CASE
    WHEN s.usage_collection_due THEN sqlc.arg(now)::timestamptz
    WHEN s.usage_next_bill_at IS NOT NULL THEN s.usage_next_bill_at
    ELSE sqlc.arg(now)::timestamptz END
WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid
  AND (s.usage_collection_due OR s.usage_next_bill_at IS NOT NULL OR EXISTS (SELECT 1 FROM billing.balance_transactions x
      WHERE x.merchant_id = s.merchant_id AND x.customer_id = s.customer_id AND x.currency = s.currency
        AND x.type IN ('owed_accrual', 'owed_reopened') AND x.owed > 0
        AND x.created_at > (SELECT COALESCE(max(i.owed_through_at), '-infinity'::timestamptz) FROM billing.invoices i
            WHERE i.merchant_id = s.merchant_id AND i.customer_id = s.customer_id AND i.currency = s.currency AND i.origin = 'usage')));

-- name: CompleteUsageBillingCheck :exec
-- A check done: the account is next due at its bill date, null with nothing
-- pending.
UPDATE billing.money_settings SET usage_collection_due = false,
    usage_next_bill_at = sqlc.narg(next_bill_at)::timestamptz, usage_due_at = sqlc.narg(next_bill_at)::timestamptz,
    updated_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = sqlc.arg(customer_id)::uuid AND currency = sqlc.arg(currency)::text;

-- name: ListCustomerUsageBilling :many
SELECT customer_id, currency, usage_billing_anchor, usage_next_bill_at, usage_minimum_invoice_amount
FROM billing.money_settings
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = ANY(sqlc.arg(customer_ids)::uuid[])
    AND (usage_billing_anchor IS NOT NULL OR usage_minimum_invoice_amount IS NOT NULL)
ORDER BY customer_id, currency;

-- name: LatestUsageInvoiceEndInCurrency :one
-- Where the customer's usage invoices in the currency end: owed dated before
-- it would fall in a period an invoice already billed.
SELECT COALESCE(MAX(period_ends_at),'0001-01-01 00:00:00+00'::timestamptz)::timestamptz AS period_end FROM billing.invoices
WHERE merchant_id=sqlc.arg(merchant_id)::uuid AND customer_id=sqlc.arg(customer_id)::uuid
    AND currency=sqlc.arg(currency)::text AND origin='usage';
-- name: LockUsagePolicy :exec
SELECT pg_advisory_lock(hashtext(current_database()),hashtext(sqlc.arg(policy_key)::text));
