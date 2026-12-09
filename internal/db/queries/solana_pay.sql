-- A Solana Pay collection's chain watch lives on its collection
-- (payment_collections): its reference, its credit deadline (expires_at), its
-- next read on the business clock (next_attempt_at), its active poller lease
-- on the database clock (lease_expires_at), and the signature that settled it
-- (transaction_id); rail_state holds the watch's end and scan position.

-- name: WatchSolanaPayCollection :execrows
-- Puts the collection's reference under the poller's watch until
-- watch_ends_at; one already watched keeps its watch.
UPDATE billing.payment_collections
SET rail_state = COALESCE(rail_state, '{}'::jsonb) || jsonb_build_object('watch_ends_at', sqlc.arg(watch_ends_at)::text),
    next_attempt_at = sqlc.arg(now)::timestamptz,
    lease_expires_at = NULL,
    updated_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid
  AND collection_type = 'solana_pay' AND reference = sqlc.arg(reference)::text
  AND NOT COALESCE(rail_state ? 'watch_ends_at', false);

-- name: LockSolanaPayCollection :one
-- Every settlement of one collection's reference is serialized behind it.
SELECT * FROM billing.payment_collections
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid AND collection_type = 'solana_pay'
FOR UPDATE;

-- name: ClaimDueSolanaPayWatches :many
-- Cross-merchant poller claim. SKIP LOCKED plus the database-clock lease on
-- lease_expires_at hands each due watch to one replica per pass regardless of
-- clock skew across replicas.
UPDATE billing.payment_collections r
SET lease_expires_at = now() + make_interval(secs => sqlc.arg(lease_seconds)::float8)
FROM (
    SELECT d.merchant_id, d.id FROM billing.payment_collections d
    WHERE d.collection_type = 'solana_pay' AND d.rail_state ? 'watch_ends_at'
      AND d.next_attempt_at <= sqlc.arg(now)::timestamptz
      AND (d.lease_expires_at IS NULL OR d.lease_expires_at <= now())
    ORDER BY d.next_attempt_at
    LIMIT sqlc.arg(batch)::int
    FOR UPDATE SKIP LOCKED
) due
WHERE r.merchant_id = due.merchant_id AND r.id = due.id
RETURNING r.*;

-- name: NextSolanaPayWatch :one
-- When the poller next has a watched reference to read, comparing next_attempt_at
-- on the business clock and any live lease on the database clock. No row: none.
SELECT
    d.next_attempt_at,
    COALESCE(GREATEST(EXTRACT(EPOCH FROM (d.lease_expires_at - now())), 0), 0)::float8 AS lease_left_seconds
FROM billing.payment_collections d
WHERE d.collection_type = 'solana_pay' AND d.rail_state ? 'watch_ends_at'
ORDER BY GREATEST(
    EXTRACT(EPOCH FROM (d.next_attempt_at - sqlc.arg(now)::timestamptz)),
    COALESCE(GREATEST(EXTRACT(EPOCH FROM (d.lease_expires_at - now())), 0), 0)
)
LIMIT 1;

-- name: ScheduleSolanaPayWatch :exec
UPDATE billing.payment_collections
SET next_attempt_at = sqlc.arg(next_attempt_at)::timestamptz,
    lease_expires_at = NULL
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid
  AND collection_type = 'solana_pay' AND rail_state ? 'watch_ends_at'
  AND lease_expires_at = sqlc.arg(expected_lease)::timestamptz
  AND lease_expires_at > now();

-- name: WakeSolanaPayWatch :execrows
-- Pulls a watched collection's next read forward to now without disturbing any
-- active poller lease.
UPDATE billing.payment_collections
SET next_attempt_at = LEAST(next_attempt_at, sqlc.arg(now)::timestamptz)
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid
  AND collection_type = 'solana_pay' AND rail_state ? 'watch_ends_at'
  AND next_attempt_at > sqlc.arg(now)::timestamptz;

-- name: SaveSolanaPayScan :exec
-- How far the reference's history is read: scan holds whichever of
-- seen_until, scan_stack and scan_below are set.
UPDATE billing.payment_collections
SET rail_state = (rail_state - ARRAY['seen_until', 'scan_stack', 'scan_below']::text[]) || sqlc.arg(scan)::jsonb
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid
  AND collection_type = 'solana_pay' AND rail_state ? 'watch_ends_at'
  AND lease_expires_at = sqlc.arg(expected_lease)::timestamptz
  AND lease_expires_at > now();

-- name: StoreSolanaPayBuiltTransaction :execrows
-- Compare-and-set on the previous build, so two concurrent wallet POSTs
-- cannot each hand out a different transaction.
UPDATE billing.payment_collections
SET rail_state = rail_state || jsonb_build_object('built_transaction', sqlc.arg(built_transaction)::text, 'built_valid_height', sqlc.arg(built_valid_height)::bigint::text),
    updated_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid
  AND collection_type = 'solana_pay' AND status = 'requires_action' AND transaction_id IS NULL AND rail_state ? 'watch_ends_at'
  AND (rail_state ->> 'built_valid_height')::bigint IS NOT DISTINCT FROM sqlc.narg(previous_valid_height)::bigint;

-- name: EndSolanaPayWatch :execrows
-- The watch is over: its keys go and the poller reads the reference no more.
UPDATE billing.payment_collections
SET rail_state = rail_state - ARRAY['watch_ends_at', 'seen_until', 'scan_stack', 'scan_below', 'built_transaction', 'built_valid_height']::text[],
    lease_expires_at = NULL,
    updated_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid
  AND collection_type = 'solana_pay' AND rail_state ? 'watch_ends_at'
  AND lease_expires_at = sqlc.arg(expected_lease)::timestamptz
  AND lease_expires_at > now();

-- name: SolanaTransferSettledElsewhere :one
-- Whether the transfer settled another of the merchant's collections.
SELECT EXISTS (
    SELECT 1 FROM billing.payment_collections
    WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND rail = 'solana' AND transaction_id = sqlc.arg(signature)::text AND id <> sqlc.arg(id)::uuid
)::boolean AS settled;
