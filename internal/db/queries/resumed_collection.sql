-- name: ListDueResumedSubscriptions :many
-- A merchant's resumed dunning cases due an attempt, in the order its daily
-- budget takes them: cases already attempted first, so their retries keep
-- their window; then a card its account updater answered for since the
-- renewal was due; then the most recently paid. One page.
SELECT * FROM billing.subscriptions sub
WHERE sub.merchant_id = sqlc.arg(merchant_id)::uuid AND sub.resumed_at IS NOT NULL AND sub.deleted_at IS NULL
  AND sub.status = 'past_due' AND sub.next_retry_at <= sqlc.arg(now)::timestamptz
  AND NOT EXISTS (SELECT 1 FROM billing.provider_intents i WHERE i.merchant_id = sub.merchant_id AND i.subscription_id = sub.id
                  AND i.intent_type = 'manual_rebill' AND i.status IN ('pending', 'in_flight', 'unknown_needs_verify', 'failed_retryable'))
  AND EXISTS (SELECT 1 FROM billing.merchant_controls c WHERE c.merchant_id = sub.merchant_id AND NOT c.rebills_held)
  AND NOT EXISTS (SELECT 1 FROM billing.psp_sync_state f WHERE f.merchant_id = sub.merchant_id AND f.psp_id = sub.psp_id AND f.stale_since IS NOT NULL)
ORDER BY sub.last_retry_at IS NULL,
         NOT COALESCE((SELECT pm.account_updater_checked_at >= sub.current_period_ends_at FROM billing.payment_methods pm
                        WHERE pm.merchant_id = sub.merchant_id
                          AND pm.id = billing.subscription_payment_method_id(sub.merchant_id, sub.customer_id, sub.payment_method_id, sub.price_id, sub.rail, sub.collection_policy)), false),
         sub.current_period_starts_at DESC NULLS LAST, sub.id
LIMIT sqlc.arg(row_limit)::int;

-- name: CountResumedAttempts :one
-- The resumed dunning attempts admitted on one budget day, which their
-- operations name (origin_reason); created_at only bounds the index range.
SELECT count(*)::int AS attempts FROM billing.provider_intents
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND origin = 'system'
  AND created_at >= clock_timestamp() - interval '2 days'
  AND intent_type = 'manual_rebill' AND origin_reason = sqlc.arg(origin_reason)::text;

-- name: ListResumedBacklog :many
-- A merchant's resumed cases still waiting for their first attempt, in the
-- order its daily budget takes them.
SELECT * FROM billing.subscriptions sub
WHERE sub.merchant_id = sqlc.arg(merchant_id)::uuid AND sub.resumed_at IS NOT NULL AND sub.deleted_at IS NULL
  AND sub.status = 'past_due' AND sub.last_retry_at IS NULL
ORDER BY NOT COALESCE((SELECT pm.account_updater_checked_at >= sub.current_period_ends_at FROM billing.payment_methods pm
                        WHERE pm.merchant_id = sub.merchant_id
                          AND pm.id = billing.subscription_payment_method_id(sub.merchant_id, sub.customer_id, sub.payment_method_id, sub.price_id, sub.rail, sub.collection_policy)), false),
         sub.current_period_starts_at DESC NULLS LAST, sub.id
LIMIT sqlc.arg(row_limit)::int;

-- name: ListUnreadOverdueSchedules :many
-- A merchant's NMI schedules whose renewal is overdue and no provider read
-- has settled: a read resumes, renews or ends each. Most recently paid first.
SELECT * FROM billing.subscriptions sub
WHERE sub.merchant_id = sqlc.arg(merchant_id)::uuid AND sub.collection_policy = 'nmi_schedule' AND sub.deleted_at IS NULL
  AND sub.status IN ('active', 'unverified') AND sub.current_period_ends_at < sqlc.arg(before)::timestamptz
ORDER BY sub.current_period_starts_at DESC NULLS LAST, sub.id
LIMIT sqlc.arg(row_limit)::int;
