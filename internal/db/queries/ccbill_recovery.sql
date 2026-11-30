-- name: ListCCBillProductPrices :many
-- The provider prices of a product on a CCBill PSP, archived ones too: a
-- retired billing option still rebills the members who bought it.
SELECT sqlc.embed(price), binding.recurring_billing_option_id, binding.flex_id
FROM billing.prices price
JOIN billing.price_psp_bindings binding ON binding.merchant_id = price.merchant_id AND binding.price_id = price.id
JOIN billing.psps psp ON psp.merchant_id = binding.merchant_id AND psp.id = binding.psp_id
WHERE binding.merchant_id = sqlc.arg(merchant_id)::uuid AND binding.psp_id = sqlc.arg(psp_id)::uuid AND psp.rail = 'ccbill'
  AND price.provider_owned AND price.product_id = sqlc.arg(product_id)::uuid
ORDER BY price.created_at, price.id;

-- name: RecoverCCBillEndReason :execrows
-- An end whose reason was unknown takes the one CCBill's record states, and
-- the cancel's decision when it dates it; note names the record.
UPDATE billing.subscriptions
SET cancel_type = sqlc.arg(cancel_type)::text,
    canceled_at = COALESCE(canceled_at, CASE WHEN sqlc.narg(canceled_at)::timestamptz IS NOT NULL THEN LEAST(sqlc.narg(canceled_at)::timestamptz, ended_at) END),
    cancel_feedback = COALESCE(cancel_feedback || '; ', '') || sqlc.arg(note)::text,
    lifecycle_rev = lifecycle_rev + 1, updated_at = now()
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid AND status = 'canceled' AND cancel_type = 'unknown';

-- name: ListCCBillUnknowns :many
-- The named CCBill subscriptions with a fact their source did not record:
-- their price, start or end, or why they ended.
SELECT id, customer_id, product_id, price_id, psp_id, rail_subscription_id, status, cancel_type, start_known, started_at, end_known, ended_at
FROM billing.subscriptions
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = ANY(sqlc.arg(ids)::uuid[]) AND rail = 'ccbill' AND deleted_at IS NULL
  AND rail_subscription_id IS NOT NULL
  AND (price_id IS NULL OR NOT start_known OR started_at IS NULL OR NOT end_known OR status = 'canceled' AND cancel_type = 'unknown')
ORDER BY id;

-- name: ListCCBillUnknownsByKey :many
-- The PSP's CCBill subscriptions among keys (billing.rail_subscription_key)
-- with a fact their source did not record.
SELECT id, customer_id, product_id, price_id, psp_id, rail_subscription_id, rail_subscription_key, status, cancel_type, start_known, started_at, end_known, ended_at
FROM billing.subscriptions
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND psp_id = sqlc.arg(psp_id)::uuid AND rail_subscription_key = ANY(sqlc.arg(keys)::text[])
  AND rail = 'ccbill' AND deleted_at IS NULL
  AND (price_id IS NULL OR NOT start_known OR started_at IS NULL OR NOT end_known OR status = 'canceled' AND cancel_type = 'unknown');

-- name: CCBillHistoryFloor :one
-- The earliest known start among the PSP's subscriptions still waiting for
-- their price; no row when none waits with a known start.
SELECT started_at
FROM billing.subscriptions
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND psp_id = sqlc.arg(psp_id)::uuid
  AND deleted_at IS NULL AND price_id IS NULL AND start_known AND started_at IS NOT NULL
ORDER BY started_at
LIMIT 1;

-- name: CCBillHistoryWaitsForStart :one
-- Whether a subscription of the PSP waits for its start: a start its source
-- did not record bounds no read.
SELECT EXISTS (
    SELECT 1 FROM billing.subscriptions
    WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND psp_id = sqlc.arg(psp_id)::uuid
      AND deleted_at IS NULL AND (NOT start_known OR started_at IS NULL)
) AS waits;

-- name: GetPSPHistoryMark :one
-- One of the PSP's history marks: history (read back to) or history_rows
-- (the earliest window answered with a row).
SELECT watermark_at FROM billing.psp_refresh_watermarks
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND psp_id = sqlc.arg(psp_id)::uuid AND event_domain = sqlc.arg(event_domain)::text
  AND event_domain IN ('history', 'history_rows');

-- name: UpsertPSPHistoryMark :exec
INSERT INTO billing.psp_refresh_watermarks (merchant_id, psp_id, event_domain, watermark_at)
SELECT sqlc.arg(merchant_id)::uuid, sqlc.arg(psp_id)::uuid, sqlc.arg(event_domain)::text, sqlc.arg(watermark_at)::timestamptz
WHERE sqlc.arg(event_domain)::text IN ('history', 'history_rows')
ON CONFLICT (merchant_id, psp_id, event_domain)
DO UPDATE SET watermark_at = EXCLUDED.watermark_at, updated_at = now();

-- name: DeletePSPHistoryWatermark :exec
-- The PSP's history is read back again from now.
DELETE FROM billing.psp_refresh_watermarks
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND psp_id = sqlc.arg(psp_id)::uuid AND event_domain IN ('history', 'history_rows');
