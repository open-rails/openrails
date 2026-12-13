-- name: QueuePSPReads :many
-- Queues a read of each named subscription for reason, due at due_at; one
-- already waiting takes the reason too and is brought forward to it, and one
-- blocked is read again (its job blocks it again while its cause holds).
-- Answers the PSPs of the rows, already queued ones too: their job runs now
-- whatever it was doing.
INSERT INTO billing.psp_reads (merchant_id, subscription_id, psp_id, reasons, due_at)
SELECT s.merchant_id, s.id, s.psp_id, ARRAY[sqlc.arg(reason)::text], sqlc.arg(due_at)::timestamptz
FROM billing.subscriptions s
WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid AND s.id = ANY(sqlc.arg(ids)::uuid[]) AND s.deleted_at IS NULL
ON CONFLICT (merchant_id, subscription_id) DO UPDATE
SET reasons = CASE WHEN EXCLUDED.reasons <@ billing.psp_reads.reasons THEN billing.psp_reads.reasons ELSE billing.psp_reads.reasons || EXCLUDED.reasons END,
    due_at = LEAST(billing.psp_reads.due_at, EXCLUDED.due_at), blocked_by = NULL, updated_at = now()
RETURNING psp_id;

-- name: ListDuePSPReads :many
-- The PSP's subscriptions due by now and blocked by nothing: one read answers
-- every reason, imported says an import queued it, and preparatory that it
-- waits for more than its verification (a full read). Live subscriptions read
-- before ended ones (a verification never read before an import's, then oldest
-- due first), and ended subscriptions drain newest-ended first (undated last)
-- so recent cancellations settle ahead of older historical backfill.
SELECT r.subscription_id, r.attempts,
    (r.reasons && '{import,resolve_schedule}')::boolean AS imported,
    (r.reasons <> '{unverified}')::boolean AS preparatory,
    ('unverified' = ANY(r.reasons))::boolean AS verifying,
    (s.status = 'ended' OR s.deleted_at IS NOT NULL)::boolean AS ended
FROM billing.psp_reads r
JOIN billing.subscriptions s ON s.merchant_id = r.merchant_id AND s.id = r.subscription_id
WHERE r.merchant_id = sqlc.arg(merchant_id)::uuid AND r.psp_id = sqlc.arg(psp_id)::uuid AND r.due_at <= sqlc.arg(now)::timestamptz
  AND r.blocked_by IS NULL
ORDER BY (s.status = 'ended' OR s.deleted_at IS NOT NULL),
    ('unverified' = ANY(r.reasons) AND r.attempts = 0 AND NOT r.reasons && '{import,resolve_schedule,roster}') DESC,
    CASE WHEN s.status = 'ended' OR s.deleted_at IS NOT NULL THEN COALESCE(s.ended_at, s.canceled_at) END DESC NULLS LAST,
    r.due_at,
    CASE WHEN s.status = 'ended' OR s.deleted_at IS NOT NULL THEN r.subscription_id END DESC NULLS LAST,
    r.subscription_id
LIMIT sqlc.arg(row_limit)::int;

-- name: ListDuePSPReadsByRailRefs :many
-- The PSP's due, unblocked preparatory reads matching the given provider
-- subscription keys (hitting subscriptions_psp_id_rail_subscription_key_key).
-- Used by streaming bootstrap readers to settle live subscriptions page-by-page.
SELECT r.subscription_id, r.attempts,
    (r.reasons && '{import,resolve_schedule}')::boolean AS imported,
    (r.reasons <> '{unverified}')::boolean AS preparatory,
    ('unverified' = ANY(r.reasons))::boolean AS verifying
FROM billing.subscriptions s
JOIN billing.psp_reads r ON r.merchant_id = s.merchant_id AND r.subscription_id = s.id
WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid
  AND s.psp_id = sqlc.arg(psp_id)::uuid
  AND s.rail_subscription_key = ANY(sqlc.arg(rail_keys)::text[])
  AND s.rail_subscription_key IS NOT NULL
  AND s.deleted_at IS NULL
  AND r.psp_id = sqlc.arg(psp_id)::uuid
  AND r.due_at <= sqlc.arg(now)::timestamptz
  AND r.blocked_by IS NULL
  AND r.reasons <> '{unverified}'
ORDER BY r.due_at, r.subscription_id;

-- name: NextPSPReadDue :one
-- When the PSP's next row is due; no row when none waits but on a cause.
SELECT due_at
FROM billing.psp_reads
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND psp_id = sqlc.arg(psp_id)::uuid AND blocked_by IS NULL
ORDER BY due_at
LIMIT 1;

-- name: NextPreparatoryPSPReadDue :one
-- Live imports and requested reads must finish before the PSP's history and
-- catch-up start; historical ended rows drain in the background without
-- blocking Phase 2a history or hot-window catch-up completion.
SELECT r.due_at
FROM billing.psp_reads r
JOIN billing.subscriptions s ON s.merchant_id = r.merchant_id AND s.id = r.subscription_id
WHERE r.merchant_id = sqlc.arg(merchant_id)::uuid
  AND r.psp_id = sqlc.arg(psp_id)::uuid
  AND r.reasons <> '{unverified}'
  AND s.status IN ('active', 'past_due')
  AND s.deleted_at IS NULL
