-- name: QueuePSPReads :many
-- Queues a read of each named subscription for reason, due at due_at; one
-- already waiting is brought forward to it, and one blocked is read again
-- (its job blocks it again while its cause holds). Answers the PSPs of the
-- rows, already queued ones too: their job runs now whatever it was doing.
INSERT INTO billing.psp_reads (merchant_id, subscription_id, psp_id, reason, due_at)
SELECT s.merchant_id, s.id, s.psp_id, sqlc.arg(reason)::text, sqlc.arg(due_at)::timestamptz
FROM billing.subscriptions s
WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid AND s.id = ANY(sqlc.arg(ids)::uuid[]) AND s.deleted_at IS NULL
ON CONFLICT (merchant_id, subscription_id, reason) DO UPDATE
SET due_at = LEAST(billing.psp_reads.due_at, EXCLUDED.due_at), blocked_by = NULL, updated_at = now()
RETURNING psp_id;

-- name: ListDuePSPReads :many
-- The PSP's subscriptions due by now and blocked by nothing, whatever their
-- reasons: one read answers every reason, and imported says an import queued
-- one. A
-- subscription not ended reads before an ended one, then oldest due first,
-- so what is live is known first.
SELECT s.id AS subscription_id, max(r.attempts)::int AS attempts,
    bool_or(r.reason IN ('import', 'resolve_schedule'))::boolean AS imported,
    bool_or(r.reason = 'unverified')::boolean AS verification,
    bool_or(r.reason <> 'unverified')::boolean AS preparatory
FROM billing.psp_reads r
JOIN billing.subscriptions s ON s.merchant_id = r.merchant_id AND s.id = r.subscription_id
WHERE r.merchant_id = sqlc.arg(merchant_id)::uuid AND r.psp_id = sqlc.arg(psp_id)::uuid AND r.due_at <= sqlc.arg(now)::timestamptz
  AND r.blocked_by IS NULL
GROUP BY s.merchant_id, s.id
ORDER BY (s.status = 'canceled' OR s.deleted_at IS NOT NULL),
    (bool_or(r.reason = 'unverified' AND r.attempts = 0) AND NOT bool_or(r.reason IN ('import', 'resolve_schedule', 'roster'))) DESC, min(r.due_at), s.id
LIMIT sqlc.arg(row_limit)::int;

-- name: NextPSPReadDue :one
-- When the PSP's next row is due; no row when none waits but on a cause.
SELECT due_at
FROM billing.psp_reads
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND psp_id = sqlc.arg(psp_id)::uuid AND blocked_by IS NULL
ORDER BY due_at
LIMIT 1;

-- name: NextPreparatoryPSPReadDue :one
-- Imports and requested reads must finish before the PSP's history starts.
SELECT due_at FROM billing.psp_reads
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND psp_id = sqlc.arg(psp_id)::uuid AND reason <> 'unverified'
ORDER BY due_at
LIMIT 1;

-- name: BlockPSPReads :execrows
-- The PSP's queued reads wait on cause: none is read, and nothing polls them,
-- until its release (ReleaseBlockedReads).
UPDATE billing.psp_reads SET blocked_by = sqlc.arg(cause)::text, updated_at = now()
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND psp_id = sqlc.arg(psp_id)::uuid AND blocked_by IS NULL;

-- name: DeletePSPReads :exec
-- The subscriptions a read settled.
DELETE FROM billing.psp_reads
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND subscription_id = ANY(sqlc.arg(ids)::uuid[]);

-- name: DeferPSPReads :exec
-- The subscriptions whose read was failed or inconclusive, due again at due_at:
-- every reason after a full read, only the verification after a decision read.
UPDATE billing.psp_reads
SET due_at = sqlc.arg(due_at)::timestamptz, attempts = attempts + 1, last_read_at = sqlc.arg(read_at)::timestamptz, last_error = sqlc.narg(last_error)::text, updated_at = now()
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND subscription_id = ANY(sqlc.arg(ids)::uuid[])
  AND (sqlc.arg(full_read)::boolean OR reason = 'unverified');

