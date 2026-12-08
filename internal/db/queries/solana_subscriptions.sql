-- A Solana subscription is a subscriptions row on rail solana: its program
-- account is rail_subscription_id, its wallet, plan PDA and plan creation time
-- at subscribe are rail_state, and its on-chain plan terms live in
-- billing.solana_plans.

-- name: GetSolanaSubscriptionChain :one
-- The subscription's chain identity and when its next pull is due: its
-- dunning retry on its renewal invoice, else its period end.
SELECT s.id, s.merchant_id, s.psp_id, s.status, s.collection_policy, s.rail_subscription_id, s.rail_state,
       s.current_period_ends_at, (SELECT i.next_collection_attempt_at FROM billing.invoices i
                 WHERE i.merchant_id = s.merchant_id AND i.subscription_id = s.id AND i.origin = 'subscription'
                   AND i.subscription_bill_kind = 'renewal' AND i.collection_owner = 'engine'
                   AND i.period_starts_at = s.current_period_ends_at AND i.status = 'open'
                 ORDER BY i.created_at, i.id LIMIT 1) AS next_retry_at,
       p.plan_pda, p.plan_id, p.plan_owner, p.treasury, p.mint, p.mint_symbol, p.amount_base_units, p.period_hours, p.plan_created_at
FROM billing.subscriptions s
JOIN billing.solana_plans p ON p.merchant_id = s.merchant_id AND p.psp_id = s.psp_id AND p.plan_pda = s.rail_state ->> 'plan_pda'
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
SELECT s.psp_id, p.plan_owner::text AS owner, count(*)::bigint AS subscriptions, count(DISTINCT p.plan_pda)::bigint AS plans
FROM billing.subscriptions s
JOIN billing.solana_plans p ON p.merchant_id = s.merchant_id AND p.psp_id = s.psp_id AND p.plan_pda = s.rail_state ->> 'plan_pda'
WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid AND s.rail = 'solana' AND s.collection_policy = 'engine'
  AND s.status <> 'ended' AND s.deleted_at IS NULL AND s.rail_subscription_id IS NOT NULL
GROUP BY s.psp_id, p.plan_owner;

-- name: ListActiveSolanaPlans :many
-- Every cached Solana plan PDA belonging to the merchant so puller
-- synchronization and ownership checks cover both live subscriptions and
-- reusable pool plans.
SELECT p.psp_id, p.plan_pda::text AS plan_pda, p.plan_owner::text AS owner
FROM billing.solana_plans p
WHERE p.merchant_id = sqlc.arg(merchant_id)::uuid
ORDER BY p.psp_id, p.plan_pda;

-- name: ListSolanaPlansByTerms :many
SELECT id, merchant_id, psp_id, mint, mint_symbol, amount_base_units, period_hours, treasury, slot,
       plan_pda, plan_id, plan_owner, plan_created_at, created_at, updated_at
FROM billing.solana_plans
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND psp_id = sqlc.arg(psp_id)::uuid
  AND mint = sqlc.arg(mint)::text
  AND amount_base_units = sqlc.arg(amount_base_units)::bigint
  AND period_hours = sqlc.arg(period_hours)::integer
  AND treasury = sqlc.arg(treasury)::text
ORDER BY slot ASC;

-- name: UpsertSolanaPlan :one
INSERT INTO billing.solana_plans (
    merchant_id, psp_id, rail, mint, mint_symbol, amount_base_units, period_hours, treasury, slot,
    plan_pda, plan_id, plan_owner, plan_created_at, created_at, updated_at
) VALUES (
    sqlc.arg(merchant_id)::uuid, sqlc.arg(psp_id)::uuid, 'solana', sqlc.arg(mint)::text, sqlc.arg(mint_symbol)::text,
    sqlc.arg(amount_base_units)::bigint, sqlc.arg(period_hours)::integer, sqlc.arg(treasury)::text, sqlc.arg(slot)::integer,
    sqlc.arg(plan_pda)::text, sqlc.arg(plan_id)::text, sqlc.arg(plan_owner)::text, sqlc.arg(plan_created_at)::bigint,
    sqlc.arg(now)::timestamptz, sqlc.arg(now)::timestamptz
)
ON CONFLICT (merchant_id, psp_id, mint, amount_base_units, period_hours, treasury, slot) DO UPDATE SET
    updated_at = EXCLUDED.updated_at
RETURNING id, merchant_id, psp_id, mint, mint_symbol, amount_base_units, period_hours, treasury, slot,
          plan_pda, plan_id, plan_owner, plan_created_at, created_at, updated_at;

-- name: ListSolanaSubscriptionPDAsByWallet :many
SELECT rail_subscription_id::text AS subscription_pda
FROM billing.subscriptions
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND psp_id = sqlc.arg(psp_id)::uuid
  AND rail = 'solana'
  AND rail_subscription_id IS NOT NULL
  AND rail_state ->> 'subscriber_wallet' = sqlc.arg(subscriber_wallet)::text;

-- name: ListSolanaPlanPDAsByPSP :many
SELECT plan_pda::text AS plan_pda
FROM billing.solana_plans
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND psp_id = sqlc.arg(psp_id)::uuid
ORDER BY plan_pda;

-- name: ListSolanaSubscriptionRefs :many
-- Every Solana subscription the merchant holds: its program account, wallet
-- and plan.
SELECT s.rail_subscription_id::text AS subscription_pda, COALESCE(s.rail_state ->> 'subscriber_wallet', '')::text AS subscriber_wallet,
       COALESCE(s.rail_state ->> 'plan_pda', '')::text AS plan_pda
FROM billing.subscriptions s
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
