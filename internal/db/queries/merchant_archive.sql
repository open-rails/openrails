-- Merchant billing archive export/restore (the per-table SQL is profile-driven
-- and stays in internal/merchantarchive).

-- name: LiveMerchantExists :one
SELECT EXISTS (
    SELECT 1 FROM billing.merchants
    WHERE id = sqlc.arg(id)::uuid AND status = 'active' AND deleted_at IS NULL
);

-- name: CheckBillingRestoreBalances :exec
SELECT billing.check_billing_restore_balances(sqlc.arg(merchant_id)::uuid);

-- name: GetCompletedBillingRestore :one
-- The merchant's restore that landed, if one did: its digest and rows.
SELECT id, summary ->> 'digest' AS digest, (summary ->> 'rows')::bigint AS rows
FROM billing.maintenance_runs
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND kind = 'billing_restore' AND status = 'completed';

-- name: InsertBillingRestoreReceipt :one
INSERT INTO billing.maintenance_runs (merchant_id, kind, actor) VALUES (sqlc.arg(merchant_id)::uuid, 'billing_restore', 'merchantarchive')
RETURNING id;

-- name: FinishBillingRestoreReceipt :execrows
UPDATE billing.maintenance_runs
SET status = 'completed', finished_at = now(), summary = jsonb_build_object('digest', sqlc.arg(digest)::text, 'rows', sqlc.arg(rows)::bigint)
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid AND kind = 'billing_restore' AND status = 'running';

-- name: SetCatalogRevision :exec
UPDATE billing.merchants SET catalog_revision = sqlc.arg(revision)::bigint WHERE id = sqlc.arg(merchant_id)::uuid;

-- name: CatalogApplicationsAfterRevisionExist :one
SELECT EXISTS (
    SELECT 1 FROM billing.catalog_applications
    WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND applied_revision > sqlc.arg(revision)::bigint
);


-- name: HighestRestoredInvoiceNumber :one
SELECT coalesce(max(number), 0)::bigint FROM billing.invoices
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND number IS NOT NULL;

-- The same row lock as a restore's receipt. Check for a committed receipt
-- in a separate statement after this lock, so the read sees the latest commit.
-- name: LockBillingRestoreTarget :one
SELECT id FROM billing.merchants
WHERE id = sqlc.arg(merchant_id)::uuid AND status = 'active' AND deleted_at IS NULL
FOR UPDATE;

-- name: HasCompletedBillingRestore :one
SELECT EXISTS (
    SELECT 1 FROM billing.maintenance_runs
    WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND kind = 'billing_restore' AND status = 'completed'
);
