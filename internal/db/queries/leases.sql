-- A gate or batch job's usage stream and settlement cursor. Every statement
-- names the merchant.

-- name: LockLease :one
SELECT * FROM billing.usage_streams
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid
FOR UPDATE;

-- name: InsertLease :one
-- The first sync under a lease id creates it; a concurrent first sync
-- inserts nothing and locks the row the other made.
INSERT INTO billing.usage_streams (merchant_id, id, created_at, last_sync_at, settled_through_n, receipts)
VALUES (sqlc.arg(merchant_id)::uuid, sqlc.arg(id)::uuid, sqlc.arg(now)::timestamptz, sqlc.arg(now)::timestamptz,
    sqlc.arg(settled_through_n)::bigint, '[]'::jsonb)
ON CONFLICT (merchant_id, id) DO NOTHING
RETURNING *;

-- name: RenewLease :exec
-- A sync makes its lease live again, unless it was closed.
UPDATE billing.usage_streams
SET last_sync_at = GREATEST(last_sync_at, sqlc.arg(now)::timestamptz)
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid AND closed_at IS NULL;

-- name: SyncElapsed :one
-- How long the sync's transaction has run in real time, in microseconds:
-- the transaction's own clock, which a test's business clock leaves alone.
SELECT (EXTRACT(EPOCH FROM clock_timestamp() - transaction_timestamp()) * 1000000)::bigint AS elapsed_micros;

-- name: UpdateLeaseSettlement :exec
UPDATE billing.usage_streams
SET settled_through_n = sqlc.arg(settled_through_n)::bigint, receipts = sqlc.arg(receipts)::jsonb
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid;

-- name: CloseLease :exec
-- A sync with close ends the lease once; usage against it still settles.
UPDATE billing.usage_streams
SET closed_at = COALESCE(closed_at, GREATEST(created_at, sqlc.arg(closed_at)::timestamptz))
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid;

-- name: CountLiveLeases :one
-- The merchant's leases a sync renewed within the lease lifetime.
SELECT count(*)::int AS live FROM billing.usage_streams
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND closed_at IS NULL
  AND last_sync_at > sqlc.arg(live_since)::timestamptz;

-- name: ListRunningRatesOf :many
-- What many customers' running charges accrue per hour, by currency.
SELECT customer_id, currency, SUM(rate_per_hour)::bigint AS rate_per_hour FROM billing.running_charges
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = ANY(sqlc.arg(customer_ids)::uuid[]) AND stopped_at IS NULL
GROUP BY customer_id, currency;
