-- Holds: work parked on a holding incident (actions.blocked_by,
-- psp_reads.blocked_by) and the open holding incidents the gate reads
-- (internal/holds).

-- name: ListOpenHolds :many
-- The open holding incidents of the merchant of merchant_types and the
-- deployment's of deployment_types: the gate's one read.
SELECT * FROM billing.incidents
WHERE state = 'open' AND (
    (merchant_id = sqlc.arg(merchant_id)::uuid AND type = ANY(sqlc.arg(merchant_types)::text[]))
    OR (merchant_id IS NULL AND type = ANY(sqlc.arg(deployment_types)::text[])))
ORDER BY opened_at, id;

-- name: LockOpenHold :one
-- A holding incident still open, share-locked until the transaction ends: work
-- parked on it in the same transaction is seen by its release.
SELECT id FROM billing.incidents
WHERE id = sqlc.arg(id)::uuid AND state = 'open'
FOR SHARE;

-- name: LockHeldOperationsForRelease :many
-- CROSS-MERCHANT: a batch of the actions a closed holding incident held,
-- in creation order. Their dispatch slots are recorded in the same transaction.
SELECT merchant_id, id, now()::timestamptz AS released_at FROM billing.actions
WHERE blocked_by = sqlc.arg(incident_id)::uuid
ORDER BY merchant_id, id
LIMIT sqlc.arg(row_limit)::int
FOR UPDATE;

-- name: ReleaseHeldOperations :exec
-- Unblock the locked actions and record the database-clock release slots.
UPDATE billing.actions a
SET blocked_by = NULL, next_attempt_at = LEAST(a.next_attempt_at, now()),
    dispatch_at = slot.dispatch_at, updated_at = now()
FROM unnest(sqlc.arg(merchant_ids)::uuid[], sqlc.arg(ids)::uuid[], sqlc.arg(dispatch_times)::timestamptz[])
    AS slot(merchant_id, id, dispatch_at)
WHERE a.merchant_id = slot.merchant_id AND a.id = slot.id;

-- name: ReleaseHeldReads :many
-- The PSP reads a closed holding incident held, each due now; each PSP once,
-- for its job's wake.
WITH released AS (
    UPDATE billing.psp_reads
    SET blocked_by = NULL, due_at = LEAST(due_at, now()), updated_at = now()
    WHERE blocked_by = sqlc.arg(incident_id)::uuid
    RETURNING merchant_id, psp_id
)
SELECT DISTINCT merchant_id, psp_id FROM released ORDER BY merchant_id, psp_id;

-- name: CountHeldOperations :many
-- The operations parked on a holding incident, by type.
SELECT intent_type, count(*)::bigint AS operations FROM billing.actions
WHERE blocked_by = sqlc.arg(incident_id)::uuid
GROUP BY intent_type
ORDER BY intent_type;

-- name: CountHeldReads :one
-- The PSP reads parked on a holding incident.
SELECT count(*)::bigint FROM billing.psp_reads WHERE blocked_by = sqlc.arg(incident_id)::uuid;

-- name: HoldHasWork :one
-- Whether anything still waits on a holding incident: an operation or a read
-- parked on it, or an open item but its own (a held renewal or ending).
SELECT (EXISTS (
    SELECT 1 FROM billing.actions WHERE blocked_by = sqlc.arg(incident_id)::uuid
) OR EXISTS (
    SELECT 1 FROM billing.psp_reads WHERE blocked_by = sqlc.arg(incident_id)::uuid
) OR EXISTS (
    SELECT 1 FROM billing.incident_items
    WHERE incident_id = sqlc.arg(incident_id)::uuid AND cleared_at IS NULL AND key <> sqlc.arg(own_key)::text
))::boolean AS waiting;

-- name: ListOpenHoldingIncidents :many
-- CROSS-MERCHANT: the open incidents of holding types, a page after the
-- cursor: the recheck's walk, which costs the open holds, not what they hold.
SELECT * FROM billing.incidents
WHERE state = 'open' AND type = ANY(sqlc.arg(types)::text[]) AND id > sqlc.arg(after_id)::uuid
ORDER BY id
LIMIT sqlc.arg(row_limit)::int;

-- name: ListOpenControlHolds :many
-- CROSS-MERCHANT: the open hold.controls incidents of subjects, every
-- merchant's: arming the book lifts them everywhere.
SELECT id, merchant_id::uuid AS merchant_id, subject FROM billing.incidents
WHERE state = 'open' AND type = 'hold.controls' AND subject = ANY(sqlc.arg(subjects)::text[]) AND merchant_id IS NOT NULL
ORDER BY id;

-- name: PSPFailingSince :one
-- Since when the PSP's reads have failed for want of an answer; NULL while
-- they succeed or fail for another reason.
SELECT failing_since FROM billing.psp_sync_state
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND psp_id = sqlc.arg(psp_id)::uuid AND failure = 'unreachable';

-- name: HoldResetAt :one
-- A person's last resolution of a holding incident of a type and subject,
-- the merchant's or the deployment's: a breaker's reset restarts its
-- windows, an erasure hold's its budget.
SELECT coalesce(max(resolved_at), 'epoch'::timestamptz)::timestamptz AS reset_at FROM billing.incidents
WHERE type = sqlc.arg(type)::text AND subject = sqlc.arg(subject)::text
  AND merchant_id IS NOT DISTINCT FROM sqlc.narg(merchant_id)::uuid AND psp_id IS NULL
  AND state = 'resolved' AND resolved_by IS NOT NULL;

-- name: ListHeldOperations :many
-- The operations parked on a holding incident, oldest first.
SELECT id FROM billing.actions
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND blocked_by = sqlc.arg(incident_id)::uuid
ORDER BY id
LIMIT sqlc.arg(row_limit)::int;
