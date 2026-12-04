-- name: LockTierRulesForWrite :exec
SELECT pg_advisory_xact_lock(hashtextextended('openrails.earned-tier:' || sqlc.arg(merchant_id)::uuid::text, 0));

-- name: LockTierRulesForRead :exec
SELECT pg_advisory_xact_lock_shared(hashtextextended('openrails.earned-tier:' || sqlc.arg(merchant_id)::uuid::text, 0));

-- name: GetActiveTierRules :one
SELECT tier_rules_revision, COALESCE(tier_rules_digest, '')::text AS digest, tier_rules_generation
FROM billing.merchants WHERE id = sqlc.arg(merchant_id)::uuid;

-- name: ActivateTierRules :exec
-- A change of the digest starts a generation: every tier computed before it
-- awaits recomputation.
UPDATE billing.merchants SET tier_rules_revision = sqlc.arg(revision)::bigint,
    tier_rules_digest = NULLIF(sqlc.arg(digest)::text, ''),
    tier_rules_generation = tier_rules_generation
        + (tier_rules_digest IS DISTINCT FROM NULLIF(sqlc.arg(digest)::text, ''))::int
WHERE id = sqlc.arg(merchant_id)::uuid;

-- name: MerchantHasEarnedTiers :one
-- Accounts the rules evaluated or will.
SELECT (EXISTS (SELECT 1 FROM billing.receivables WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND tier_rules_generation IS NOT NULL)
    OR EXISTS (SELECT 1 FROM billing.receivables WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND tier_next_at IS NOT NULL))::boolean;

-- name: LockTierAccounts :exec
-- Serialize receipt writes before reading their aggregate from a fresh
-- snapshot: the no-op update locks the row.
INSERT INTO billing.receivables AS a (merchant_id, customer_id, currency)
SELECT sqlc.arg(merchant_id)::uuid, p.customer_id, p.currency
FROM jsonb_to_recordset(sqlc.arg(accounts)::jsonb) AS p(customer_id uuid, currency text)
ORDER BY p.customer_id, p.currency
ON CONFLICT (merchant_id, customer_id, currency) DO UPDATE SET tier_next_at = a.tier_next_at;

-- name: ListPaymentTierInputs :many
-- Settled receipts and the signed reversals of rail or merchant receipts.
-- The first payment stays the earliest settled positive receipt.
SELECT k.customer_id::uuid AS customer_id, k.currency::text AS currency,
    COALESCE(t.net_paid_amount, 0)::bigint AS net_paid_amount,
    COALESCE(t.first_paid_at, 'epoch'::timestamptz)::timestamptz AS first_paid_at,
    (t.first_paid_at IS NOT NULL)::boolean AS has_first_paid
FROM jsonb_to_recordset(sqlc.arg(accounts)::jsonb) AS k(customer_id uuid, currency text)
LEFT JOIN LATERAL (
    SELECT sum(p.amount) AS net_paid_amount,
        min(p.occurred_at) FILTER (WHERE p.reversal_kind IS NULL) AS first_paid_at
    FROM billing.payments p
    WHERE p.merchant_id = sqlc.arg(merchant_id)::uuid AND p.customer_id = k.customer_id AND p.currency = k.currency
      AND p.deleted_at IS NULL AND (
        (p.reversal_kind IS NULL AND p.amount > 0)
        OR (p.reversal_kind IS NOT NULL AND p.status = 'succeeded' AND p.amount <> 0))
) t ON true;

-- name: SetEarnedTiers :exec
-- Stores earned tiers, recording each change at now.
WITH p AS (
    SELECT x.customer_id, x.currency, x.tier, x.next_at
    FROM jsonb_to_recordset(sqlc.arg(tiers)::jsonb) AS x(customer_id uuid, currency text, tier text, next_at timestamptz)
), prior AS (
    SELECT t.customer_id, t.currency, t.earned_tier FROM billing.receivables t
    JOIN p ON t.customer_id = p.customer_id AND t.currency = p.currency
    WHERE t.merchant_id = sqlc.arg(merchant_id)::uuid
), up AS (
    UPDATE billing.receivables t SET earned_tier = p.tier, tier_next_at = p.next_at, tier_rules_generation = sqlc.arg(generation)::bigint
    FROM p
    WHERE t.merchant_id = sqlc.arg(merchant_id)::uuid AND t.customer_id = p.customer_id AND t.currency = p.currency
    RETURNING t.merchant_id, t.customer_id, t.currency, t.assigned_tier, t.earned_tier
)
INSERT INTO billing.tier_changes (merchant_id, customer_id, currency, changed_at, assigned_tier, earned_tier)
SELECT up.merchant_id, up.customer_id, up.currency, sqlc.arg(now)::timestamptz, up.assigned_tier, up.earned_tier
FROM up JOIN prior ON prior.customer_id = up.customer_id AND prior.currency = up.currency
WHERE prior.earned_tier IS DISTINCT FROM up.earned_tier
ORDER BY up.customer_id, up.currency
ON CONFLICT (merchant_id, customer_id, currency, changed_at) DO UPDATE SET assigned_tier = EXCLUDED.assigned_tier, earned_tier = EXCLUDED.earned_tier;

-- name: MarkEarnedTiersDue :exec
-- A writer that cannot evaluate the active rules keeps each account's last
-- tier and leaves it due now: with none, its first is pending.
UPDATE billing.receivables t SET tier_next_at = sqlc.arg(at)::timestamptz
FROM jsonb_to_recordset(sqlc.arg(accounts)::jsonb) AS p(customer_id uuid, currency text)
WHERE t.merchant_id = sqlc.arg(merchant_id)::uuid AND t.customer_id = p.customer_id AND t.currency = p.currency;

-- name: ListStaleTierAccounts :many
-- Tiers computed under rules since replaced, a page at a time.
SELECT customer_id, currency FROM billing.receivables
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND tier_rules_generation < sqlc.arg(generation)::bigint
ORDER BY tier_rules_generation LIMIT sqlc.arg(row_limit)::int
FOR NO KEY UPDATE SKIP LOCKED;

-- name: ListDueTierMerchants :many
-- CROSS-MERCHANT: directory of merchants with a tier due, or computed under
-- rules since replaced: one indexed probe of each per merchant.
SELECT m.id FROM billing.merchants m
WHERE m.deleted_at IS NULL AND m.id > sqlc.arg(after_merchant)::uuid AND (
    EXISTS (SELECT 1 FROM billing.receivables t WHERE t.merchant_id = m.id AND t.tier_next_at <= sqlc.arg(at)::timestamptz)
    OR EXISTS (SELECT 1 FROM billing.receivables t WHERE t.merchant_id = m.id AND t.tier_rules_generation < m.tier_rules_generation))
ORDER BY m.id LIMIT sqlc.arg(row_limit)::int;

-- name: ListDueTierAccounts :many
SELECT customer_id, currency FROM billing.receivables
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND tier_next_at <= sqlc.arg(at)::timestamptz
ORDER BY tier_next_at, customer_id, currency LIMIT sqlc.arg(row_limit)::int
FOR NO KEY UPDATE SKIP LOCKED;
