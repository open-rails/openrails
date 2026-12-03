-- A gate's lease: its usage stream and its usage holds. Every statement
-- names the merchant.

-- name: LockLease :one
SELECT * FROM billing.leases
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid
FOR UPDATE;

-- name: InsertLease :one
-- The first sync under a lease id creates it; a concurrent first sync
-- inserts nothing and locks the row the other made.
INSERT INTO billing.leases (merchant_id, id, created_at, last_sync_at, settled_through_n, receipts)
VALUES (sqlc.arg(merchant_id)::uuid, sqlc.arg(id)::uuid, sqlc.arg(now)::timestamptz, sqlc.arg(now)::timestamptz,
    sqlc.arg(settled_through_n)::bigint, '[]'::jsonb)
ON CONFLICT (merchant_id, id) DO NOTHING
RETURNING *;

-- name: RenewLease :exec
-- A sync makes its lease live again, unless it was closed.
UPDATE billing.leases
SET last_sync_at = GREATEST(last_sync_at, sqlc.arg(now)::timestamptz)
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid AND closed_at IS NULL;

-- name: SyncElapsed :one
-- How long the sync's transaction has run in real time, in microseconds:
-- the transaction's own clock, which a test's business clock leaves alone.
SELECT (EXTRACT(EPOCH FROM clock_timestamp() - transaction_timestamp()) * 1000000)::bigint AS elapsed_micros;

-- name: UpdateLeaseSettlement :exec
UPDATE billing.leases
SET settled_through_n = sqlc.arg(settled_through_n)::bigint, receipts = sqlc.arg(receipts)::jsonb
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid;

-- name: CloseLease :exec
-- A sync with close ends the lease once; usage against it still settles.
UPDATE billing.leases
SET closed_at = COALESCE(closed_at, GREATEST(created_at, sqlc.arg(closed_at)::timestamptz))
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid;

-- name: CountLiveLeases :one
-- The merchant's leases a sync renewed within the lease lifetime.
SELECT count(*)::int AS live FROM billing.leases
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND closed_at IS NULL
  AND last_sync_at > sqlc.arg(live_since)::timestamptz;

-- name: ListUsageHolds :many
SELECT customer_id, limit_key, unit, amount FROM billing.usage_holds
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND lease_id = sqlc.arg(lease_id)::uuid
FOR UPDATE;

-- name: UpsertUsageHold :exec
INSERT INTO billing.usage_holds (merchant_id, lease_id, customer_id, limit_key, unit, amount, updated_at)
VALUES (sqlc.arg(merchant_id)::uuid, sqlc.arg(lease_id)::uuid, sqlc.arg(customer_id)::uuid, sqlc.arg(limit_key)::text,
    sqlc.arg(unit)::text, sqlc.arg(amount)::bigint, sqlc.arg(now)::timestamptz)
ON CONFLICT (merchant_id, customer_id, limit_key, unit, lease_id)
DO UPDATE SET amount = EXCLUDED.amount, updated_at = EXCLUDED.updated_at;

-- name: DeleteUsageHold :exec
DELETE FROM billing.usage_holds
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND lease_id = sqlc.arg(lease_id)::uuid
  AND customer_id = sqlc.arg(customer_id)::uuid AND limit_key = sqlc.arg(limit_key)::text AND unit = sqlc.arg(unit)::text;

-- name: ClearUsageHolds :exec
DELETE FROM billing.usage_holds
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND lease_id = sqlc.arg(lease_id)::uuid;

-- name: ListRunningRatesOf :many
-- What many customers' running charges accrue per hour, by currency.
SELECT customer_id, currency, SUM(rate_per_hour)::bigint AS rate_per_hour FROM billing.running_charges
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = ANY(sqlc.arg(customer_ids)::uuid[]) AND stopped_at IS NULL
GROUP BY customer_id, currency;

-- name: SumWindowHeld :one
-- What the usage holds of live gates other than except_lease claim of a
-- limit; only a read of its current window counts them (current_window). The
-- total saturates: several leases' holds may add up past bigint.
SELECT (CASE WHEN sqlc.arg(current_window)::boolean THEN COALESCE((SELECT LEAST(COALESCE(SUM(h.amount), 0), 9223372036854775807)
    FROM billing.usage_holds h
    JOIN billing.leases l ON l.merchant_id = h.merchant_id AND l.id = h.lease_id
    WHERE h.merchant_id = sqlc.arg(merchant_id)::uuid AND h.customer_id = sqlc.arg(customer_id)::uuid
      AND h.limit_key = sqlc.arg(limit_key)::text
      AND l.closed_at IS NULL AND l.last_sync_at > sqlc.arg(lease_live_since)::timestamptz
      AND (sqlc.narg(except_lease)::uuid IS NULL OR h.lease_id <> sqlc.narg(except_lease)::uuid)), 0) ELSE 0 END)::bigint AS held;

-- name: ListBalanceHeld :many
-- What the usage holds of live gates other than except_lease claim of each
-- customer's balance, by currency. A total saturates.
SELECT h.customer_id, h.unit AS currency, LEAST(SUM(h.amount), 9223372036854775807)::bigint AS held
FROM billing.usage_holds h
JOIN billing.leases l ON l.merchant_id = h.merchant_id AND l.id = h.lease_id
WHERE h.merchant_id = sqlc.arg(merchant_id)::uuid AND h.customer_id = ANY(sqlc.arg(customer_ids)::uuid[])
  AND h.limit_key = 'balance'
  AND l.closed_at IS NULL AND l.last_sync_at > sqlc.arg(lease_live_since)::timestamptz
  AND (sqlc.narg(except_lease)::uuid IS NULL OR h.lease_id <> sqlc.narg(except_lease)::uuid)
GROUP BY h.customer_id, h.unit;
