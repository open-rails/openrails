-- name: ProviderReadProgress :many
-- Each named PSP's catch-up: its imported subscriptions still waiting for a
-- read of its provider and those actually read (excluding unresolved rows from
-- done, and excluding soft-deleted or already-ended unlinked subscriptions that
-- have no queued schedule-resolution read from waiting), plus all subscriptions
-- whose reads are queued (aligned with ListPSPConnections).
WITH import_progress AS (
    SELECT r.psp_id,
        count(DISTINCT r.object_id) FILTER (
            WHERE r.state IN ('awaiting_schedule', 'awaiting_read')
              AND NOT (
                  s.id IS NOT NULL
                  AND (
                      s.deleted_at IS NOT NULL
                      OR (
                          s.status = 'ended'
                          AND s.rail_subscription_id IS NULL
                          AND (
                              r.state = 'awaiting_read'
                              OR NOT EXISTS (
                                  SELECT 1 FROM billing.psp_reads pr
                                  WHERE pr.merchant_id = r.merchant_id
                                    AND pr.subscription_id = r.object_id
                              )
                          )
                      )
                  )
              )
        )::bigint AS waiting,
        count(DISTINCT r.object_id) FILTER (WHERE r.state = 'read')::bigint AS done,
        count(DISTINCT r.object_id) FILTER (WHERE r.state = 'read' AND r.updated_at >= now() - interval '1 hour')::bigint AS done_recently
    FROM billing.import_records r
    LEFT JOIN billing.subscriptions s
      ON s.merchant_id = r.merchant_id
     AND s.id = r.object_id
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

-- name: LiveProviderReadProgress :many
-- Each named PSP's live catch-up progress for GET /v1/provider-reads:
-- imported live/active subscriptions still waiting for a read, those read
-- (and how many in the last hour), plus live (or explicitly operator-requested)
-- queued reads (aligned with ListPSPConnections). Historical ended subscriptions
-- that are skipped from per-subscription reads or settled in bulk by psp_history
-- are excluded so Catch-up progress and ETA reflect active subscriptions being
-- verified.
WITH import_progress AS (
    SELECT r.psp_id,
        count(DISTINCT r.object_id) FILTER (
            WHERE r.state IN ('awaiting_schedule', 'awaiting_read')
              AND NOT (
                  r.state = 'awaiting_read'
                  AND s.provider_read_at IS NOT NULL
                  AND NOT EXISTS (
                      SELECT 1 FROM billing.psp_reads pr
                      WHERE pr.merchant_id = r.merchant_id
                        AND pr.subscription_id = r.object_id
                  )
              )
        )::bigint AS waiting,
        count(DISTINCT r.object_id) FILTER (
            WHERE r.state = 'read'
        )::bigint AS done,
        count(DISTINCT r.object_id) FILTER (
            WHERE r.state = 'read'
              AND r.updated_at >= now() - interval '1 hour'
        )::bigint AS done_recently
    FROM billing.import_records r
    JOIN billing.subscriptions s
      ON s.merchant_id = r.merchant_id
     AND s.id = r.object_id
    WHERE r.merchant_id = sqlc.arg(merchant_id)::uuid
      AND r.psp_id = ANY(sqlc.arg(psp_ids)::uuid[])
      AND r.kind = 'subscription'
      AND r.state IN ('awaiting_schedule', 'awaiting_read', 'read', 'unresolved')
      AND s.deleted_at IS NULL
      AND s.status IN ('active', 'past_due')
    GROUP BY r.psp_id
),
queued_reads AS (
    SELECT q.psp_id,
        count(*)::bigint AS queued
    FROM billing.psp_reads q
    JOIN billing.subscriptions s
      ON s.merchant_id = q.merchant_id
     AND s.id = q.subscription_id
    WHERE q.merchant_id = sqlc.arg(merchant_id)::uuid
      AND q.psp_id = ANY(sqlc.arg(psp_ids)::uuid[])
      AND s.deleted_at IS NULL
      AND (s.status IN ('active', 'past_due') OR 'requested' = ANY(q.reasons))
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
-- Monotonic: concurrent or slower reads never move the watermark backwards.
INSERT INTO billing.psp_refresh_watermarks (merchant_id, psp_id, event_domain, watermark_at, rows_read)
VALUES (sqlc.arg(merchant_id)::uuid, sqlc.arg(psp_id)::uuid, 'transactions', sqlc.arg(watermark_at)::timestamptz, sqlc.narg(rows_read)::int)
ON CONFLICT (merchant_id, psp_id, event_domain)
DO UPDATE SET
    watermark_at = GREATEST(billing.psp_refresh_watermarks.watermark_at, EXCLUDED.watermark_at),
    rows_read = CASE
        WHEN EXCLUDED.watermark_at > billing.psp_refresh_watermarks.watermark_at THEN EXCLUDED.rows_read
        WHEN EXCLUDED.watermark_at = billing.psp_refresh_watermarks.watermark_at THEN COALESCE(EXCLUDED.rows_read, billing.psp_refresh_watermarks.rows_read)
        ELSE billing.psp_refresh_watermarks.rows_read
    END,
    updated_at = now();

-- name: GetPSPVaultHydrationState :one
-- Background vault-card hydration state on the PSP's sync-state row:
-- NULL = not yet queued, 'queued' = queued/in-progress, 'completed' = done.
SELECT vault_hydration_state FROM billing.psp_sync_state
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND psp_id = sqlc.arg(psp_id)::uuid;

-- name: LockPSPVaultHydrationState :one
-- Ensures the PSP's sync-state row exists and locks it for update so vault
-- hydration enqueue and state transition execute atomically in one transaction.
INSERT INTO billing.psp_sync_state (merchant_id, psp_id)
VALUES (sqlc.arg(merchant_id)::uuid, sqlc.arg(psp_id)::uuid)
ON CONFLICT (merchant_id, psp_id, card_vault_id) DO UPDATE
SET updated_at = psp_sync_state.updated_at
RETURNING vault_hydration_state;

-- name: SetPSPVaultHydrationState :execrows
-- Monotonically advances vault_hydration_state ('queued' -> 'completed') on
-- the PSP's sync-state row.
INSERT INTO billing.psp_sync_state (merchant_id, psp_id, vault_hydration_state)
VALUES (sqlc.arg(merchant_id)::uuid, sqlc.arg(psp_id)::uuid, sqlc.arg(state)::text)
ON CONFLICT (merchant_id, psp_id, card_vault_id) DO UPDATE
SET vault_hydration_state = EXCLUDED.vault_hydration_state,
    updated_at = now()
WHERE psp_sync_state.vault_hydration_state IS NULL
   OR (psp_sync_state.vault_hydration_state = 'queued' AND EXCLUDED.vault_hydration_state = 'completed');

-- name: GetPSPResidualSweepState :one
-- Phase 3 post-history residual sweep state on the PSP's sync-state row:
-- NULL = not yet queued, 'queued' = queued/in-progress, 'completed' = done.
SELECT residual_sweep_state FROM billing.psp_sync_state
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND psp_id = sqlc.arg(psp_id)::uuid;

-- name: LockPSPResidualSweepState :one
-- Ensures the PSP's sync-state row exists and locks it for update so residual
-- sweep enqueue and state transition execute atomically in one transaction.
INSERT INTO billing.psp_sync_state (merchant_id, psp_id)
VALUES (sqlc.arg(merchant_id)::uuid, sqlc.arg(psp_id)::uuid)
ON CONFLICT (merchant_id, psp_id, card_vault_id) DO UPDATE
SET updated_at = psp_sync_state.updated_at
RETURNING residual_sweep_state;

-- name: SetPSPResidualSweepState :execrows
-- Monotonically advances residual_sweep_state ('queued' -> 'completed') on
-- the PSP's sync-state row.
INSERT INTO billing.psp_sync_state (merchant_id, psp_id, residual_sweep_state)
VALUES (sqlc.arg(merchant_id)::uuid, sqlc.arg(psp_id)::uuid, sqlc.arg(state)::text)
ON CONFLICT (merchant_id, psp_id, card_vault_id) DO UPDATE
SET residual_sweep_state = EXCLUDED.residual_sweep_state,
    updated_at = now()
WHERE psp_sync_state.residual_sweep_state IS NULL
   OR (psp_sync_state.residual_sweep_state = 'queued' AND EXCLUDED.residual_sweep_state = 'completed');
