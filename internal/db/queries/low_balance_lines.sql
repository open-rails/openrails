-- A customer's own low-balance line per currency, money_settings'
-- low_balance_amount; with none it inherits the merchant's.

-- name: GetCustomerLowBalanceLine :one
SELECT low_balance_amount::bigint AS amount FROM billing.money_settings
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = sqlc.arg(customer_id)::uuid
  AND currency = sqlc.arg(currency)::text AND low_balance_amount IS NOT NULL;

-- name: ListCustomerLowBalanceLines :many
-- The named customers' lines, by currency: at most one row per customer and
-- registered currency, which bounds row_limit.
SELECT customer_id, currency, low_balance_amount::bigint AS amount FROM billing.money_settings
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = ANY(sqlc.arg(customer_ids)::uuid[])
  AND low_balance_amount IS NOT NULL
ORDER BY customer_id, currency
LIMIT sqlc.arg(row_limit)::int;

-- name: SetCustomerLowBalanceLine :exec
-- Sets the line, opening the settings row in billing_mode when it has none.
INSERT INTO billing.money_settings (merchant_id, customer_id, currency, billing_mode, low_balance_amount, created_at, updated_at)
VALUES (sqlc.arg(merchant_id)::uuid, sqlc.arg(customer_id)::uuid, sqlc.arg(currency)::text, sqlc.arg(billing_mode)::text,
        sqlc.narg(amount)::bigint, sqlc.arg(now)::timestamptz, sqlc.arg(now)::timestamptz)
ON CONFLICT (merchant_id, customer_id, currency) DO UPDATE SET
    low_balance_amount = EXCLUDED.low_balance_amount, updated_at = EXCLUDED.updated_at;