ORDER BY r.due_at
LIMIT 1;

-- name: HasPendingImportPSPReads :one
-- Whether any Phase 1 import or schedule-resolution read is still pending for
-- this PSP. Phase 3 residual sweep waits for Phase 1 import reads to drain,
-- without blocking on single-row 'requested' reads that Phase 3 itself queues
-- when a probed schedule turns out to be live at the provider.
SELECT EXISTS (
    SELECT 1 FROM billing.psp_reads
    WHERE merchant_id = sqlc.arg(merchant_id)::uuid
      AND psp_id = sqlc.arg(psp_id)::uuid
      AND reasons && '{import,resolve_schedule}'::text[]
)::boolean AS pending;

-- name: BlockPSPReads :execrows
-- The PSP's queued reads wait on a holding incident: none is read, and nothing
-- polls them, until it closes (ReleaseHeldReads).
UPDATE billing.psp_reads SET blocked_by = sqlc.arg(incident_id)::uuid, updated_at = now()
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND psp_id = sqlc.arg(psp_id)::uuid AND blocked_by IS NULL;

-- name: DeletePSPReads :exec
-- The subscriptions a read settled.
DELETE FROM billing.psp_reads
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND subscription_id = ANY(sqlc.arg(ids)::uuid[]);

-- name: DeferPSPReads :exec
-- The subscriptions whose read was failed or inconclusive, due again at
-- due_at. A decision read defers only a row that waits for nothing but its
-- verification: one queued for more stays due for its full read.
UPDATE billing.psp_reads
SET due_at = sqlc.arg(due_at)::timestamptz, attempts = attempts + 1, last_read_at = sqlc.arg(read_at)::timestamptz, last_error = sqlc.narg(last_error)::text, updated_at = now()
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND subscription_id = ANY(sqlc.arg(ids)::uuid[])
  AND (sqlc.arg(full_read)::boolean OR reasons = '{unverified}');

-- name: CooldownPSPReads :exec
-- When a provider-wide outage aborts a pass early, push remaining due unblocked
-- rows for that PSP forward to due_at without charging them an attempt so
-- RetryDue and due-count checks agree with unreadRetryCooldown.
UPDATE billing.psp_reads
SET due_at = GREATEST(due_at, sqlc.arg(due_at)::timestamptz), updated_at = now()
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND psp_id = sqlc.arg(psp_id)::uuid
  AND blocked_by IS NULL
  AND due_at <= sqlc.arg(now)::timestamptz;

-- name: ExpeditePSPReads :many
-- An operator refresh makes the merchant's unblocked queued reads due now, a
-- failed one's backoff included, leaving reads parked on a holding incident
-- blocked until that hold closes, and answers their PSPs, each once.
WITH expedited AS (
    UPDATE billing.psp_reads SET due_at = LEAST(due_at, sqlc.arg(now)::timestamptz), updated_at = now()
    WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND blocked_by IS NULL
    RETURNING psp_id
)
SELECT DISTINCT psp_id FROM expedited ORDER BY psp_id;

-- CROSS-MERCHANT: recover missed verification wake-ups by merchant and PSP.
-- name: ListDuePSPReadAccounts :many
SELECT r.merchant_id, r.psp_id
FROM billing.psp_reads r
JOIN billing.merchants m ON m.id = r.merchant_id
WHERE 'unverified' = ANY(r.reasons) AND r.due_at <= sqlc.arg(now)::timestamptz AND r.blocked_by IS NULL
  AND m.status = 'active' AND m.deleted_at IS NULL
GROUP BY r.merchant_id, r.psp_id
ORDER BY min(r.due_at), r.merchant_id, r.psp_id
LIMIT 500;

