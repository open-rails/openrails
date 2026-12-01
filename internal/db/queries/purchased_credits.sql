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
