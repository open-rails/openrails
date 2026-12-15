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

-- name: ListCCBillUnknownsByKey :many
-- The PSP's CCBill subscriptions among keys (billing.rail_subscription_key)
-- with a fact their source did not record, or, among signed, a start a
-- signup may date earlier than the evidence did.
SELECT id, customer_id, product_id, price_id, psp_id, rail_subscription_id, rail_subscription_key, status, end_reason, started_at, ended_at
FROM billing.subscriptions
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND psp_id = sqlc.arg(psp_id)::uuid AND rail_subscription_key = ANY(sqlc.arg(keys)::text[])
  AND rail = 'ccbill' AND deleted_at IS NULL
  AND (price_id IS NULL OR started_at IS NULL OR provider_read_at IS NULL OR rail_subscription_key = ANY(sqlc.arg(signed)::text[]) OR status = 'ended' AND end_reason = 'unknown');

-- name: ListCCBillEndedBookSubs :many
-- The PSP's canceled CCBill subscriptions among keys (billing.rail_subscription_key)
-- with an ended_at or scheduled cancel_at_period_end boundary that DataLink
-- expiry/rebill evidence may shorten to paid-through.
SELECT s.id, s.rail_subscription_key FROM billing.subscriptions s
WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid AND s.psp_id = sqlc.arg(psp_id)::uuid AND s.rail = 'ccbill'
  AND s.rail_subscription_key = ANY(sqlc.arg(keys)::text[]) AND s.deleted_at IS NULL
  AND ((s.status = 'ended' AND s.ended_at IS NOT NULL)
       OR (s.status = 'active' AND s.cancel_at_period_end AND s.current_period_ends_at IS NOT NULL));

-- name: CCBillHistoryFloor :one
-- The earliest known start among the PSP's subscriptions still waiting for
-- their price; no row when none waits with a known start.
SELECT started_at
FROM billing.subscriptions
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND psp_id = sqlc.arg(psp_id)::uuid
  AND deleted_at IS NULL AND price_id IS NULL AND started_at IS NOT NULL
ORDER BY started_at
LIMIT 1;

-- name: MarkCCBillSignupRead :exec
-- Records that CCBill's authoritative DataLink NEW signup settled an already-ended
-- subscription's start so history backfill does not keep walking back past it.
UPDATE billing.subscriptions
SET provider_read_at = COALESCE(provider_read_at, sqlc.arg(now)::timestamptz),
    updated_at = GREATEST(updated_at, sqlc.arg(now)::timestamptz)
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND id = sqlc.arg(id)::uuid
  AND status = 'ended'
  AND provider_read_at IS NULL
  AND deleted_at IS NULL;

-- name: CCBillHistoryWaitsForStart :one
-- Whether a subscription of the PSP waits for its start: one no read has
-- dated bounds no history read.
SELECT EXISTS (
    SELECT 1 FROM billing.subscriptions
    WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND psp_id = sqlc.arg(psp_id)::uuid
      AND deleted_at IS NULL AND (started_at IS NULL OR provider_read_at IS NULL)
) AS waits;

-- name: GetPSPHistoryMark :one
-- One of the PSP's history marks: history (read back to) or history_rows
-- (the earliest window answered with a row).
SELECT (CASE sqlc.arg(event_domain)::text
            WHEN 'history' THEN history_watermark_at
            WHEN 'history_rows' THEN history_rows_watermark_at
        END)::timestamptz AS watermark_at
FROM billing.psp_sync_state
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND psp_id = sqlc.arg(psp_id)::uuid
  AND ((sqlc.arg(event_domain)::text = 'history' AND history_watermark_at IS NOT NULL)
       OR (sqlc.arg(event_domain)::text = 'history_rows' AND history_rows_watermark_at IS NOT NULL));

-- name: UpsertPSPHistoryMark :exec
INSERT INTO billing.psp_sync_state (merchant_id, psp_id, history_watermark_at, history_rows_watermark_at)
SELECT sqlc.arg(merchant_id)::uuid,
       sqlc.arg(psp_id)::uuid,
       CASE WHEN sqlc.arg(event_domain)::text = 'history' THEN sqlc.arg(watermark_at)::timestamptz END,
       CASE WHEN sqlc.arg(event_domain)::text = 'history_rows' THEN sqlc.arg(watermark_at)::timestamptz END