-- name: ParkInconclusivePSPReads :exec
-- A provider read answered but could not settle the subscription: replace
-- preparatory reasons with 'unverified', clear any prior error, record
-- last_read_at, bump attempts, and schedule the next check with exponential
-- backoff (1h -> 2h -> 4h -> 8h -> 16h -> 24h, and weekly once attempts >= 10)
-- so stalled, paused, or legacy zombie rows stop hammering provider APIs while
-- preserving unconfirmed/drift visibility.
-- A decision read (full_read = false) preserves any non-'unverified' reasons
-- queued while it ran (such as a person's 'requested' read) and leaves their
-- due_at untouched so they run their full read next.
INSERT INTO billing.psp_reads (merchant_id, subscription_id, psp_id, reasons, due_at, attempts, last_read_at, last_error)
SELECT s.merchant_id, s.id, s.psp_id, '{unverified}', sqlc.arg(read_at)::timestamptz + interval '1 hour', 1, sqlc.arg(read_at)::timestamptz, NULL
FROM billing.subscriptions s
WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid
  AND s.id = ANY(sqlc.arg(ids)::uuid[])
  AND s.deleted_at IS NULL
  AND s.collection_policy <> 'engine'
  AND s.rail_subscription_id IS NOT NULL
ON CONFLICT (merchant_id, subscription_id) DO UPDATE
SET reasons = CASE
        WHEN sqlc.arg(full_read)::boolean THEN '{unverified}'::text[]
        WHEN 'unverified' = ANY(billing.psp_reads.reasons) THEN billing.psp_reads.reasons
        ELSE array_append(billing.psp_reads.reasons, 'unverified')
    END,
    due_at = CASE
        WHEN sqlc.arg(full_read)::boolean OR billing.psp_reads.reasons = '{unverified}' THEN
            sqlc.arg(read_at)::timestamptz + CASE
                WHEN billing.psp_reads.attempts + 1 >= 10 THEN interval '7 days'
                WHEN billing.psp_reads.attempts + 1 >= 6 THEN interval '24 hours'
                WHEN billing.psp_reads.attempts + 1 = 5 THEN interval '16 hours'
                WHEN billing.psp_reads.attempts + 1 = 4 THEN interval '8 hours'
                WHEN billing.psp_reads.attempts + 1 = 3 THEN interval '4 hours'
                WHEN billing.psp_reads.attempts + 1 = 2 THEN interval '2 hours'
                ELSE interval '1 hour'
            END
        ELSE billing.psp_reads.due_at
    END,
    attempts = CASE
        WHEN sqlc.arg(full_read)::boolean OR billing.psp_reads.reasons = '{unverified}' THEN billing.psp_reads.attempts + 1
        ELSE billing.psp_reads.attempts
    END,
    last_read_at = sqlc.arg(read_at)::timestamptz,
    last_error = NULL,
    blocked_by = NULL,
    updated_at = now();

-- name: SettlePSPReads :exec
-- What a read settled: a full read clears every reason; a decision read clears
-- 'unverified' (a reason queued meanwhile waits for its full read). A row left
-- with no reason goes.
WITH settled AS (
    SELECT r.merchant_id, r.subscription_id,
        CASE WHEN sqlc.arg(full_read)::boolean THEN '{}'::text[] ELSE array_remove(r.reasons, 'unverified') END AS reasons
    FROM billing.psp_reads r
    WHERE r.merchant_id = sqlc.arg(merchant_id)::uuid AND r.subscription_id = ANY(sqlc.arg(ids)::uuid[])
    FOR UPDATE OF r
), gone AS (
    DELETE FROM billing.psp_reads d USING settled
    WHERE d.merchant_id = settled.merchant_id AND d.subscription_id = settled.subscription_id AND settled.reasons = '{}'
)
UPDATE billing.psp_reads u SET reasons = settled.reasons, updated_at = now()
FROM settled
WHERE u.merchant_id = settled.merchant_id AND u.subscription_id = settled.subscription_id
  AND settled.reasons <> '{}' AND NOT (u.reasons <@ settled.reasons);

-- name: ListSubscriptionRails :many
-- The named subscriptions' rails, statuses, provider ids, and completeness fields.
SELECT id, rail, status, dunning_state, provider_read_at, rail_subscription_id, started_at, ended_at, price_id
FROM billing.subscriptions
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = ANY(sqlc.arg(ids)::uuid[]) AND deleted_at IS NULL
ORDER BY id;

-- name: ListRosterGaps :many
-- Which of the PSP's live provider subscriptions the book neither holds nor
-- keeps unplaced (an open item of types names it): the roster
-- walk converges each.
SELECT r.ref::text AS ref
FROM unnest(sqlc.arg(refs)::text[]) AS r(ref)
WHERE NOT EXISTS (
    SELECT 1 FROM billing.subscriptions s
    WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid AND s.psp_id = sqlc.arg(psp_id)::uuid
      AND s.rail_subscription_id = r.ref AND s.deleted_at IS NULL)
  AND NOT EXISTS (
    SELECT 1 FROM billing.incident_items o
    JOIN billing.incidents f ON f.id = o.incident_id
    WHERE o.merchant_id = sqlc.arg(merchant_id)::uuid AND o.type = ANY(sqlc.arg(types)::text[])
      AND o.key = 'subscription:' || r.ref AND o.cleared_at IS NULL AND f.psp_id = sqlc.arg(psp_id)::uuid)
ORDER BY r.ref;

-- name: GetPSPRosterMark :one
-- When the PSP's live roster was last walked.
SELECT roster_watermark_at::timestamptz AS watermark_at
FROM billing.psp_sync_state
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND psp_id = sqlc.arg(psp_id)::uuid
  AND roster_watermark_at IS NOT NULL;

-- name: UpsertPSPRosterMark :exec
-- The PSP's live roster was walked whole at watermark_at.
INSERT INTO billing.psp_sync_state (merchant_id, psp_id, roster_watermark_at)
VALUES (sqlc.arg(merchant_id)::uuid, sqlc.arg(psp_id)::uuid, sqlc.arg(watermark_at)::timestamptz)
ON CONFLICT (merchant_id, psp_id, card_vault_id)
DO UPDATE SET
    roster_watermark_at = COALESCE(GREATEST(billing.psp_sync_state.roster_watermark_at, EXCLUDED.roster_watermark_at), EXCLUDED.roster_watermark_at, billing.psp_sync_state.roster_watermark_at),
    updated_at = now();
