-- Allowance balances: one grant per customer and allowance, folded through
-- its window's start, written only under the customer's lock, which every
-- writer takes.

-- name: ListAllowanceBalances :many
SELECT customer_id, meter_key, allowance_key, remaining, amount, max_rollover_amount, min_rollover_amount, preserve_overage_at_reset, window_starts_at, window_ends_at
FROM billing.allowance_balances
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = ANY(sqlc.arg(customer_ids)::uuid[])
ORDER BY customer_id, allowance_key;

-- A window without an end is sent as the epoch.
-- name: SaveAllowanceBalances :exec
INSERT INTO billing.allowance_balances AS b (merchant_id, customer_id, meter_key, allowance_key, remaining, amount, max_rollover_amount, min_rollover_amount,
    preserve_overage_at_reset, window_starts_at, window_ends_at)
SELECT sqlc.arg(merchant_id)::uuid, x.customer_id, x.meter_key, x.allowance_key, x.remaining, x.amount, x.max_rollover_amount, x.min_rollover_amount,
    x.preserve_overage_at_reset, x.window_starts_at, NULLIF(x.window_ends_at, 'epoch'::timestamptz)
FROM unnest(sqlc.arg(customer_ids)::uuid[], sqlc.arg(meter_keys)::text[], sqlc.arg(allowance_keys)::text[], sqlc.arg(remainings)::bigint[],
    sqlc.arg(amounts)::bigint[], sqlc.arg(max_rollover_amounts)::bigint[], sqlc.arg(min_rollover_amounts)::bigint[], sqlc.arg(preserve_overages)::boolean[],
    sqlc.arg(window_starts_ats)::timestamptz[], sqlc.arg(window_ends_ats)::timestamptz[])
    AS x(customer_id, meter_key, allowance_key, remaining, amount, max_rollover_amount, min_rollover_amount, preserve_overage_at_reset, window_starts_at, window_ends_at)
ON CONFLICT (merchant_id, customer_id, allowance_key) DO UPDATE SET
    meter_key = EXCLUDED.meter_key, remaining = EXCLUDED.remaining, amount = EXCLUDED.amount, max_rollover_amount = EXCLUDED.max_rollover_amount,
    min_rollover_amount = EXCLUDED.min_rollover_amount, preserve_overage_at_reset = EXCLUDED.preserve_overage_at_reset,
    window_starts_at = EXCLUDED.window_starts_at, window_ends_at = EXCLUDED.window_ends_at, updated_at = now();

-- The first-use windows of charge allowances a fold closed, written once.
-- name: SaveAllowanceWindows :exec
INSERT INTO billing.allowance_windows (merchant_id, customer_id, allowance_key, starts_at, ends_at)
SELECT sqlc.arg(merchant_id)::uuid, x.customer_id, x.allowance_key, x.starts_at, x.ends_at
FROM unnest(sqlc.arg(customer_ids)::uuid[], sqlc.arg(allowance_keys)::text[], sqlc.arg(starts_ats)::timestamptz[], sqlc.arg(ends_ats)::timestamptz[])
    AS x(customer_id, allowance_key, starts_at, ends_at)
ORDER BY x.customer_id, x.allowance_key, x.starts_at
ON CONFLICT (merchant_id, customer_id, allowance_key, starts_at) DO NOTHING;

-- Customers' closed first-use windows of charge allowances that end after
-- ended_after.
-- name: ListAllowanceWindows :many
SELECT customer_id, allowance_key, starts_at, ends_at
FROM billing.allowance_windows
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = ANY(sqlc.arg(customer_ids)::uuid[]) AND ends_at > sqlc.arg(ended_after)::timestamptz
ORDER BY customer_id, allowance_key, starts_at;

-- Where customers' charged meters stood at their checkpoints.
-- name: ListChargeCheckpoints :many
SELECT customer_id, meter_key, checkpoint_at, windows, excess
FROM billing.charge_checkpoints
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = ANY(sqlc.arg(customer_ids)::uuid[])
ORDER BY customer_id, meter_key;

-- Moves charged meters' checkpoints forward, never back.
-- name: SaveChargeCheckpoints :exec
INSERT INTO billing.charge_checkpoints AS c (merchant_id, customer_id, meter_key, checkpoint_at, windows, excess)
SELECT sqlc.arg(merchant_id)::uuid, x.customer_id, x.meter_key, x.checkpoint_at, x.windows, x.excess
FROM jsonb_to_recordset(sqlc.arg(checkpoints)::jsonb) AS x(customer_id uuid, meter_key text, checkpoint_at timestamptz, windows jsonb, excess jsonb)
ORDER BY x.customer_id, x.meter_key
ON CONFLICT (merchant_id, customer_id, meter_key) DO UPDATE SET
    checkpoint_at = EXCLUDED.checkpoint_at, windows = EXCLUDED.windows, excess = EXCLUDED.excess, updated_at = now()
WHERE c.checkpoint_at < EXCLUDED.checkpoint_at;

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

-- A consumption's rows and its reversal's, by allowance.
-- name: GetConsumption :many
SELECT customer_id, meter_key, allowance_key, type, units, created_at
FROM billing.allowance_log
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid AND type IN ('consume', 'reversal')
ORDER BY type, allowance_key;

-- name: GetAllowanceRefill :one
SELECT meter_key, allowance_key
FROM billing.allowance_log
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = sqlc.arg(customer_id)::uuid
  AND source_id = sqlc.arg(source_id)::text AND type = 'refill';
