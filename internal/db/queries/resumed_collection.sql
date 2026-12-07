-- name: ListDueResumedSubscriptions :many
-- A merchant's resumed dunning cases (each on its renewal invoice) due an
-- attempt, in the order its daily budget takes them: cases already attempted
-- first, so their retries keep their window; then a card its account updater
-- answered for since the renewal was due; then the most recently paid. One
-- page.
SELECT sub.* FROM billing.subscriptions sub
JOIN billing.invoices i ON i.merchant_id = sub.merchant_id AND i.subscription_id = sub.id AND i.origin = 'subscription'
  AND i.subscription_bill_kind = 'renewal' AND i.collection_owner = 'nmi_schedule'
  AND i.period_starts_at = sub.current_period_ends_at AND i.status = 'open' AND i.dunning_resumed_at IS NOT NULL
LEFT JOIN billing.customers cu ON cu.merchant_id = sub.merchant_id AND cu.id = sub.customer_id AND sub.payment_method_id IS NULL AND sub.price_id IS NOT NULL AND sub.card_subscription
WHERE sub.merchant_id = sqlc.arg(merchant_id)::uuid AND sub.deleted_at IS NULL
  AND sub.status = 'past_due' AND i.next_collection_attempt_at <= sqlc.arg(now)::timestamptz
  AND NOT EXISTS (SELECT 1 FROM billing.actions p WHERE p.merchant_id = sub.merchant_id AND p.subscription_id = sub.id
                  AND p.intent_type = 'manual_rebill'
                  AND (p.status IN ('pending', 'in_flight', 'unknown_needs_verify', 'failed_retryable')
                       OR (p.status = 'discarded' AND p.origin = 'system'
                           AND (p.payload->'renewal'->>'period_start')::timestamptz = sub.current_period_ends_at)))
  AND NOT EXISTS (SELECT 1 FROM billing.psp_sync_state f WHERE f.merchant_id = sub.merchant_id AND f.psp_id = sub.psp_id AND f.stale_since IS NOT NULL)
ORDER BY i.dunning_declines + i.dunning_transient_declines = 0,
         NOT COALESCE((SELECT pm.account_updater_checked_at >= sub.current_period_ends_at FROM billing.payment_methods pm
                        WHERE pm.merchant_id = sub.merchant_id
                          AND pm.id = COALESCE(sub.payment_method_id, cu.default_payment_method_id)), false),
         sub.current_period_starts_at DESC NULLS LAST, sub.id
LIMIT sqlc.arg(row_limit)::int;

-- name: CountResumedAttempts :one
-- The resumed dunning attempts admitted on one budget day, which their
-- operations name (origin_reason); created_at only bounds the index range.
SELECT count(*)::int AS attempts FROM billing.actions
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND origin = 'system'
  AND created_at >= clock_timestamp() - interval '48 hours'
  AND intent_type = 'manual_rebill' AND origin_reason = sqlc.arg(origin_reason)::text;

-- name: ListResumedBacklog :many
-- A merchant's resumed cases still waiting for their first attempt, in the
-- order its daily budget takes them.
SELECT sub.* FROM billing.subscriptions sub
JOIN billing.invoices i ON i.merchant_id = sub.merchant_id AND i.subscription_id = sub.id AND i.origin = 'subscription'
  AND i.subscription_bill_kind = 'renewal' AND i.collection_owner = 'nmi_schedule'
  AND i.period_starts_at = sub.current_period_ends_at AND i.status = 'open' AND i.dunning_resumed_at IS NOT NULL
LEFT JOIN billing.customers cu ON cu.merchant_id = sub.merchant_id AND cu.id = sub.customer_id AND sub.payment_method_id IS NULL AND sub.price_id IS NOT NULL AND sub.card_subscription
WHERE sub.merchant_id = sqlc.arg(merchant_id)::uuid AND sub.deleted_at IS NULL
  AND sub.status = 'past_due' AND i.dunning_declines + i.dunning_transient_declines = 0
ORDER BY NOT COALESCE((SELECT pm.account_updater_checked_at >= sub.current_period_ends_at FROM billing.payment_methods pm
                        WHERE pm.merchant_id = sub.merchant_id
                          AND pm.id = COALESCE(sub.payment_method_id, cu.default_payment_method_id)), false),
         sub.current_period_starts_at DESC NULLS LAST, sub.id
LIMIT sqlc.arg(row_limit)::int;

-- name: ListUnreadOverdueSchedules :many
-- A merchant's NMI schedules whose renewal is overdue and no provider read
-- has settled: a read resumes, renews or ends each. Most recently paid first.
SELECT * FROM billing.subscriptions sub
WHERE sub.merchant_id = sqlc.arg(merchant_id)::uuid AND sub.collection_policy = 'nmi_schedule' AND sub.deleted_at IS NULL
  AND sub.status IN ('active', 'unverified') AND NOT sub.cancel_at_period_end AND sub.current_period_ends_at < sqlc.arg(before)::timestamptz
ORDER BY sub.current_period_starts_at DESC NULLS LAST, sub.id
LIMIT sqlc.arg(row_limit)::int;
