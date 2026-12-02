-- name: ListCustomersTrustIn :many
-- What the customers' trust tier in one currency is read from, one row per
-- customer named: the assigned and earned tiers, and whether the first earned
-- one is pending.
SELECT c.customer_id::uuid AS customer_id, a.assigned_tier, a.earned_tier,
    (a.earned_tier IS NULL AND a.tier_next_at IS NOT NULL)::boolean AS tier_waiting
FROM unnest(sqlc.arg(customer_ids)::uuid[]) AS c(customer_id)
LEFT JOIN billing.money_accounts a
  ON a.merchant_id = sqlc.arg(merchant_id)::uuid AND a.customer_id = c.customer_id AND a.currency = sqlc.arg(currency)::text;

-- name: ListCustomersTrust :many
-- What the customers' trust tiers are read from in each currency they hold an
-- assigned tier in or the rules evaluated or will, by customer and currency.
SELECT a.customer_id, a.currency, a.assigned_tier, a.earned_tier,
    (a.earned_tier IS NULL AND a.tier_next_at IS NOT NULL)::boolean AS tier_waiting
FROM billing.money_accounts a
WHERE a.merchant_id = sqlc.arg(merchant_id)::uuid AND a.customer_id = ANY(sqlc.arg(customer_ids)::uuid[])
  AND (a.assigned_tier IS NOT NULL OR a.tier_rules_generation IS NOT NULL OR a.tier_next_at IS NOT NULL)
ORDER BY a.customer_id, a.currency
LIMIT sqlc.arg(row_limit)::int;

-- name: ListAccountPolicyInputs :many
-- What binds the billing policy of the merchant's accounts with settings in
-- the currencies (or one customer's): its assignment, tiers and credit
-- settings.
SELECT s.customer_id, s.currency, c.billing_policy, s.assigned_tier, s.earned_tier,
    (s.earned_tier IS NULL AND s.tier_next_at IS NOT NULL)::boolean AS tier_waiting,
    s.credit_limit_amount, s.usage_minimum_invoice_amount
FROM billing.money_accounts s
JOIN billing.customers c ON c.merchant_id = s.merchant_id AND c.id = s.customer_id
WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid AND s.currency = ANY(sqlc.arg(currencies)::text[])
  AND s.billing_mode IS NOT NULL
  AND (sqlc.narg(customer_id)::uuid IS NULL OR s.customer_id = sqlc.narg(customer_id)::uuid)
ORDER BY s.customer_id, s.currency;
