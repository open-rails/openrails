-- name: GetConflictingInitialEnrollmentSubscription :one
-- Customer row lock serializes admissions. Unknown obligations retain their
-- exclusion until provider outcome is resolved; a new local row is no handoff.
-- A canceled subscription whose provider stop is unverified still bills.
SELECT s.* FROM billing.subscriptions s
JOIN billing.products accepted ON accepted.merchant_id=s.merchant_id AND accepted.id=sqlc.arg(product_id)::uuid
JOIN billing.products existing ON existing.merchant_id=s.merchant_id AND existing.id=s.product_id
WHERE s.merchant_id=sqlc.arg(merchant_id)::uuid AND s.customer_id=sqlc.arg(customer_id)::uuid
 AND (
     s.product_id=accepted.id
     OR (accepted.tier_group IS NOT NULL AND existing.tier_group=accepted.tier_group)
     OR EXISTS (
         SELECT 1 FROM billing.subscription_items si
         JOIN billing.products ip ON ip.merchant_id=si.merchant_id AND ip.id=si.product_id
         WHERE si.merchant_id=s.merchant_id AND si.subscription_id=s.id
           AND si.removed_at IS NULL
           AND (si.product_id=accepted.id OR (accepted.tier_group IS NOT NULL AND COALESCE(si.tier_group, ip.tier_group)=accepted.tier_group))
     )
 )
 AND (s.status IN ('active','past_due') OR s.deletion_scheduled_at IS NOT NULL) AND s.deleted_at IS NULL
ORDER BY s.id LIMIT 1;

-- name: GetConflictingInitialEnrollmentOperation :one
SELECT i.* FROM billing.actions i
JOIN billing.products accepted ON accepted.merchant_id=i.merchant_id AND accepted.id=sqlc.arg(product_id)::uuid
JOIN billing.products existing ON existing.merchant_id=i.merchant_id AND existing.id::text=i.payload->'terms'->>'product_id'
WHERE i.merchant_id=sqlc.arg(merchant_id)::uuid AND i.intent_type='initial_membership'
 AND i.payload->'terms'->>'customer_id'=sqlc.arg(customer_id)::uuid::text
 AND (existing.id=accepted.id OR (accepted.tier_group IS NOT NULL AND existing.tier_group=accepted.tier_group))
 AND i.status IN ('pending','in_flight','unknown_needs_verify','failed_retryable')
ORDER BY i.created_at LIMIT 1;

-- name: GetPaidRunwaySubscription :one
-- A canceled subscription of the same product or tier group still paid
-- through a later instant: buying again now would pay twice for that runway.
SELECT s.* FROM billing.subscriptions s
JOIN billing.products accepted ON accepted.merchant_id=s.merchant_id AND accepted.id=sqlc.arg(product_id)::uuid
JOIN billing.products existing ON existing.merchant_id=s.merchant_id AND existing.id=s.product_id
WHERE s.merchant_id=sqlc.arg(merchant_id)::uuid AND s.customer_id=sqlc.arg(customer_id)::uuid
 AND (
     s.product_id=accepted.id
     OR (accepted.tier_group IS NOT NULL AND existing.tier_group=accepted.tier_group)
     OR EXISTS (
         SELECT 1 FROM billing.subscription_items si
         JOIN billing.products ip ON ip.merchant_id=si.merchant_id AND ip.id=si.product_id
         WHERE si.merchant_id=s.merchant_id AND si.subscription_id=s.id
           AND si.removed_at IS NULL
           AND (si.product_id=accepted.id OR (accepted.tier_group IS NOT NULL AND COALESCE(si.tier_group, ip.tier_group)=accepted.tier_group))
     )
 )
 AND (s.status='ended' OR s.cancel_at_period_end) AND s.current_period_ends_at > sqlc.arg(now)::timestamptz AND s.deleted_at IS NULL
 AND COALESCE(s.end_reason, '') NOT IN ('chargeback','upgrade')
ORDER BY s.current_period_ends_at DESC, s.id LIMIT 1;

-- name: GetUnresolvedSubscriptionInitialMembership :one
-- Any unresolved initial_membership action targeting this subscription (tier
-- upgrade, seat increase, or mid-cycle item mutation) blocks renewals and
-- concurrent mutations until it settles.
SELECT * FROM billing.actions
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND intent_type = 'initial_membership'
  AND subscription_id = sqlc.arg(subscription_id)::uuid
  AND status IN ('pending', 'in_flight', 'unknown_needs_verify', 'failed_retryable')
ORDER BY created_at
LIMIT 1;