WHERE sqlc.arg(event_domain)::text IN ('history', 'history_rows')
ON CONFLICT (merchant_id, psp_id, card_vault_id)
DO UPDATE SET
    history_watermark_at = COALESCE(LEAST(billing.psp_sync_state.history_watermark_at, EXCLUDED.history_watermark_at), EXCLUDED.history_watermark_at, billing.psp_sync_state.history_watermark_at),
    history_rows_watermark_at = COALESCE(LEAST(billing.psp_sync_state.history_rows_watermark_at, EXCLUDED.history_rows_watermark_at), EXCLUDED.history_rows_watermark_at, billing.psp_sync_state.history_rows_watermark_at),
    updated_at = now();

-- name: ListCCBillRefundOriginals :many
-- An anonymous refund can identify a charge only when exactly one can be its
-- original. Refund room does not prove which sale the provider reversed.
SELECT * FROM billing.payments p
WHERE p.merchant_id = sqlc.arg(merchant_id)::uuid
  AND p.psp_id = sqlc.arg(psp_id)::uuid
  AND p.subscription_id = sqlc.arg(subscription_id)::uuid
  AND p.currency = sqlc.arg(currency)::text
  AND p.reversal_kind IS NULL AND p.deleted_at IS NULL
  AND p.amount >= sqlc.arg(amount)::bigint
  AND p.occurred_at <= sqlc.arg(occurred_at)::timestamptz
  AND COALESCE(p.metadata->>'client_subacc', sqlc.arg(subaccount)::text) = sqlc.arg(subaccount)::text
LIMIT 2;

-- name: ListCCBillReversalReceipts :many
SELECT * FROM billing.payments p
WHERE p.merchant_id = sqlc.arg(merchant_id)::uuid
  AND p.psp_id = sqlc.arg(psp_id)::uuid
  AND p.subscription_id = sqlc.arg(subscription_id)::uuid
  AND p.currency = sqlc.arg(currency)::text
  AND p.reversal_kind = sqlc.arg(kind)::text AND p.status = 'succeeded' AND p.deleted_at IS NULL
  AND p.amount = -sqlc.arg(amount)::bigint
  AND (p.transaction_id = sqlc.arg(receipt_id)::text
       OR p.metadata->>'ccbill_datalink_receipt' = sqlc.arg(receipt_id)::text
       OR (p.metadata->>'source' = 'ccbill_datalink_history'
           AND p.metadata->>'client_subacc' = sqlc.arg(subaccount)::text
           AND p.occurred_at = sqlc.arg(occurred_at)::timestamptz));

-- name: ListCCBillChargebackCases :many
-- A DataLink row can match a known case only on its exact subscription and event.
SELECT d.* FROM billing.disputes d
JOIN billing.payments p ON p.merchant_id = d.merchant_id AND p.id = d.payment_id
WHERE d.merchant_id = sqlc.arg(merchant_id)::uuid
  AND d.psp_id = sqlc.arg(psp_id)::uuid
  AND p.psp_id = d.psp_id
  AND p.subscription_id = sqlc.arg(subscription_id)::uuid
  AND d.kind = 'chargeback'
  AND d.disputed_at = sqlc.arg(disputed_at)::timestamptz
  AND d.amount = sqlc.arg(amount)::bigint
  AND d.currency = sqlc.arg(currency)::text
  AND p.currency = d.currency AND p.reversal_kind IS NULL AND p.deleted_at IS NULL
  AND COALESCE(p.metadata->>'client_subacc', sqlc.arg(subaccount)::text) = sqlc.arg(subaccount)::text
LIMIT 2;

-- name: CountCCBillLiveSubscriptionsBySubaccount :many
SELECT COALESCE(rail_state->>'client_subacc', '')::text AS subaccount, count(*) AS members
FROM billing.subscriptions
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND psp_id = sqlc.arg(psp_id)::uuid
  AND rail = 'ccbill' AND collection_policy <> 'engine'
  AND status IN ('active', 'past_due') AND rail_subscription_key IS NOT NULL AND deleted_at IS NULL
GROUP BY 1;

-- name: LockCCBillRosterRead :one
SELECT reasons FROM billing.psp_reads
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND subscription_id = sqlc.arg(subscription_id)::uuid
FOR UPDATE;

-- name: CCBillRosterHasDecisionReads :one
SELECT EXISTS (
    SELECT 1 FROM billing.psp_reads
    WHERE merchant_id = sqlc.arg(merchant_id)::uuid
      AND subscription_id = ANY(sqlc.arg(ids)::uuid[])
      AND 'unverified' = ANY(reasons)
)::boolean AS has_decision_reads;
