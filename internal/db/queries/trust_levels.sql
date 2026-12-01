-- name: ListCustomersTrustIn :many
-- What the customers' trust tier in one currency is read from, one row per
-- customer named: the explicit level and the paid totals the merchant's rules
-- read (merchantconfig.Settings.TrustTier).
SELECT c.customer_id::uuid AS customer_id, ms.tier AS explicit_tier,
    COALESCE(pt.net_paid_amount, 0)::bigint AS net_paid_amount, pt.first_paid_at
FROM unnest(sqlc.arg(customer_ids)::uuid[]) AS c(customer_id)
LEFT JOIN billing.money_settings ms
  ON ms.merchant_id = sqlc.arg(merchant_id)::uuid AND ms.customer_id = c.customer_id AND ms.currency = sqlc.arg(currency)::text
LEFT JOIN billing.customer_paid_totals pt
  ON pt.merchant_id = sqlc.arg(merchant_id)::uuid AND pt.customer_id = c.customer_id AND pt.currency = sqlc.arg(currency)::text;

-- name: ListCustomersTrust :many
-- What the customers' trust tiers are read from in each currency they hold an
-- explicit level or paid totals in, by customer and currency.
SELECT k.customer_id, k.currency, ms.tier AS explicit_tier,
    COALESCE(pt.net_paid_amount, 0)::bigint AS net_paid_amount, pt.first_paid_at
FROM (
    SELECT s.customer_id, s.currency FROM billing.money_settings s
    WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid AND s.customer_id = ANY(sqlc.arg(customer_ids)::uuid[]) AND s.tier IS NOT NULL
    UNION
    SELECT t.customer_id, t.currency FROM billing.customer_paid_totals t
    WHERE t.merchant_id = sqlc.arg(merchant_id)::uuid AND t.customer_id = ANY(sqlc.arg(customer_ids)::uuid[])
) k
LEFT JOIN billing.money_settings ms
  ON ms.merchant_id = sqlc.arg(merchant_id)::uuid AND ms.customer_id = k.customer_id AND ms.currency = k.currency
LEFT JOIN billing.customer_paid_totals pt
  ON pt.merchant_id = sqlc.arg(merchant_id)::uuid AND pt.customer_id = k.customer_id AND pt.currency = k.currency
ORDER BY k.customer_id, k.currency
LIMIT sqlc.arg(row_limit)::int;

-- name: ListAccountPolicyInputs :many
-- What binds the billing policy of the merchant's accounts in the currencies
-- (or one customer's): the customer's assignment, its explicit tier and paid
-- totals, and the account's own credit line and minimum.
SELECT s.customer_id, s.currency, c.billing_policy, s.tier, COALESCE(pt.net_paid_amount, 0)::bigint AS net_paid_amount, pt.first_paid_at,
    s.credit_limit_override, s.credit_limit_amount, s.usage_minimum_invoice_amount
FROM billing.money_settings s
JOIN billing.customers c ON c.merchant_id = s.merchant_id AND c.id = s.customer_id
LEFT JOIN billing.customer_paid_totals pt ON pt.merchant_id = s.merchant_id AND pt.customer_id = s.customer_id AND pt.currency = s.currency
WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid AND s.currency = ANY(sqlc.arg(currencies)::text[])
  AND (sqlc.narg(customer_id)::uuid IS NULL OR s.customer_id = sqlc.narg(customer_id)::uuid)
ORDER BY s.customer_id, s.currency;

-- name: GetCustomerPolicyInputs :one
-- What binds one customer's billing policy in a currency, settings or not.
SELECT c.billing_policy, ms.tier, COALESCE(pt.net_paid_amount, 0)::bigint AS net_paid_amount, pt.first_paid_at
FROM billing.customers c
LEFT JOIN billing.money_settings ms ON ms.merchant_id = c.merchant_id AND ms.customer_id = c.id AND ms.currency = sqlc.arg(currency)::text
LEFT JOIN billing.customer_paid_totals pt ON pt.merchant_id = c.merchant_id AND pt.customer_id = c.id AND pt.currency = sqlc.arg(currency)::text
WHERE c.merchant_id = sqlc.arg(merchant_id)::uuid AND c.id = sqlc.arg(customer_id)::uuid;
