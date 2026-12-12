-- name: GetPSPAppliedRefreshWatermark :one
SELECT applied_events_watermark_at::timestamptz AS watermark_at
FROM billing.psp_sync_state
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND psp_id = sqlc.arg(psp_id)::uuid
  AND applied_events_watermark_at IS NOT NULL;

-- name: UpsertPSPAppliedRefreshWatermark :exec
INSERT INTO billing.psp_sync_state (merchant_id, psp_id, applied_events_watermark_at)
VALUES (sqlc.arg(merchant_id)::uuid, sqlc.arg(psp_id)::uuid, sqlc.arg(watermark_at)::timestamptz)
ON CONFLICT (merchant_id, psp_id, card_vault_id) DO UPDATE
SET applied_events_watermark_at = GREATEST(billing.psp_sync_state.applied_events_watermark_at, EXCLUDED.applied_events_watermark_at),
    updated_at = now();

-- name: PSPRecoveryHistoryFloor :one
-- Only live obligations and unresolved accepted operations require recovery.
-- Historical completed payments do not make a healthy current book scan years.
SELECT COALESCE(min(at), sqlc.arg(fallback)::timestamptz)::timestamptz AS oldest_at FROM (
  SELECT COALESCE(current_period_starts_at, started_at) AS at FROM billing.subscriptions
    WHERE merchant_id=sqlc.arg(merchant_id)::uuid AND psp_id=sqlc.arg(psp_id)::uuid
      AND status IN ('active','past_due') AND deleted_at IS NULL
  UNION ALL
  SELECT COALESCE(i.period_starts_at, NULLIF(pi.payload->>'accepted_at','')::timestamptz, NULLIF(pi.result_evidence->>'submitted_at','')::timestamptz, pi.created_at)
    FROM billing.actions pi LEFT JOIN billing.invoices i ON i.merchant_id=pi.merchant_id AND i.id=pi.invoice_id
    WHERE pi.merchant_id=sqlc.arg(merchant_id)::uuid AND pi.psp_id=sqlc.arg(psp_id)::uuid
      AND pi.status IN ('pending','in_flight','unknown_needs_verify','failed_retryable')
  UNION ALL
  -- An unbound unpaid usage invoice may have charged on any known merchant
  -- account after the restored snapshot. Looking only at its newly selected
  -- card is not evidence that the old invoice was unpaid elsewhere.
  SELECT i.period_starts_at FROM billing.invoices i
    WHERE i.merchant_id=sqlc.arg(merchant_id)::uuid AND i.origin='usage'
      AND i.status IN ('open','uncollectible')
      AND EXISTS (SELECT 1 FROM billing.psps p WHERE p.merchant_id=i.merchant_id AND p.id=sqlc.arg(psp_id)::uuid AND p.rail IN ('nmi','stripe'))
) facts;

-- name: PSPHasUnresolvedFinancialFindings :one
-- A person's dismissal silences a notice; it does not settle a receipt. A
-- non-live PSP's unmatched object is settled when raised
-- (evidence.quiet_foreign).
SELECT EXISTS(SELECT 1 FROM billing.incidents f
 WHERE f.merchant_id=sqlc.arg(merchant_id)::uuid AND f.psp_id=sqlc.arg(psp_id)::uuid
   AND f.state <> 'resolved'
   AND f.type IN ('pull.charge.missing','pull.refund.missing','pull.reversal.unlinked',
     'pull.dispute.chargeback','drift.unlinked_schedule','drift.duplicate_billing','drift.terms_mismatch')
   AND NOT COALESCE(f.evidence @> '{"quiet_foreign":true}', false))::boolean;