-- name: ExpeditePSPReads :many
-- An operator refresh makes the merchant's queued reads due now, a failed
-- one's backoff and a blocked one included (its job blocks it again while its
-- cause holds), and answers their PSPs, each once.
WITH expedited AS (
    UPDATE billing.psp_reads SET due_at = LEAST(due_at, sqlc.arg(now)::timestamptz), blocked_by = NULL, updated_at = now()
    WHERE merchant_id = sqlc.arg(merchant_id)::uuid
    RETURNING psp_id
)
SELECT DISTINCT psp_id FROM expedited ORDER BY psp_id;

-- CROSS-MERCHANT: recover missed verification wake-ups by merchant and PSP.
-- name: ListDuePSPReadAccounts :many
SELECT r.merchant_id, r.psp_id
FROM billing.psp_reads r
JOIN billing.merchants m ON m.id = r.merchant_id
WHERE r.reason = 'unverified' AND r.due_at <= sqlc.arg(now)::timestamptz AND r.blocked_by IS NULL
  AND m.status = 'active' AND m.deleted_at IS NULL
GROUP BY r.merchant_id, r.psp_id
ORDER BY min(r.due_at), r.merchant_id, r.psp_id
LIMIT 500;

-- name: CompleteOtherPSPReads :exec
-- What a read settled: a full read every reason but a verification still open,
-- a decision read only a verification it closed. An import's or a person's
-- read waits for its full read.
DELETE FROM billing.psp_reads
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND subscription_id = ANY(sqlc.arg(ids)::uuid[]) AND CASE
    WHEN reason = 'unverified' THEN NOT EXISTS (
        SELECT 1 FROM billing.subscriptions s WHERE s.merchant_id = billing.psp_reads.merchant_id
          AND s.id = billing.psp_reads.subscription_id AND s.status = 'unverified' AND s.deleted_at IS NULL)
    ELSE sqlc.arg(full_read)::boolean END;

-- name: ListSubscriptionRails :many
-- The named subscriptions' rails and provider ids.
SELECT id, rail, rail_subscription_id
FROM billing.subscriptions
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = ANY(sqlc.arg(ids)::uuid[]) AND deleted_at IS NULL
ORDER BY id;

-- name: ListRosterGaps :many
-- Which of the PSP's live provider subscriptions the book neither holds nor
-- keeps unplaced (an open record of findings_types names it): the roster
-- walk converges each.
SELECT r.ref::text AS ref
FROM unnest(sqlc.arg(refs)::text[]) AS r(ref)
WHERE NOT EXISTS (
    SELECT 1 FROM billing.subscriptions s
    WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid AND s.psp_id = sqlc.arg(psp_id)::uuid
      AND s.rail_subscription_id = r.ref AND s.deleted_at IS NULL)
  AND NOT EXISTS (
    SELECT 1 FROM billing.operator_finding_records o
    JOIN billing.operator_findings f ON f.merchant_id = o.merchant_id AND f.id = o.finding_id
    WHERE o.merchant_id = sqlc.arg(merchant_id)::uuid AND o.finding_type = ANY(sqlc.arg(finding_types)::text[])
      AND o.subject_key = 'subscription:' || r.ref AND o.cleared_at IS NULL AND f.psp_id = sqlc.arg(psp_id)::uuid)
ORDER BY r.ref;

-- name: GetPSPRosterMark :one
-- When the PSP's live roster was last walked.
SELECT watermark_at FROM billing.psp_refresh_watermarks
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND psp_id = sqlc.arg(psp_id)::uuid AND event_domain = 'roster';

-- name: UpsertPSPRosterMark :exec
-- The PSP's live roster was walked whole at watermark_at.
INSERT INTO billing.psp_refresh_watermarks (merchant_id, psp_id, event_domain, watermark_at)
VALUES (sqlc.arg(merchant_id)::uuid, sqlc.arg(psp_id)::uuid, 'roster', sqlc.arg(watermark_at)::timestamptz)
ON CONFLICT (merchant_id, psp_id, event_domain)
DO UPDATE SET watermark_at = EXCLUDED.watermark_at, updated_at = now();
