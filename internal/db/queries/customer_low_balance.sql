-- name: GetCustomerLowBalanceAmounts :one
SELECT low_balance_amounts FROM billing.customers
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(customer_id)::uuid;

-- name: ListCustomerLowBalanceAmounts :many
SELECT id AS customer_id, low_balance_amounts FROM billing.customers
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = ANY(sqlc.arg(customer_ids)::uuid[])
  AND low_balance_amounts IS NOT NULL;

-- name: SetCustomerLowBalanceAmounts :exec
UPDATE billing.customers SET low_balance_amounts = sqlc.narg(low_balance_amounts)::jsonb
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(customer_id)::uuid;
