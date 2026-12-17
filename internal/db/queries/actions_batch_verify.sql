-- Batch verification queries for unknown_needs_verify actions on one PSP.

-- Serializes concurrent unknown-outcome batch claims per (merchant, psp)
-- across workers and replicas for the duration of the claim transaction, so
-- simultaneous wakes coalesce into one batch instead of splitting rows.
-- name: LockUnknownBatchForPSP :exec
SELECT pg_advisory_xact_lock(
    hashtextextended('openrails.unknown_batch:' || sqlc.arg(merchant_id)::uuid::text || ':' || sqlc.arg(psp_id)::uuid::text, 0)
);

-- Claims up to row_limit due unknown_needs_verify actions on one PSP for a
-- single batch verification pass, always prioritizing trigger_id when claimable.
-- method_delete stays on its dedicated single-operation VerifyByID path.
-- name: ClaimDueUnknownActionsForPSP :many
WITH claimed AS MATERIALIZED (
    SELECT a.id
    FROM billing.actions a
    WHERE a.merchant_id = sqlc.arg(merchant_id)::uuid
      AND a.psp_id = sqlc.arg(psp_id)::uuid
      AND a.status = 'unknown_needs_verify'
      AND a.blocked_by IS NULL
      AND (a.dispatch_at IS NULL OR a.dispatch_at <= now())
      AND a.intent_type <> 'method_delete'
      AND (a.id = sqlc.arg(trigger_id)::uuid OR a.next_attempt_at <= sqlc.arg(due_before)::timestamptz)
      AND (a.lease_expires_at IS NULL OR a.lease_expires_at <= now())
    ORDER BY (a.id = sqlc.arg(trigger_id)::uuid) DESC, a.next_attempt_at, a.id
    LIMIT sqlc.arg(row_limit)::int
    FOR UPDATE SKIP LOCKED
)
UPDATE billing.actions a
SET lease_expires_at = now() + make_interval(secs => sqlc.arg(lease_seconds)::float8),
    claim_token = a.claim_token + 1,
    updated_at = now()
FROM claimed
WHERE a.merchant_id = sqlc.arg(merchant_id)::uuid
  AND a.id = claimed.id
RETURNING a.*;

-- Lists open unknown_needs_verify actions on one PSP whose order reference
-- (action id or renewal order_reference) matches any ref observed by a PSP
-- batch transaction read, so the batch read verifies or wakes them directly.
-- name: ListUnknownActionsByOrderRefs :many
SELECT id FROM billing.actions
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND psp_id = sqlc.arg(psp_id)::uuid
  AND status = 'unknown_needs_verify'
  AND (
      id = ANY(sqlc.arg(refs)::uuid[])
      OR (
          intent_type IN ('subscription_collection', 'manual_rebill')
          AND payload->>'order_reference' = ANY(sqlc.arg(ref_texts)::text[])
      )
  )
ORDER BY id;

-- Lists open unknown_needs_verify actions on one PSP whose idempotency key
-- matches any key observed by a PSP batch read (e.g. Stripe refund metadata).
-- name: ListUnknownActionsByIdempotencyKeys :many
SELECT id FROM billing.actions
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND psp_id = sqlc.arg(psp_id)::uuid
  AND status = 'unknown_needs_verify'
  AND idempotency_key = ANY(sqlc.arg(keys)::text[])
ORDER BY id;
