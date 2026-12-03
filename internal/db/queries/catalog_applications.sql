-- name: GetCatalogRevision :one
SELECT catalog_revision FROM billing.merchants WHERE id=sqlc.arg(merchant_id)::uuid;

-- name: LockCatalogRevision :one
SELECT catalog_revision FROM billing.merchants WHERE id=sqlc.arg(merchant_id)::uuid FOR NO KEY UPDATE;

-- name: AdvanceCatalogRevision :one
UPDATE billing.merchants SET catalog_revision=catalog_revision+1 WHERE id=sqlc.arg(merchant_id)::uuid RETURNING catalog_revision;

-- name: SetCatalogBatchMerchant :exec
SELECT set_config('openrails.catalog_batch_merchant_id',sqlc.arg(merchant_id)::text,true);

-- name: LockCatalogApplicationPSP :one
SELECT * FROM billing.psps WHERE merchant_id=sqlc.arg(merchant_id)::uuid AND id=sqlc.arg(id)::uuid FOR SHARE NOWAIT;

-- name: LockCatalogKey :exec
SELECT pg_advisory_xact_lock(hashtextextended(sqlc.arg(lock_key)::text, 0));
