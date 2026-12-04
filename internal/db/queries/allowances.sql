-- Allowance balances: one grant per customer and meter, folded through its
-- window's start, written only under the customer's lock, which every
-- writer takes.

-- name: ListAllowanceBalances :many
SELECT customer_id, meter_key, allowance_key, remaining, issue_after_reset_amount, window_starts_at, window_ends_at
FROM billing.allowance_balances
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = ANY(sqlc.arg(customer_ids)::uuid[])
ORDER BY customer_id, meter_key;

-- A window without an end is sent as the epoch.
-- name: SaveAllowanceBalances :exec
INSERT INTO billing.allowance_balances AS b (merchant_id, customer_id, meter_key, allowance_key, remaining, issue_after_reset_amount, window_starts_at, window_ends_at)
SELECT sqlc.arg(merchant_id)::uuid, x.customer_id, x.meter_key, x.allowance_key, x.remaining, x.issue_after_reset_amount, x.window_starts_at,
    NULLIF(x.window_ends_at, 'epoch'::timestamptz)
FROM unnest(sqlc.arg(customer_ids)::uuid[], sqlc.arg(meter_keys)::text[], sqlc.arg(allowance_keys)::text[],
    sqlc.arg(remainings)::bigint[], sqlc.arg(issue_after_reset_amounts)::bigint[], sqlc.arg(window_starts_ats)::timestamptz[], sqlc.arg(window_ends_ats)::timestamptz[])
    AS x(customer_id, meter_key, allowance_key, remaining, issue_after_reset_amount, window_starts_at, window_ends_at)
ON CONFLICT (merchant_id, customer_id, meter_key) DO UPDATE SET
    allowance_key = EXCLUDED.allowance_key, remaining = EXCLUDED.remaining, issue_after_reset_amount = EXCLUDED.issue_after_reset_amount,
    window_starts_at = EXCLUDED.window_starts_at, window_ends_at = EXCLUDED.window_ends_at, updated_at = now();

-- Merchants declaring an allowance on a named meter, with where the fold
-- job read their ended windows through.
-- name: ListAllowanceFoldMerchants :many
SELECT m.id, m.allowances_folded_through
FROM billing.merchants m
WHERE m.deleted_at IS NULL AND EXISTS (
    SELECT 1 FROM billing.catalog_allowances a WHERE a.merchant_id = m.id AND a.meter_key IS NOT NULL)
ORDER BY m.id;

-- name: SetAllowancesFoldedThrough :exec
UPDATE billing.merchants SET allowances_folded_through = sqlc.arg(folded_through)::timestamptz
WHERE id = sqlc.arg(merchant_id)::uuid
  AND (allowances_folded_through IS NULL OR allowances_folded_through < sqlc.arg(folded_through)::timestamptz);

-- name: InsertAllowanceLog :exec
INSERT INTO billing.allowance_log (merchant_id, id, customer_id, meter_key, type, allowance_key, units, idempotency_key, source_id, created_at)
SELECT sqlc.arg(merchant_id)::uuid, sqlc.arg(id)::uuid, sqlc.arg(customer_id)::uuid, x.meter_key, sqlc.arg(type)::text, x.allowance_key, x.units,
    sqlc.narg(idempotency_key)::text, sqlc.narg(source_id)::text, sqlc.arg(created_at)::timestamptz
FROM unnest(sqlc.arg(meter_keys)::text[], sqlc.arg(allowance_keys)::text[], sqlc.arg(units)::bigint[]) AS x(meter_key, allowance_key, units);

-- A fold's rows, each its own id: one per customer and meter it moved.
-- name: InsertAllowanceFolds :exec
INSERT INTO billing.allowance_log (merchant_id, id, customer_id, meter_key, type, allowance_key, units, created_at)
SELECT sqlc.arg(merchant_id)::uuid, x.id, x.customer_id, x.meter_key, 'fold', x.allowance_key, x.units, sqlc.arg(created_at)::timestamptz
FROM unnest(sqlc.arg(ids)::uuid[], sqlc.arg(customer_ids)::uuid[], sqlc.arg(meter_keys)::text[], sqlc.arg(allowance_keys)::text[], sqlc.arg(units)::bigint[])
    AS x(id, customer_id, meter_key, allowance_key, units);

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
