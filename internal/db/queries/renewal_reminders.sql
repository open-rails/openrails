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
-- current_period_ends_at falls in (now, horizon], a page after the cursor.
-- name: ListUpcomingRenewalCandidates :many
SELECT s.id
FROM billing.subscriptions s
WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid
  AND s.status = 'active'
  AND (s.collection_policy = 'engine' OR s.provider_read_at IS NOT NULL)
  AND NOT s.cancel_at_period_end
  AND s.deleted_at IS NULL
  AND s.current_period_ends_at > sqlc.arg(now)::timestamptz
  AND s.current_period_ends_at <= sqlc.arg(horizon)::timestamptz
  AND s.id > sqlc.arg(after_id)::uuid
ORDER BY s.id
LIMIT sqlc.arg(row_limit)::int;
