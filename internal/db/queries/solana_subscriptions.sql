-- A Solana subscription is a subscriptions row on rail solana: its program
-- account is rail_subscription_id, its wallet and its plan's creation time
-- at subscribe are rail_state, and its plan is its price's Solana binding on
-- its PSP.

-- name: GetSolanaSubscriptionChain :one
-- The subscription's chain identity and when its next pull is due: its
-- dunning retry on its renewal invoice, else its period end.
SELECT s.id, s.merchant_id, s.psp_id, s.status, s.collection_policy, s.rail_subscription_id, s.rail_state,
       s.current_period_ends_at, (SELECT i.next_collection_attempt_at FROM billing.invoices i
                 WHERE i.merchant_id = s.merchant_id AND i.subscription_id = s.id AND i.origin = 'subscription'
                   AND i.subscription_bill_kind = 'renewal' AND i.collection_owner = 'engine'
                   AND i.period_starts_at = s.current_period_ends_at AND i.status = 'open'
                 ORDER BY i.created_at, i.id LIMIT 1) AS next_retry_at, b.plan_pda, b.configuration
FROM billing.subscriptions s
JOIN billing.price_psp_bindings b ON b.merchant_id = s.merchant_id AND b.price_id = s.price_id AND b.psp_id = s.psp_id AND b.rail = 'solana'
WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid AND s.id = sqlc.arg(id)::uuid AND s.rail = 'solana';

-- name: GetSolanaPullDue :one
-- A live Solana subscription's next pull: its renewal invoice's next retry
-- when a decline opened a dunning case, else its period's end. None: nothing
-- to pull.
SELECT s.id, s.psp_id, s.rail_subscription_id::text AS subscription_pda,
       COALESCE((SELECT i.next_collection_attempt_at FROM billing.invoices i
                  WHERE i.merchant_id = s.merchant_id AND i.subscription_id = s.id AND i.origin = 'subscription'
                    AND i.subscription_bill_kind = 'renewal' AND i.collection_owner = 'engine'
                    AND i.period_starts_at = s.current_period_ends_at AND i.status = 'open'
                  ORDER BY i.created_at, i.id LIMIT 1), s.current_period_ends_at)::timestamptz AS due_at
FROM billing.subscriptions s
WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid AND s.id = sqlc.arg(id)::uuid AND s.rail = 'solana' AND s.collection_policy = 'engine'
  AND s.status <> 'ended' AND NOT s.cancel_at_period_end AND s.deleted_at IS NULL AND s.rail_subscription_id IS NOT NULL AND s.rail_state IS NOT NULL
  AND s.current_period_ends_at IS NOT NULL;

-- name: SetSolanaSubscriptionState :execrows
UPDATE billing.subscriptions SET rail_state = sqlc.arg(rail_state)::jsonb, updated_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid AND rail = 'solana';

-- name: ListSolanaPlanOwners :many
-- Each plan owner with live subscriptions: how many, on how many plans.
SELECT s.psp_id, (b.configuration ->> 'merchant_address')::text AS owner, count(*)::bigint AS subscriptions, count(DISTINCT b.plan_pda)::bigint AS plans
FROM billing.subscriptions s
JOIN billing.price_psp_bindings b ON b.merchant_id = s.merchant_id AND b.price_id = s.price_id AND b.psp_id = s.psp_id AND b.rail = 'solana'
WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid AND s.rail = 'solana' AND s.collection_policy = 'engine'
  AND s.status <> 'ended' AND s.deleted_at IS NULL AND s.rail_subscription_id IS NOT NULL
GROUP BY s.psp_id, b.configuration ->> 'merchant_address';

-- name: ListActiveSolanaPlans :many
-- Every Solana plan PDA belonging to the merchant that is either sellable
-- (non-archived price) or still backs a non-ended subscription.
SELECT DISTINCT b.psp_id, b.plan_pda::text AS plan_pda, COALESCE(b.configuration ->> 'merchant_address', '')::text AS owner
FROM billing.price_psp_bindings b
JOIN billing.prices p ON p.merchant_id = b.merchant_id AND p.id = b.price_id
WHERE b.merchant_id = sqlc.arg(merchant_id)::uuid
  AND b.rail = 'solana'
  AND b.plan_pda IS NOT NULL
  AND (
    (NOT p.archived AND p.deleted_at IS NULL)
    OR EXISTS (
      SELECT 1 FROM billing.subscriptions s
      WHERE s.merchant_id = b.merchant_id
        AND s.price_id = b.price_id
        AND s.psp_id = b.psp_id
        AND s.rail = 'solana'
        AND s.status <> 'ended'
        AND s.deleted_at IS NULL
    )
  )
ORDER BY b.psp_id, b.plan_pda::text;

-- name: ListSolanaSubscriptionRefs :many
-- Every Solana subscription the merchant holds: its program account, wallet
-- and plan.
SELECT s.rail_subscription_id::text AS subscription_pda, COALESCE(s.rail_state ->> 'subscriber_wallet', '')::text AS subscriber_wallet,
       COALESCE(b.plan_pda, '')::text AS plan_pda
FROM billing.subscriptions s
LEFT JOIN billing.price_psp_bindings b ON b.merchant_id = s.merchant_id AND b.price_id = s.price_id AND b.psp_id = s.psp_id AND b.rail = 'solana'
WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid AND s.rail = 'solana' AND s.rail_subscription_id IS NOT NULL;

-- name: ListDueSolanaSubscriptionPDAs :many
-- The merchant's live Solana subscriptions due a pull by before.
SELECT s.rail_subscription_id::text AS subscription_pda
FROM billing.subscriptions s
WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid AND s.collection_policy = 'engine' AND NOT s.cancel_at_period_end AND s.status IN ('active', 'past_due') AND s.deleted_at IS NULL
  AND s.rail = 'solana' AND s.rail_subscription_id IS NOT NULL
  AND s.current_period_ends_at <= sqlc.arg(before)::timestamptz
  AND COALESCE((SELECT i.next_collection_attempt_at FROM billing.invoices i
                 WHERE i.merchant_id = s.merchant_id AND i.subscription_id = s.id AND i.origin = 'subscription'
                   AND i.subscription_bill_kind = 'renewal' AND i.collection_owner = 'engine'
                   AND i.period_starts_at = s.current_period_ends_at AND i.status = 'open'
                 ORDER BY i.created_at, i.id LIMIT 1), s.current_period_ends_at) <= sqlc.arg(before)::timestamptz;

-- name: SolanaPullLive :one
-- Whether the subscription's renewal pull is signed and unresolved, or due
-- by now: a plan change then waits for it.
SELECT EXISTS (
    SELECT 1 FROM billing.actions p
    WHERE p.merchant_id = sqlc.arg(merchant_id)::uuid AND p.subscription_id = sqlc.arg(subscription_id)::uuid AND p.intent_type = 'solana_pull'
      AND (p.status IN ('in_flight', 'unknown_needs_verify')
           OR (p.status IN ('pending', 'failed_retryable') AND (p.next_attempt_at <= sqlc.arg(now)::timestamptz OR p.result_evidence ? 'transaction_id')))
)::boolean AS live;
