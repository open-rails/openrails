-- name: PreviousCreditReversalCash :one
-- Only settled debit events already evaluated for this purchase count
-- toward its unit entitlement. A won dispute never reissues the units.
SELECT LEAST(COALESCE(sum(-amount::numeric), 0), sqlc.arg(paid_amount)::bigint)::bigint AS cash
FROM billing.payments
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND refunded_payment_id = sqlc.arg(payment_id)::uuid
  AND id <> sqlc.arg(reversal_id)::uuid AND status = 'succeeded'
  AND deleted_at IS NULL AND amount < 0 AND credit_adjustment_units IS NOT NULL;

-- name: RecordCreditAdjustment :execrows
UPDATE billing.payments
SET credit_adjustment_units = sqlc.arg(units)::bigint
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(reversal_id)::uuid
  AND credit_adjustment_units IS NULL;

-- name: NetCreditLotCashReturned :one
-- Unapplied recovered prepayment leaves the original lot's funding closed.
SELECT LEAST(COALESCE(sum(CASE
    WHEN c.account_type IN ('cash_clearing', 'external_receipts') THEN t.amount::numeric
    WHEN d.account_type IN ('cash_clearing', 'external_receipts')
      AND t.source NOT LIKE 'money_deferred_restore:%' THEN -t.amount::numeric
    ELSE 0 END), 0), sqlc.arg(paid_amount)::bigint)::bigint AS cash
FROM billing.ledger_transfers t
JOIN billing.ledger_accounts d ON d.merchant_id = t.merchant_id AND d.id = t.debit_account_id
JOIN billing.ledger_accounts c ON c.merchant_id = t.merchant_id AND c.id = t.credit_account_id
WHERE t.merchant_id = sqlc.arg(merchant_id)::uuid AND t.credit_grant_id = sqlc.arg(credit_grant_id)::uuid
  AND t.book = 'general' AND t.operation = 'purchased_credit_refund';

-- name: ListCreditChargebackCash :many
-- Recoverable cash and the part that had been deferred on the original lot.
-- Prior recoveries identify their chargeback on the existing ledger legs.
SELECT p.id, legs.cash, legs.deferred
FROM billing.payments p
CROSS JOIN LATERAL (
  SELECT COALESCE(sum(CASE
    WHEN c.account_type IN ('cash_clearing', 'external_receipts') THEN t.amount
    WHEN d.account_type IN ('cash_clearing', 'external_receipts') THEN -t.amount
    ELSE 0 END), 0)::bigint AS cash,
    COALESCE(sum(CASE
    WHEN t.source = 'money_deferred' THEN t.amount
    WHEN t.source = 'money_deferred_restore:' || p.id::text THEN -t.amount
    ELSE 0 END), 0)::bigint AS deferred
  FROM billing.ledger_transfers t
  JOIN billing.ledger_accounts d ON d.merchant_id = t.merchant_id AND d.id = t.debit_account_id
  JOIN billing.ledger_accounts c ON c.merchant_id = t.merchant_id AND c.id = t.credit_account_id
  WHERE t.merchant_id = p.merchant_id AND t.credit_grant_id = sqlc.arg(credit_grant_id)::uuid
    AND t.book = 'general' AND t.operation = 'purchased_credit_refund'
    AND (t.source_id = p.id::text OR t.source IN ('money_deferred_restore:' || p.id::text,
      'money_recognized_restore:' || p.id::text, 'money_recognized_deferred_restore:' || p.id::text))
) legs
WHERE p.merchant_id = sqlc.arg(merchant_id)::uuid AND p.refunded_payment_id = sqlc.arg(payment_id)::uuid
  AND p.status = 'succeeded' AND p.deleted_at IS NULL AND p.reversal_kind = 'chargeback'
  AND p.amount < 0 AND p.created_at <= sqlc.arg(recorded_at)::timestamptz
  AND (sqlc.narg(origin_id)::uuid IS NULL OR p.id = sqlc.narg(origin_id)::uuid)
  AND legs.cash > 0
ORDER BY p.purchased_at, p.id;
