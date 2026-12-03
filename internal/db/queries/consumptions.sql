-- Exact consumptions: one row per limit counting a Consume, sharing its id.

-- name: InsertConsumption :exec
INSERT INTO billing.consumptions (merchant_id, id, limit_key, customer_id, meter_key, units, idempotency_key, window_starts_at, window_ends_at, created_at)
VALUES (sqlc.arg(merchant_id)::uuid, sqlc.arg(id)::uuid, sqlc.arg(limit_key)::text, sqlc.arg(customer_id)::uuid, sqlc.arg(meter_key)::text,
    sqlc.arg(units)::bigint, sqlc.arg(idempotency_key)::text, sqlc.arg(window_starts_at)::timestamptz, sqlc.narg(window_ends_at)::timestamptz,
    sqlc.arg(created_at)::timestamptz);

-- name: ListConsumptionsByKey :many
SELECT id, limit_key, meter_key, units, window_starts_at, window_ends_at, reversed_at, created_at
FROM billing.consumptions
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = sqlc.arg(customer_id)::uuid
  AND idempotency_key = sqlc.arg(idempotency_key)::text
ORDER BY limit_key;

-- name: GetConsumption :many
SELECT customer_id, limit_key, meter_key, units, idempotency_key, window_starts_at, window_ends_at, reversed_at, created_at
FROM billing.consumptions
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid
ORDER BY limit_key;

-- Reversing again keeps the first reversal's instant.
-- name: ReverseConsumption :execrows
UPDATE billing.consumptions SET reversed_at = sqlc.arg(reversed_at)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid AND reversed_at IS NULL;

-- The customers' unreversed units in windows that end after since or never,
-- by limit and window. The sum saturates at the bigint bound.
-- name: ListConsumedUnits :many
SELECT customer_id, limit_key, window_starts_at, LEAST(sum(units), 9223372036854775807)::bigint AS units
FROM billing.consumptions
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = ANY(sqlc.arg(customer_ids)::uuid[])
  AND reversed_at IS NULL AND (window_ends_at IS NULL OR window_ends_at > sqlc.arg(since)::timestamptz)
GROUP BY customer_id, limit_key, window_starts_at
ORDER BY customer_id, limit_key, window_starts_at;

-- One customer's unreversed units of one limit in windows that start within
-- [from_at, to_at].
-- name: ListConsumedLimitUnits :many
SELECT window_starts_at, LEAST(sum(units), 9223372036854775807)::bigint AS units
FROM billing.consumptions
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = sqlc.arg(customer_id)::uuid
  AND limit_key = sqlc.arg(limit_key)::text AND reversed_at IS NULL
  AND window_starts_at BETWEEN sqlc.arg(from_at)::timestamptz AND sqlc.arg(to_at)::timestamptz
GROUP BY window_starts_at
ORDER BY window_starts_at;
