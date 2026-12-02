-- name: LockTierRulesForWrite :exec
SELECT pg_advisory_xact_lock(hashtextextended('openrails.earned-tier:' || sqlc.arg(merchant_id)::uuid::text, 0));

-- name: LockTierRulesForRead :exec
SELECT pg_advisory_xact_lock_shared(hashtextextended('openrails.earned-tier:' || sqlc.arg(merchant_id)::uuid::text, 0));

-- name: GetActiveTierRules :one
SELECT tier_rules_revision, COALESCE(tier_rules_digest, '')::text AS digest
FROM billing.merchants WHERE id = sqlc.arg(merchant_id)::uuid;

-- name: ActivateTierRules :exec
UPDATE billing.merchants SET tier_rules_revision = sqlc.arg(revision)::bigint,
    tier_rules_digest = NULLIF(sqlc.arg(digest)::text, '')
WHERE id = sqlc.arg(merchant_id)::uuid;

-- name: LockCustomerTierAccounts :exec
-- Serialize receipt writes before reading their aggregate from a fresh snapshot.
INSERT INTO billing.customer_tiers (merchant_id, customer_id, currency)
SELECT sqlc.arg(merchant_id)::uuid, p.customer_id, p.currency
FROM jsonb_to_recordset(sqlc.arg(accounts)::jsonb) AS p(customer_id uuid, currency text)
ORDER BY p.customer_id, p.currency
ON CONFLICT (merchant_id, customer_id, currency) DO UPDATE SET currency = EXCLUDED.currency;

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
        min(p.purchased_at) FILTER (WHERE p.reversal_kind IS NULL) AS first_paid_at
    FROM billing.payments p
    WHERE p.merchant_id = sqlc.arg(merchant_id)::uuid AND p.customer_id = k.customer_id AND p.currency = k.currency
      AND p.deleted_at IS NULL AND (
        (p.reversal_kind IS NULL AND p.amount > 0 AND p.status IN ('succeeded', 'refunded')
          AND (p.channel = 'manual' OR p.money_movement = 'rail' AND p.psp_id IS NOT NULL))
        OR (p.reversal_kind IS NOT NULL AND p.status = 'succeeded' AND p.amount <> 0
          AND EXISTS (
              SELECT 1 FROM billing.payments o WHERE o.merchant_id = p.merchant_id AND o.id = p.refunded_payment_id
                AND (o.channel = 'manual' OR o.money_movement = 'rail' AND o.psp_id IS NOT NULL)))
      )
) t ON true;

-- name: SetCustomerEarnedTiers :exec
UPDATE billing.customer_tiers t SET earned_tier = p.tier, next_tier_at = p.next_at
FROM jsonb_to_recordset(sqlc.arg(tiers)::jsonb) AS p(customer_id uuid, currency text, tier text, next_at timestamptz)
WHERE t.merchant_id = sqlc.arg(merchant_id)::uuid AND t.customer_id = p.customer_id AND t.currency = p.currency;

-- name: MarkCustomerTiersDue :exec
-- A writer that cannot evaluate the active rules keeps each account's last
-- tier and leaves it due now.
UPDATE billing.customer_tiers t SET next_tier_at = sqlc.arg(at)::timestamptz
FROM jsonb_to_recordset(sqlc.arg(accounts)::jsonb) AS p(customer_id uuid, currency text)
WHERE t.merchant_id = sqlc.arg(merchant_id)::uuid AND t.customer_id = p.customer_id AND t.currency = p.currency;

-- name: ListTierProjectionAccounts :many
SELECT customer_id, currency FROM billing.customer_tiers
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND (customer_id, currency) > (sqlc.arg(after_customer)::uuid, sqlc.arg(after_currency)::text)
ORDER BY customer_id, currency LIMIT sqlc.arg(row_limit)::int
FOR UPDATE;

-- name: ListDueTierMerchants :many
-- CROSS-MERCHANT: directory of merchants with a due tier evaluation.
SELECT DISTINCT merchant_id FROM billing.customer_tiers
WHERE next_tier_at <= sqlc.arg(at)::timestamptz
  AND merchant_id > sqlc.arg(after_merchant)::uuid
ORDER BY merchant_id LIMIT sqlc.arg(row_limit)::int;

-- name: ListDueTierAccounts :many
SELECT customer_id, currency FROM billing.customer_tiers
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND next_tier_at <= sqlc.arg(at)::timestamptz
ORDER BY next_tier_at, customer_id, currency LIMIT sqlc.arg(row_limit)::int
FOR UPDATE SKIP LOCKED;
