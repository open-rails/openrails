-- name: ListPendingActions :many
-- One merchant's provider operations still to run (pending, waiting to retry,
-- held for a read before any send, or in flight), filtered, in id order after
-- the cursor. A filter's blocker arrives as the predicate it means: the types
-- it names (any when null), whether only waiting system ones (unapproved_system)
-- and whether only ones not yet due.
SELECT * FROM billing.actions i
WHERE i.merchant_id = sqlc.arg(merchant_id)::uuid
  AND i.status IN ('pending', 'failed_retryable', 'unknown_needs_verify', 'in_flight')
  AND (sqlc.narg(ids)::uuid[] IS NULL OR i.id = ANY(sqlc.narg(ids)::uuid[]))
  AND (sqlc.narg(intent_type)::text IS NULL OR i.intent_type = sqlc.narg(intent_type)::text)
  AND (sqlc.narg(intent_types)::text[] IS NULL OR i.intent_type = ANY(sqlc.narg(intent_types)::text[]))
  AND (sqlc.narg(rail)::text IS NULL OR i.rail = sqlc.narg(rail)::text)
  AND (sqlc.narg(origin)::text IS NULL OR i.origin = sqlc.narg(origin)::text)
  AND (sqlc.narg(origin_reason)::text IS NULL OR i.origin_reason = sqlc.narg(origin_reason)::text)
  AND (sqlc.narg(subscription_id)::uuid IS NULL OR i.subscription_id = sqlc.narg(subscription_id)::uuid)
  AND (NOT sqlc.arg(unapproved_system)::boolean OR (i.origin = 'system' AND i.approved_at IS NULL))
  AND (sqlc.narg(due_after)::timestamptz IS NULL OR i.next_attempt_at > sqlc.narg(due_after)::timestamptz)
  AND (sqlc.narg(approved)::boolean IS NULL OR (i.approved_at IS NOT NULL) = sqlc.narg(approved)::boolean)
  AND i.id > sqlc.arg(after_id)::uuid
ORDER BY i.id
LIMIT sqlc.arg(row_limit)::int;

-- name: ApproveProviderIntents :many
-- A person approves the named waiting system operations, saying why: each
-- runs as that person's request from now. One held, or blocked on the merchant's limited
-- writes or held rebills (which hold only the system's), is due again at once.
-- One that is running, approved before, or not the system's is left.
UPDATE billing.actions
SET approved_at = sqlc.arg(now)::timestamptz,
    approved_by = sqlc.arg(approved_by)::text,
    approval_reason = sqlc.arg(approval_reason)::text,
    next_attempt_at = CASE WHEN last_failure_reason IS NOT NULL AND status IN ('pending', 'unknown_needs_verify')
                           THEN LEAST(next_attempt_at, sqlc.arg(now)::timestamptz) ELSE next_attempt_at END,
    blocked_by = CASE WHEN blocked_by IN (SELECT h.id FROM billing.incidents h WHERE h.merchant_id = sqlc.arg(merchant_id)::uuid
                          AND h.type = 'hold.controls' AND h.subject IN ('limited', 'rebills')) THEN NULL ELSE blocked_by END,
    updated_at = now()
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND id = ANY(sqlc.arg(ids)::uuid[])
  AND origin = 'system' AND approved_at IS NULL
  AND status IN ('pending', 'failed_retryable', 'unknown_needs_verify')
RETURNING *;

-- name: ApprovePendingAction :one
-- Approves one waiting system action, optionally binding a single-action
-- destructive_actions admission that clears a 'disarmed' control hold.
-- NEVER clears a 'readonly' control hold.
UPDATE billing.actions
SET approved_at = COALESCE(approved_at, sqlc.arg(now)::timestamptz),
    approved_by = COALESCE(approved_by, sqlc.arg(approved_by)::text),
    approval_reason = COALESCE(approval_reason, sqlc.arg(approval_reason)::text),
    destructive_action_id = COALESCE(destructive_action_id, sqlc.narg(destructive_action_id)::uuid),
    next_attempt_at = CASE WHEN last_failure_reason IS NOT NULL AND status IN ('pending', 'unknown_needs_verify')
                           THEN LEAST(next_attempt_at, sqlc.arg(now)::timestamptz) ELSE next_attempt_at END,
    blocked_by = CASE
        WHEN sqlc.arg(clear_holds)::boolean AND blocked_by IN (
            SELECT h.id FROM billing.incidents h
            WHERE h.merchant_id = sqlc.arg(merchant_id)::uuid
              AND h.type = 'hold.controls'
              AND (h.subject IN ('limited', 'rebills')
                   OR (sqlc.arg(clear_disarmed)::boolean AND h.subject = 'disarmed'))
        ) THEN NULL
        ELSE blocked_by
    END,
    updated_at = now()
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND id = sqlc.arg(id)::uuid
  AND origin = 'system'
  AND status IN ('pending', 'failed_retryable', 'unknown_needs_verify')
  AND (approved_at IS NULL OR (sqlc.arg(clear_disarmed)::boolean AND destructive_action_id IS NULL AND sqlc.narg(destructive_action_id)::uuid IS NOT NULL))
RETURNING *;

-- name: ListPendingActionItems :many
-- Lists a merchant's live/held billing.actions directly from indexed columns
-- (without decoding JSONB payloads), joined with whether a live processing
-- payment_collections row currently binds the action.
SELECT sqlc.embed(i),
       EXISTS (
           SELECT 1 FROM billing.payment_collections pc
           WHERE pc.merchant_id = i.merchant_id AND pc.action_id = i.id AND pc.status = 'processing'
       )::boolean AS has_live_collection
FROM billing.actions i
WHERE i.merchant_id = sqlc.arg(merchant_id)::uuid
  AND i.status IN ('pending', 'failed_retryable', 'unknown_needs_verify', 'in_flight')
  AND (sqlc.narg(category)::text IS NULL OR i.category = sqlc.narg(category)::text)
  AND i.id > sqlc.arg(after_id)::uuid
ORDER BY i.id
LIMIT sqlc.arg(row_limit)::int;
