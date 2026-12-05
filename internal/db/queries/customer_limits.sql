-- name: ListCustomerLimits :many
-- The named customers' own amounts on the merchant's limits.
SELECT customer_id, limit_key, amount
FROM billing.customer_limits
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = ANY(sqlc.arg(customer_ids)::uuid[])
ORDER BY customer_id, limit_key;

-- name: PutCustomerLimit :exec
INSERT INTO billing.customer_limits (merchant_id, customer_id, limit_key, amount, created_at, updated_at)
VALUES (sqlc.arg(merchant_id)::uuid, sqlc.arg(customer_id)::uuid, sqlc.arg(limit_key)::text, sqlc.arg(amount)::bigint,
    sqlc.arg(now)::timestamptz, sqlc.arg(now)::timestamptz)
ON CONFLICT (merchant_id, customer_id, limit_key) DO UPDATE SET amount = EXCLUDED.amount, updated_at = EXCLUDED.updated_at;

-- name: DeleteCustomerLimit :exec
DELETE FROM billing.customer_limits
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = sqlc.arg(customer_id)::uuid AND limit_key = sqlc.arg(limit_key)::text;
