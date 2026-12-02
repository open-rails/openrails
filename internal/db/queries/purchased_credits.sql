-- name: PreviousCreditReversalCash :one
-- The cash a purchase's earlier settled debits took back: each was weighed
-- against its units as it settled. A won dispute never reissues the units.
SELECT LEAST(COALESCE(sum(-amount::numeric), 0), sqlc.arg(paid_amount)::bigint)::bigint AS cash
FROM billing.payments
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND refunded_payment_id = sqlc.arg(payment_id)::uuid
  AND id <> sqlc.arg(reversal_id)::uuid AND status = 'succeeded'
  AND deleted_at IS NULL AND amount < 0;
