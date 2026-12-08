-- name: ListCustomerLimits :many
-- The named customers' own amounts on the merchant's limits.
SELECT id AS customer_id, limits
FROM billing.customers
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND id = ANY(sqlc.arg(customer_ids)::uuid[])
  AND limits <> '{}'::jsonb;

-- name: PutCustomerLimit :exec
UPDATE billing.customers
SET limits = limits || jsonb_build_object(sqlc.arg(limit_key)::text, sqlc.arg(amount)::bigint)
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND id = sqlc.arg(customer_id)::uuid
  AND (limits -> sqlc.arg(limit_key)::text) IS DISTINCT FROM to_jsonb(sqlc.arg(amount)::bigint);

-- name: DeleteCustomerLimit :exec
UPDATE billing.customers
SET limits = limits - sqlc.arg(limit_key)::text
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND id = sqlc.arg(customer_id)::uuid
  AND limits ? sqlc.arg(limit_key)::text;
