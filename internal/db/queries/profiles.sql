-- name: RegisterUnboundMerchant :one
-- Register a merchant (billing bucket) from config, idempotently. The
-- merchant carries ONLY billing/rail state; NO auth. A live group-bound
-- merchant holding the name returns no row: it is never adopted as a
-- host-owned merchant.
INSERT INTO billing.merchants (slug, environment, status)
VALUES (sqlc.arg(slug)::text, sqlc.arg(environment)::text, 'active')
ON CONFLICT (slug, environment) WHERE deleted_at IS NULL DO UPDATE SET updated_at = billing.merchants.updated_at
WHERE billing.merchants.permission_group_id IS NULL
RETURNING id;

-- name: GetMerchantDirectoryByID :one
SELECT id, slug, status, permission_group_id, environment, paired_merchant_id
FROM billing.merchants WHERE id=sqlc.arg(id)::uuid AND deleted_at IS NULL;
