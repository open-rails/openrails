-- Active, verified, renewing subscriptions entering an upcoming renewal
-- reminder window. Uses the existing partial indexes on billing.subscriptions.

-- CROSS-MERCHANT: merchants with at least one active, verified, renewing
-- subscription whose current_period_ends_at falls in (now, horizon], a page
-- after the cursor.
-- name: ListRenewalReminderMerchants :many
SELECT DISTINCT s.merchant_id
FROM billing.subscriptions s
WHERE s.status = 'active'
  AND (s.collection_policy = 'engine' OR s.provider_read_at IS NOT NULL)
  AND NOT s.cancel_at_period_end
  AND s.deleted_at IS NULL
  AND s.current_period_ends_at > sqlc.arg(now)::timestamptz
  AND s.current_period_ends_at <= sqlc.arg(horizon)::timestamptz
  AND s.merchant_id > sqlc.arg(after_merchant_id)::uuid
ORDER BY s.merchant_id
LIMIT sqlc.arg(merchant_limit)::int;

-- One merchant's active, verified, renewing subscriptions whose
-- current_period_ends_at falls inside their applicable reminder window
-- (annual-or-longer cadence vs opt-in shorter-term cadence), a page after the
-- cursor. Respects pending plan changes due at or before renewal and falls
-- back to observed period length when neither price nor provider cadence is set.
-- name: ListUpcomingRenewalCandidates :many
SELECT s.id, s.current_period_ends_at
FROM billing.subscriptions s
LEFT JOIN billing.prices ep
  ON ep.merchant_id = s.merchant_id
 AND ep.id = CASE
       WHEN s.pending_price_id IS NOT NULL AND s.pending_effective_at <= s.current_period_ends_at
       THEN s.pending_price_id
       ELSE s.price_id
     END
CROSS JOIN LATERAL (
  SELECT
    CASE WHEN ep.id IS NOT NULL THEN ep.billing_interval_months ELSE NULLIF(s.terms_cadence_months, 0) END AS months,
    CASE WHEN ep.id IS NOT NULL THEN ep.billing_interval_hours ELSE NULLIF(s.terms_cadence_hours, 0) END AS hours
) eff
CROSS JOIN LATERAL (
  SELECT
    CASE
      WHEN COALESCE(eff.months, 0) > 0 THEN eff.months >= 12
      WHEN COALESCE(eff.hours, 0) > 0 THEN eff.hours >= 8760
      ELSE s.current_period_starts_at IS NOT NULL
        AND EXTRACT(EPOCH FROM (s.current_period_ends_at - s.current_period_starts_at)) >= 31536000
    END AS is_annual
) cadence
WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid
  AND s.status = 'active'
  AND (s.collection_policy = 'engine' OR s.provider_read_at IS NOT NULL)
  AND NOT s.cancel_at_period_end
  AND s.deleted_at IS NULL
  AND s.current_period_ends_at > sqlc.arg(now)::timestamptz
  AND s.current_period_ends_at <= GREATEST(sqlc.arg(annual_horizon)::timestamptz, sqlc.arg(general_horizon)::timestamptz)
  AND (
    (cadence.is_annual
      AND s.current_period_ends_at <= sqlc.arg(annual_horizon)::timestamptz
      AND (s.current_period_starts_at IS NULL OR s.current_period_starts_at < s.current_period_ends_at - (sqlc.arg(annual_horizon)::timestamptz - sqlc.arg(now)::timestamptz)))
    OR
    (NOT cadence.is_annual
      AND s.current_period_ends_at <= sqlc.arg(general_horizon)::timestamptz
      AND (s.current_period_starts_at IS NULL OR s.current_period_starts_at < s.current_period_ends_at - (sqlc.arg(general_horizon)::timestamptz - sqlc.arg(now)::timestamptz)))
  )
  AND s.id > sqlc.arg(after_id)::uuid
ORDER BY s.id
LIMIT sqlc.arg(row_limit)::int;
