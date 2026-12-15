-- name: ListPurchasedCreditReversals :many
-- Each settled debit and the credit withdrawal already posted against it.
SELECT r.id, r.amount, r.tax_reversed_amount,
       COALESCE((SELECT sum(-x.amount) FROM billing.credit_transactions x
                 WHERE x.merchant_id = r.merchant_id AND x.payment_id = r.id
                   AND x.type = 'refund' AND x.operation = 'credit_adjustment' AND x.source = 'credit'), 0)::bigint AS withdrawn
FROM billing.payments r
WHERE r.merchant_id = sqlc.arg(merchant_id)::uuid AND r.refunded_payment_id = sqlc.arg(payment_id)::uuid
  AND r.status = 'succeeded' AND r.amount < 0 AND r.deleted_at IS NULL
ORDER BY r.occurred_at, r.id;

-- name: ListLivePurchasedCredit :many
-- The purchase grant and the live slices returned from draws of its credit.
SELECT * FROM billing.credit_grants
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = sqlc.arg(customer_id)::uuid
  AND currency = sqlc.arg(currency)::text AND remaining > 0 AND voided_at IS NULL
  AND effective_at <= sqlc.arg(as_of)::timestamptz AND (expires_at IS NULL OR expires_at > sqlc.arg(as_of)::timestamptz)
  AND (id = sqlc.arg(origin_id)::uuid OR origin_grant_id = sqlc.arg(origin_id)::uuid)
ORDER BY id = sqlc.arg(origin_id)::uuid DESC, created_at, id;

-- name: HasPurchasedCreditWithdrawal :one
SELECT EXISTS (
    SELECT 1 FROM billing.credit_transactions
    WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND payment_id = sqlc.arg(reversal_id)::uuid
      AND type = 'refund' AND operation = 'credit_adjustment' AND source = 'credit'
);
