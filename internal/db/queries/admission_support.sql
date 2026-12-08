-- Admission-plane support: hierarchical budget-scope policies. Budget
-- accounting lives in the Redis spendgate.

-- name: ListMerchantUnitsInUse :many
-- The merchant's own units something counts: a balance or a grant, a price,
-- a product's credit, a rate card or a credit allowance. Every code outside
-- the registry is a unit. A settings change may not remove or rescale one.
SELECT DISTINCT u.code::text AS code
FROM (
    SELECT b.currency AS code FROM billing.credit_balances b WHERE b.merchant_id = sqlc.arg(merchant_id)::uuid
    UNION ALL SELECT l.currency FROM billing.credit_grants l WHERE l.merchant_id = sqlc.arg(merchant_id)::uuid
    UNION ALL SELECT p.currency FROM billing.prices p WHERE p.merchant_id = sqlc.arg(merchant_id)::uuid
    UNION ALL SELECT pr.credit_grant ->> 'currency' FROM billing.products pr WHERE pr.merchant_id = sqlc.arg(merchant_id)::uuid AND pr.credit_grant IS NOT NULL
    UNION ALL SELECT a.currency FROM billing.catalog_allowances a WHERE a.merchant_id = sqlc.arg(merchant_id)::uuid
) u
WHERE u.code IS NOT NULL AND u.code <> ALL(sqlc.arg(registry)::text[])
ORDER BY 1;
