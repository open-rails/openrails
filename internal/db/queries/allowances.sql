-- Allowance balances: one row per customer and meter, written only under the
-- customer's lock, which every writer takes.

-- name: ListAllowanceBalances :many
SELECT customer_id, meter_key, allowance_key, balance, issue_after_reset_amount, refilled_at
FROM billing.allowance_balances
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = ANY(sqlc.arg(customer_ids)::uuid[])
ORDER BY customer_id, meter_key;

-- name: SaveAllowanceBalances :exec
INSERT INTO billing.allowance_balances AS b (merchant_id, customer_id, meter_key, allowance_key, balance, issue_after_reset_amount, refilled_at)
SELECT sqlc.arg(merchant_id)::uuid, x.customer_id, x.meter_key, x.allowance_key, x.balance, x.issue_after_reset_amount, x.refilled_at
FROM unnest(sqlc.arg(customer_ids)::uuid[], sqlc.arg(meter_keys)::text[], sqlc.arg(allowance_keys)::text[],
    sqlc.arg(balances)::bigint[], sqlc.arg(issue_after_reset_amounts)::bigint[], sqlc.arg(refilled_ats)::timestamptz[]) AS x(customer_id, meter_key, allowance_key, balance, issue_after_reset_amount, refilled_at)
ON CONFLICT (merchant_id, customer_id, meter_key) DO UPDATE SET
    allowance_key = EXCLUDED.allowance_key, balance = EXCLUDED.balance, issue_after_reset_amount = EXCLUDED.issue_after_reset_amount, refilled_at = EXCLUDED.refilled_at, updated_at = now();

-- name: InsertAllowanceLog :exec
INSERT INTO billing.allowance_log (merchant_id, id, customer_id, meter_key, type, allowance_key, units, idempotency_key, source_id, created_at)
SELECT sqlc.arg(merchant_id)::uuid, sqlc.arg(id)::uuid, sqlc.arg(customer_id)::uuid, x.meter_key, sqlc.arg(type)::text, x.allowance_key, x.units,
    sqlc.narg(idempotency_key)::text, sqlc.narg(source_id)::text, sqlc.arg(created_at)::timestamptz
FROM unnest(sqlc.arg(meter_keys)::text[], sqlc.arg(allowance_keys)::text[], sqlc.arg(units)::bigint[]) AS x(meter_key, allowance_key, units);

-- A consume under the customer's Idempotency-Key: its rows by meter.
-- name: ListConsumedByKey :many
SELECT id, meter_key, units, created_at
FROM billing.allowance_log
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = sqlc.arg(customer_id)::uuid
  AND idempotency_key = sqlc.arg(idempotency_key)::text AND type = 'consume'
ORDER BY meter_key;

-- A consumption's rows and its reversal's, by meter.
-- name: GetConsumption :many
SELECT customer_id, meter_key, type, units, created_at
FROM billing.allowance_log
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid AND type IN ('consume', 'reversal')
ORDER BY type, meter_key;

-- name: GetAllowanceRefill :one
SELECT meter_key, allowance_key
FROM billing.allowance_log
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = sqlc.arg(customer_id)::uuid
  AND source_id = sqlc.arg(source_id)::text AND type = 'refill';
