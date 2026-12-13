-- A source's last webhook and a PSP's last pull and read watermarks. Every
-- statement names merchant_id explicitly. A source is a PSP or a custodian:
-- exactly one of psp_id and card_vault_id.

-- name: RecordWebhookAccepted :exec
-- Verified-accepted webhook: stamp the silence watermark.
INSERT INTO billing.psp_sync_state (merchant_id, psp_id, card_vault_id, last_webhook_at)
VALUES (sqlc.arg(merchant_id)::uuid, sqlc.narg(psp_id)::uuid, sqlc.narg(card_vault_id)::uuid, sqlc.arg(at)::timestamptz)
ON CONFLICT (merchant_id, psp_id, card_vault_id) DO UPDATE SET
    last_webhook_at = EXCLUDED.last_webhook_at,
    updated_at = now();

-- name: PSPMissedWebhooks :one
-- Whether a read's corrections of the PSP are changes a webhook should have
-- announced: the PSP has sent webhooks, and none since its previous pull
-- (last_pull_at still holds it during a refresh). A PSP that never sent one
-- (pull-only, or Solana, which has none) and a first pull count nothing.
SELECT EXISTS (
    SELECT 1 FROM billing.psp_sync_state
    WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND psp_id = sqlc.arg(psp_id)::uuid
      AND last_webhook_at < last_pull_at
)::boolean AS missed;

-- name: EnsureWebhookSource :exec
-- A source a delivery reached has a sync state row, so one whose deliveries
-- only ever fail verification still has a created_at its silence is
-- measured from.
INSERT INTO billing.psp_sync_state (merchant_id, psp_id, card_vault_id)
VALUES (sqlc.arg(merchant_id)::uuid, sqlc.narg(psp_id)::uuid, sqlc.narg(card_vault_id)::uuid)
ON CONFLICT (merchant_id, psp_id, card_vault_id) DO NOTHING;

-- name: StampWebhookPull :exec
-- Advance the PSP's pull watermark AFTER a refresh pass, so during the next
-- pass last_pull_at is the PREVIOUS pull the drift gate compares against.
INSERT INTO billing.psp_sync_state (merchant_id, psp_id, last_pull_at)
VALUES (sqlc.arg(merchant_id)::uuid, sqlc.arg(psp_id)::uuid, sqlc.arg(at)::timestamptz)
ON CONFLICT (merchant_id, psp_id, card_vault_id) DO UPDATE SET
    last_pull_at = EXCLUDED.last_pull_at,
    updated_at = now();

-- name: GetPSPRefreshWatermark :one
-- Exact account event coverage. A sibling account's refresh or a recent
-- health stamp while catching up historical windows cannot retire this job.
SELECT events_watermark_at::timestamptz AS watermark_at
FROM billing.psp_sync_state
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND psp_id = sqlc.arg(psp_id)::uuid
  AND events_watermark_at IS NOT NULL;

-- name: UpsertPSPRefreshWatermark :exec
INSERT INTO billing.psp_sync_state (merchant_id, psp_id, events_watermark_at)
VALUES (sqlc.arg(merchant_id)::uuid, sqlc.arg(psp_id)::uuid, sqlc.arg(watermark_at)::timestamptz)
ON CONFLICT (merchant_id, psp_id, card_vault_id)
DO UPDATE SET
    events_watermark_at = COALESCE(GREATEST(billing.psp_sync_state.events_watermark_at, EXCLUDED.events_watermark_at), EXCLUDED.events_watermark_at, billing.psp_sync_state.events_watermark_at),
    updated_at = now();
