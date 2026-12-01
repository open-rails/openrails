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

-- name: GetPaidTierInputs :one
SELECT net_paid_amount, first_paid_at FROM billing.customer_paid_totals
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = sqlc.arg(customer_id)::uuid
  AND currency = sqlc.arg(currency)::text
FOR UPDATE;

-- name: SetCustomerEarnedTiers :exec
UPDATE billing.customer_paid_totals t SET earned_tier = p.tier, next_tier_at = p.next_at
FROM jsonb_to_recordset(sqlc.arg(tiers)::jsonb) AS p(customer_id uuid, currency text, tier text, next_at timestamptz)
WHERE t.merchant_id = sqlc.arg(merchant_id)::uuid AND t.customer_id = p.customer_id AND t.currency = p.currency;

-- name: ListTierProjectionInputs :many
SELECT customer_id, currency, net_paid_amount, first_paid_at FROM billing.customer_paid_totals
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND (customer_id, currency) > (sqlc.arg(after_customer)::uuid, sqlc.arg(after_currency)::text)
ORDER BY customer_id, currency LIMIT sqlc.arg(row_limit)::int
FOR UPDATE;

-- name: ListDueTierMerchants :many
-- CROSS-MERCHANT: directory of merchants with a due tier evaluation.
SELECT DISTINCT merchant_id FROM billing.customer_paid_totals
WHERE next_tier_at <= sqlc.arg(at)::timestamptz
  AND merchant_id > sqlc.arg(after_merchant)::uuid
ORDER BY merchant_id LIMIT sqlc.arg(row_limit)::int;

-- name: ListDueTierInputs :many
SELECT customer_id, currency, net_paid_amount, first_paid_at FROM billing.customer_paid_totals
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND next_tier_at <= sqlc.arg(at)::timestamptz
ORDER BY next_tier_at, customer_id, currency LIMIT sqlc.arg(row_limit)::int
FOR UPDATE SKIP LOCKED;
