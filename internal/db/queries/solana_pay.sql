-- A Solana Pay collection's chain watch lives on its collection
-- (provider_intents): its reference, its credit deadline (expires_at), its
-- next read (next_attempt_at) and the signature that settled it
-- (transaction_id); rail_state holds the watch's end and scan position.

-- name: WatchSolanaPayCollection :execrows
-- Puts the collection's reference under the poller's watch until
-- watch_ends_at; one already watched keeps its watch.
UPDATE billing.provider_intents
SET rail_state = COALESCE(rail_state, '{}'::jsonb) || jsonb_build_object('watch_ends_at', sqlc.arg(watch_ends_at)::text),
    next_attempt_at = sqlc.arg(now)::timestamptz, updated_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid
  AND intent_type = 'solana_pay' AND reference = sqlc.arg(reference)::text
  AND NOT COALESCE(rail_state ? 'watch_ends_at', false);

-- name: LockSolanaPayCollection :one
-- Every settlement of one collection's reference is serialized behind it.
SELECT * FROM billing.provider_intents
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid AND intent_type = 'solana_pay'
FOR UPDATE;

-- name: ClaimDueSolanaPayWatches :many
-- Cross-merchant poller claim. SKIP LOCKED plus the lease on next_attempt_at
-- hands each due watch to one replica per pass.
UPDATE billing.provider_intents r
SET next_attempt_at = sqlc.arg(lease_until)::timestamptz
FROM (
    SELECT d.merchant_id, d.id FROM billing.provider_intents d
    WHERE d.intent_type = 'solana_pay' AND d.rail_state ? 'watch_ends_at' AND d.next_attempt_at <= sqlc.arg(now)::timestamptz
    ORDER BY d.next_attempt_at
    LIMIT sqlc.arg(batch)::int
    FOR UPDATE SKIP LOCKED
) due
WHERE r.merchant_id = due.merchant_id AND r.id = due.id
RETURNING r.*;

-- name: NextSolanaPayWatch :one
-- When the poller next has a watched reference to read. No row: none.
SELECT d.next_attempt_at FROM billing.provider_intents d
WHERE d.intent_type = 'solana_pay' AND d.rail_state ? 'watch_ends_at'
ORDER BY d.next_attempt_at
LIMIT 1;

-- name: ScheduleSolanaPayWatch :exec
UPDATE billing.provider_intents SET next_attempt_at = sqlc.arg(next_attempt_at)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid
  AND intent_type = 'solana_pay' AND rail_state ? 'watch_ends_at';

-- name: SaveSolanaPayScan :exec
-- How far the reference's history is read: scan holds whichever of
-- seen_until, scan_stack and scan_below are set.
UPDATE billing.provider_intents
SET rail_state = (rail_state - ARRAY['seen_until', 'scan_stack', 'scan_below']::text[]) || sqlc.arg(scan)::jsonb
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid
  AND intent_type = 'solana_pay' AND rail_state ? 'watch_ends_at';

-- name: StoreSolanaPayBuiltTransaction :execrows
-- Compare-and-set on the previous build, so two concurrent wallet POSTs
-- cannot each hand out a different transaction.
UPDATE billing.provider_intents
SET rail_state = rail_state || jsonb_build_object('built_transaction', sqlc.arg(built_transaction)::text, 'built_valid_height', sqlc.arg(built_valid_height)::bigint::text),
    updated_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid
  AND intent_type = 'solana_pay' AND status = 'requires_action' AND transaction_id IS NULL AND rail_state ? 'watch_ends_at'
  AND (rail_state ->> 'built_valid_height')::bigint IS NOT DISTINCT FROM sqlc.narg(previous_valid_height)::bigint;

-- name: EndSolanaPayWatch :exec
-- The watch is over: its keys go and the poller reads the reference no more.
UPDATE billing.provider_intents
SET rail_state = rail_state - ARRAY['watch_ends_at', 'seen_until', 'scan_stack', 'scan_below', 'built_transaction', 'built_valid_height']::text[],
    updated_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid AND intent_type = 'solana_pay';

-- name: SolanaTransferRecorded :one
-- Whether a transfer is already a record of the merchant's finding of
-- finding_type (one finding per type), in any state.
SELECT EXISTS (
    SELECT 1 FROM billing.operator_findings f
    JOIN billing.operator_finding_records r ON r.merchant_id = f.merchant_id AND r.finding_id = f.id
    WHERE f.merchant_id = sqlc.arg(merchant_id)::uuid AND f.finding_type = sqlc.arg(finding_type)::text
      AND f.psp_id IS NULL AND f.cause_key = '' AND r.subject_key = sqlc.arg(subject_key)::text
)::boolean AS recorded;

-- name: SolanaTransferSettledElsewhere :one
-- Whether the transfer settled another of the merchant's collections.
SELECT EXISTS (
    SELECT 1 FROM billing.provider_intents
    WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND rail = 'solana' AND transaction_id = sqlc.arg(signature)::text AND id <> sqlc.arg(id)::uuid
)::boolean AS settled;
