-- A reporter's usage stream and its usage holds. Every statement names the
-- merchant.

-- name: LockUsageStream :one
SELECT * FROM billing.usage_streams
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid
FOR UPDATE;

-- name: InsertUsageStream :one
-- The first sync under a stream id creates it; a concurrent first sync
-- inserts nothing and locks the row the other made. It settled when its id
-- was minted, or now if that is later: a first sync whose commit failed
-- left no row, and its attempt came after the id.
INSERT INTO billing.usage_streams (merchant_id, id, created_at, last_sync_at, settled_through_n, settled_at)
VALUES (sqlc.arg(merchant_id)::uuid, sqlc.arg(id)::uuid, sqlc.arg(now)::timestamptz, sqlc.arg(now)::timestamptz,
    sqlc.arg(settled_through_n)::bigint, LEAST(now(), sqlc.arg(minted_at)::timestamptz))
ON CONFLICT (merchant_id, id) DO NOTHING
RETURNING *;

-- name: RenewUsageStream :exec
-- A sync makes its stream live again, unless it was closed.
UPDATE billing.usage_streams
SET last_sync_at = GREATEST(last_sync_at, sqlc.arg(now)::timestamptz)
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid AND closed_at IS NULL;

-- name: SyncElapsed :one
-- How long the sync's transaction has run in real time, in microseconds:
-- the transaction's own clock, which a test's business clock leaves alone.
SELECT (EXTRACT(EPOCH FROM clock_timestamp() - transaction_timestamp()) * 1000000)::bigint AS elapsed_micros;

-- name: SettleUsageStream :exec
-- A committing sync records how far the stream settled and, when it moved,
-- when, by the database's clock: the event store's stamps are compared with
-- it.
UPDATE billing.usage_streams
SET settled_at = CASE WHEN sqlc.arg(settled_through_n)::bigint > settled_through_n THEN GREATEST(settled_at, now()) ELSE settled_at END,
    settled_through_n = sqlc.arg(settled_through_n)::bigint
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid;

-- name: CloseUsageStream :exec
-- A sync with close ends the stream once; usage against it still settles.
UPDATE billing.usage_streams
SET closed_at = COALESCE(closed_at, GREATEST(created_at, sqlc.arg(closed_at)::timestamptz))
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid;

-- name: CountLiveUsageStreams :one
-- The merchant's streams a sync renewed within the stream lifetime.
SELECT count(*)::int AS live FROM billing.usage_streams
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND closed_at IS NULL
  AND last_sync_at > sqlc.arg(live_since)::timestamptz;

-- name: ListUsageHolds :many
SELECT customer_id, limit_key, unit, amount FROM billing.usage_holds
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND stream_id = sqlc.arg(stream_id)::uuid
FOR UPDATE;

-- name: UpsertUsageHold :exec
INSERT INTO billing.usage_holds (merchant_id, stream_id, customer_id, limit_key, unit, amount, updated_at)
VALUES (sqlc.arg(merchant_id)::uuid, sqlc.arg(stream_id)::uuid, sqlc.arg(customer_id)::uuid, sqlc.arg(limit_key)::text,
    sqlc.arg(unit)::text, sqlc.arg(amount)::bigint, sqlc.arg(now)::timestamptz)
ON CONFLICT (merchant_id, customer_id, limit_key, unit, stream_id)
DO UPDATE SET amount = EXCLUDED.amount, updated_at = EXCLUDED.updated_at;

-- name: DeleteUsageHold :exec
DELETE FROM billing.usage_holds
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND stream_id = sqlc.arg(stream_id)::uuid
  AND customer_id = sqlc.arg(customer_id)::uuid AND limit_key = sqlc.arg(limit_key)::text AND unit = sqlc.arg(unit)::text;

-- name: ClearUsageHolds :exec
DELETE FROM billing.usage_holds
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND stream_id = sqlc.arg(stream_id)::uuid;

-- name: ListRunningRatesOf :many
-- What many customers' running charges accrue per hour, by currency.
SELECT customer_id, currency, SUM(rate_per_hour)::bigint AS rate_per_hour FROM billing.running_charges
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = ANY(sqlc.arg(customer_ids)::uuid[]) AND stopped_at IS NULL
GROUP BY customer_id, currency;

-- name: SumWindowHeld :one
-- What the usage holds of live gates other than except_stream claim of a
-- limit; only a read of its current window counts them (current_window). The
-- total saturates: several streams' holds may add up past bigint.
SELECT (CASE WHEN sqlc.arg(current_window)::boolean THEN COALESCE((SELECT LEAST(COALESCE(SUM(h.amount), 0), 9223372036854775807)
    FROM billing.usage_holds h
    JOIN billing.usage_streams s ON s.merchant_id = h.merchant_id AND s.id = h.stream_id
    WHERE h.merchant_id = sqlc.arg(merchant_id)::uuid AND h.customer_id = sqlc.arg(customer_id)::uuid
      AND h.limit_key = sqlc.arg(limit_key)::text
      AND s.closed_at IS NULL AND s.last_sync_at > sqlc.arg(stream_live_since)::timestamptz
      AND (sqlc.narg(except_stream)::uuid IS NULL OR h.stream_id <> sqlc.narg(except_stream)::uuid)), 0) ELSE 0 END)::bigint AS held;

-- name: ListBalanceHeld :many
-- What the usage holds of live gates other than except_stream claim of each
-- customer's balance, by currency. A total saturates.
SELECT h.customer_id, h.unit AS currency, LEAST(SUM(h.amount), 9223372036854775807)::bigint AS held
FROM billing.usage_holds h
JOIN billing.usage_streams s ON s.merchant_id = h.merchant_id AND s.id = h.stream_id
WHERE h.merchant_id = sqlc.arg(merchant_id)::uuid AND h.customer_id = ANY(sqlc.arg(customer_ids)::uuid[])
  AND h.limit_key = 'balance'
  AND s.closed_at IS NULL AND s.last_sync_at > sqlc.arg(stream_live_since)::timestamptz
  AND (sqlc.narg(except_stream)::uuid IS NULL OR h.stream_id <> sqlc.narg(except_stream)::uuid)
GROUP BY h.customer_id, h.unit;
