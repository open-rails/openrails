-- A gate's usage stream, its session. Every statement names the merchant.

-- name: LockUsageStream :one
SELECT * FROM billing.usage_streams
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid
FOR UPDATE;

-- name: InsertUsageStream :one
-- The first sync under a stream id creates it; a concurrent first sync
-- inserts nothing and locks the row the other made. It stored when its id
-- was minted, or now if that is later: a first sync whose commit failed
-- left no row, and its attempt came after the id.
INSERT INTO billing.usage_streams (merchant_id, id, created_at, last_sync_at, stored_at)
VALUES (sqlc.arg(merchant_id)::uuid, sqlc.arg(id)::uuid, sqlc.arg(now)::timestamptz, sqlc.arg(now)::timestamptz,
    LEAST(now(), sqlc.arg(minted_at)::timestamptz))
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

-- name: CurrentXactID :one
-- The current write transaction's monotonic 64-bit PostgreSQL transaction id,
-- used to order settled usage against view snapshots without process clocks.
SELECT pg_current_xact_id()::text::bigint AS xid;

-- name: SnapshotWatermark :one
-- The current snapshot's monotonic transaction id bounds: every transaction
-- below xmin committed before this snapshot was taken; xmax orders snapshots.
SELECT
    pg_snapshot_xmin(pg_current_snapshot())::text::bigint AS xmin,
    pg_snapshot_xmax(pg_current_snapshot())::text::bigint AS xmax;

-- name: MarkUsageStreamStored :exec
-- A committing first send that stored events records when, by the
-- database's clock: the event store's stamps are compared with it.
UPDATE billing.usage_streams
SET stored_at = GREATEST(stored_at, now())
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid;

-- name: CloseUsageStream :exec
-- A sync with close ends the stream once; events sent on it are still
-- stored.
UPDATE billing.usage_streams
SET closed_at = COALESCE(closed_at, GREATEST(created_at, sqlc.arg(closed_at)::timestamptz))
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid;

-- name: CountLiveUsageStreams :one
-- The merchant's streams a sync renewed within the stream lifetime.
SELECT count(*)::int AS live FROM billing.usage_streams
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND closed_at IS NULL
  AND last_sync_at > sqlc.arg(live_since)::timestamptz;

-- name: ListRunningRatesOf :many
-- What many customers' running charges accrue per hour, by currency.
SELECT customer_id, currency, SUM(rate_per_hour)::bigint AS rate_per_hour FROM billing.running_charges
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = ANY(sqlc.arg(customer_ids)::uuid[]) AND stopped_at IS NULL
GROUP BY customer_id, currency;
