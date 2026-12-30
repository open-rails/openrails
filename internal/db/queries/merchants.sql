-- Merchant directory: provisioning and names.

-- name: InsertMerchant :exec
INSERT INTO billing.merchants (id, slug, environment, status, permission_group_id, provision_claim)
VALUES (sqlc.arg(id)::uuid, sqlc.arg(slug)::text, sqlc.arg(environment)::text, 'active', sqlc.arg(group_id)::text, sqlc.narg(provision_claim)::bytea);

-- name: MatchesMerchantProvisionClaim :one
SELECT EXISTS (
    SELECT 1 FROM billing.merchants
    WHERE id = sqlc.arg(id)::uuid AND provision_claim = sqlc.arg(claim)::bytea
      AND slug = sqlc.arg(slug)::text AND deleted_at IS NULL
);

-- name: LockMerchantProvisionClaim :exec
SELECT pg_advisory_lock(hashtextextended('openrails.merchant_provision:' || sqlc.arg(id)::uuid::text, 0));

-- name: FinishMerchantProvisionClaim :exec
UPDATE billing.merchants SET provision_claim = NULL
WHERE id = sqlc.arg(id)::uuid;

-- Never adopts or rebinds an existing row (restore destinations).
-- name: InsertRestoredMerchant :one
INSERT INTO billing.merchants (id, slug, environment, status, permission_group_id)
VALUES (sqlc.arg(id)::uuid, sqlc.arg(slug)::text, sqlc.arg(environment)::text, 'active', NULLIF(sqlc.arg(group_id)::text, ''))
ON CONFLICT DO NOTHING
RETURNING id;

-- Includes deleted rows so a group cannot silently acquire a new identity.
-- name: GetMerchantByGroupID :one
SELECT * FROM billing.merchants WHERE permission_group_id = sqlc.arg(group_id)::text;

-- name: GetLiveMerchant :one
SELECT * FROM billing.merchants
WHERE id = sqlc.arg(id)::uuid AND deleted_at IS NULL;

-- name: ListLiveMerchantsByGroupIDs :many
SELECT id, slug, environment, paired_merchant_id, permission_group_id::text AS group_id
FROM billing.merchants
WHERE permission_group_id = ANY(sqlc.arg(group_ids)::text[]) AND deleted_at IS NULL
ORDER BY slug, environment;

-- name: LockMerchantPairForRename :many
-- Locks an active merchant and its active paired twin (if any) in id order.
SELECT id, slug, environment, paired_merchant_id
FROM billing.merchants
WHERE deleted_at IS NULL
  AND (
    id = sqlc.arg(id)::uuid
    OR id = (
      SELECT paired_merchant_id
      FROM billing.merchants
      WHERE id = sqlc.arg(id)::uuid AND deleted_at IS NULL
    )
  )
ORDER BY id
FOR UPDATE;

-- name: RenameMerchant :exec
UPDATE billing.merchants SET slug = sqlc.arg(slug)::text, updated_at = now()
WHERE id = sqlc.arg(id)::uuid AND deleted_at IS NULL;

-- name: GetLiveMerchantBySlugAndEnvironment :one
SELECT id, slug, status, permission_group_id, environment, paired_merchant_id
FROM billing.merchants
WHERE slug = sqlc.arg(slug)::text AND environment = sqlc.arg(environment)::text AND deleted_at IS NULL;

-- name: GetMerchantEnvironment :one
SELECT environment, paired_merchant_id
FROM billing.merchants
WHERE id = sqlc.arg(id)::uuid AND deleted_at IS NULL;

-- name: SetMerchantPairedID :exec
UPDATE billing.merchants
SET paired_merchant_id = sqlc.arg(paired_merchant_id)::uuid,
    updated_at = now()
WHERE id = sqlc.arg(id)::uuid;

-- name: ListUnpairedGroupBoundLiveMerchantIDs :many
SELECT id
FROM billing.merchants
WHERE status = 'active'
  AND deleted_at IS NULL
  AND environment = 'live'
  AND paired_merchant_id IS NULL
  AND permission_group_id IS NOT NULL
ORDER BY created_at, id;

-- name: RecordPurgeInventory :one
INSERT INTO billing.maintenance_runs (merchant_id, kind, status, inventory_manifest, inventory_total_rows, finished_at)
VALUES (sqlc.arg(merchant_id)::uuid, 'purge_inventory', 'completed', sqlc.arg(manifest)::jsonb,
        (sqlc.arg(manifest)::jsonb ->> 'total_rows')::bigint, current_timestamp)
RETURNING id;

-- name: CountMatchingPurgeInventories :one
SELECT count(*) FROM billing.maintenance_runs
WHERE id = sqlc.arg(id)::uuid AND merchant_id = sqlc.arg(merchant_id)::uuid
  AND kind = 'purge_inventory' AND status = 'completed'
  AND inventory_total_rows = sqlc.arg(total_rows)::bigint
  AND inventory_manifest -> 'row_counts' = sqlc.arg(row_counts)::jsonb
  AND inventory_manifest -> 'secret_names' = sqlc.arg(secret_names)::jsonb;

-- name: LockMerchantManifestBootstrap :exec
SELECT pg_advisory_lock(sqlc.arg(lock_key)::bigint);

-- name: TryLockMerchantCreator :one
SELECT pg_try_advisory_xact_lock(hashtextextended('openrails.merchant_creation:' || sqlc.arg(owner_user_id)::text, 0));

-- name: GetMerchantCustomerAccountMode :one
SELECT customer_account_mode
FROM billing.merchants
WHERE id = sqlc.arg(id)::uuid AND deleted_at IS NULL;

-- name: SetMerchantCustomerAccountMode :exec
UPDATE billing.merchants
SET customer_account_mode = sqlc.arg(customer_account_mode)::text,
    updated_at = now()
WHERE id = sqlc.arg(id)::uuid;
