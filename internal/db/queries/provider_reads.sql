-- name: ProviderReadProgress :many
-- Each named PSP's catch-up: its imported subscriptions still waiting for a
-- read of its provider and those read (done_recently in the last hour, on the
-- database clock that stamps a record's updated_at), and the subscriptions
-- whose reads are queued. A verification keeps its own pace and is no
-- catch-up.
WITH import_progress AS (
    SELECT r.psp_id,
        count(DISTINCT r.object_id) FILTER (WHERE r.state IN ('awaiting_schedule', 'awaiting_read'))::bigint AS waiting,
        count(DISTINCT r.object_id) FILTER (WHERE r.state IN ('read', 'unresolved'))::bigint AS done,
        count(DISTINCT r.object_id) FILTER (WHERE r.state IN ('read', 'unresolved') AND r.updated_at >= now() - interval '1 hour')::bigint AS done_recently
    FROM billing.import_records r
    WHERE r.merchant_id = sqlc.arg(merchant_id)::uuid
      AND r.psp_id = ANY(sqlc.arg(psp_ids)::uuid[])
      AND r.kind = 'subscription'
      AND r.state IN ('awaiting_schedule', 'awaiting_read', 'read', 'unresolved')
    GROUP BY r.psp_id
),
queued_reads AS (
    SELECT q.psp_id,
        count(*)::bigint AS queued
    FROM billing.psp_reads q
    WHERE q.merchant_id = sqlc.arg(merchant_id)::uuid
      AND q.psp_id = ANY(sqlc.arg(psp_ids)::uuid[])
      AND q.reasons <> '{unverified}'
    GROUP BY q.psp_id
)
SELECT p.id AS psp_id,
    COALESCE(ip.waiting, 0)::bigint AS waiting,
    COALESCE(ip.done, 0)::bigint AS done,
    COALESCE(ip.done_recently, 0)::bigint AS done_recently,
    COALESCE(qr.queued, 0)::bigint AS queued
FROM billing.psps p
LEFT JOIN import_progress ip ON ip.psp_id = p.id
LEFT JOIN queued_reads qr ON qr.psp_id = p.id
WHERE p.merchant_id = sqlc.arg(merchant_id)::uuid AND p.id = ANY(sqlc.arg(psp_ids)::uuid[])
ORDER BY p.id;

-- name: ListReadableSubscriptions :many
-- The PSP's subscriptions a person named, by id or by customer, that its
-- provider can be asked for.
SELECT s.id FROM billing.subscriptions s
WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid AND s.psp_id = sqlc.arg(psp_id)::uuid
  AND s.deleted_at IS NULL AND s.rail_subscription_id IS NOT NULL
  AND (s.id = ANY(sqlc.arg(ids)::uuid[]) OR s.customer_id = ANY(sqlc.arg(customer_ids)::uuid[]))
ORDER BY s.id
LIMIT sqlc.arg(row_limit)::int;

-- name: GetPSPTransactionsMark :one
-- The instant through which the daily read has read the PSP's new
-- transactions, and how many its latest window answered.
SELECT watermark_at, rows_read FROM billing.psp_refresh_watermarks
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND psp_id = sqlc.arg(psp_id)::uuid AND event_domain = 'transactions';

-- name: UpsertPSPTransactionsMark :exec
-- The daily read has read the PSP's new transactions through watermark_at,
-- rows_read of them in its latest window (null: it read none, only began).
INSERT INTO billing.psp_refresh_watermarks (merchant_id, psp_id, event_domain, watermark_at, rows_read)
VALUES (sqlc.arg(merchant_id)::uuid, sqlc.arg(psp_id)::uuid, 'transactions', sqlc.arg(watermark_at)::timestamptz, sqlc.narg(rows_read)::int)
ON CONFLICT (merchant_id, psp_id, event_domain)
DO UPDATE SET watermark_at = EXCLUDED.watermark_at, rows_read = EXCLUDED.rows_read, updated_at = now();

-- name: GetPSPVaultHydrationState :one
-- Background vault-card hydration state stored on the PSP's history watermark
-- row: NULL = not yet queued, 1 = queued/in-progress, 2 = completed.
SELECT rows_read FROM billing.psp_refresh_watermarks
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND psp_id = sqlc.arg(psp_id)::uuid
  AND event_domain = 'history';

-- name: LockPSPVaultHydrationState :one
-- Locks the PSP's history watermark row so vault hydration enqueue and state
-- transition execute atomically in one transaction.
SELECT rows_read FROM billing.psp_refresh_watermarks
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND psp_id = sqlc.arg(psp_id)::uuid
  AND event_domain = 'history'
FOR UPDATE;

-- name: SetPSPVaultHydrationState :execrows
-- Monotonically advances the vault hydration state (1 = queued, 2 = completed)
-- on the PSP's history watermark row without altering watermark_at.
UPDATE billing.psp_refresh_watermarks
SET rows_read = sqlc.arg(state)::int, updated_at = now()
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND psp_id = sqlc.arg(psp_id)::uuid
  AND event_domain = 'history'
  AND (rows_read IS NULL OR rows_read < sqlc.arg(state)::int);

-- name: GetPSPResidualSweepState :one
-- Phase 3 post-history residual sweep state stored on the PSP's history_rows
-- watermark row: NULL = not yet queued, 1 = queued/in-progress, 2 = completed.
SELECT rows_read FROM billing.psp_refresh_watermarks
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND psp_id = sqlc.arg(psp_id)::uuid
  AND event_domain = 'history_rows';

-- name: LockPSPResidualSweepState :one
-- Locks the PSP's history_rows watermark row so residual sweep enqueue and
-- state transition execute atomically in one transaction.
SELECT rows_read FROM billing.psp_refresh_watermarks
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND psp_id = sqlc.arg(psp_id)::uuid
  AND event_domain = 'history_rows'
FOR UPDATE;

-- name: SetPSPResidualSweepState :execrows
-- Monotonically advances the Phase 3 residual sweep state (1 = queued,
-- 2 = completed) on the PSP's history_rows watermark row without altering
-- watermark_at.
UPDATE billing.psp_refresh_watermarks
SET rows_read = sqlc.arg(state)::int, updated_at = now()
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND psp_id = sqlc.arg(psp_id)::uuid
  AND event_domain = 'history_rows'
  AND (rows_read IS NULL OR rows_read < sqlc.arg(state)::int);
