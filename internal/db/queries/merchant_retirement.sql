-- name: ListMerchantRetirementCandidates :many
SELECT id,slug,created_at,permission_group_id::text AS group_id FROM billing.merchants
WHERE deleted_at IS NULL AND status='active' AND permission_group_id IS NOT NULL
AND created_at < sqlc.arg(created_before)::timestamptz
AND NOT (slug = ANY(sqlc.arg(reserved_slugs)::text[]))
AND (created_at,id) > (sqlc.arg(after_created_at)::timestamptz,sqlc.arg(after_id)::uuid)
ORDER BY created_at,id LIMIT sqlc.arg(page_limit)::bigint;

-- name: LockMerchantRetirementState :one
SELECT slug,permission_group_id,coalesce(deleted_at IS NULL AND status='active',false)::boolean AS live
FROM billing.merchants WHERE id=sqlc.arg(id)::uuid FOR UPDATE;

-- name: MarkMerchantRetired :exec
UPDATE billing.merchants SET status='deleted',deleted_at=sqlc.arg(retired_at)::timestamptz,
retired_at=sqlc.arg(retired_at)::timestamptz,updated_at=sqlc.arg(retired_at)::timestamptz
WHERE id=sqlc.arg(id)::uuid;

-- name: CompleteMerchantGroupRelease :exec
UPDATE billing.merchants SET group_release_completed_at=now(),updated_at=now()
WHERE id=sqlc.arg(id)::uuid AND permission_group_id=sqlc.arg(group_id)::text
AND retired_at IS NOT NULL AND deleted_at IS NOT NULL AND group_release_completed_at IS NULL;

-- name: ListPendingMerchantGroupReleases :many
SELECT id,coalesce(permission_group_id,'')::text AS group_id FROM billing.merchants
WHERE retired_at IS NOT NULL AND deleted_at IS NOT NULL AND group_release_completed_at IS NULL
ORDER BY retired_at,id LIMIT sqlc.arg(batch_limit)::bigint;

-- name: MerchantHasActivity :one
-- Retirement blockers: obligations, money history
-- (including tombstones), provider connections, integrations and catalog.
-- Every table here references billing.merchants, so the retirement row lock
-- serializes concurrent inserts. Tables reached through a NOT NULL foreign key
-- from one of these are implied; the rest are classified in
-- internal/merchants/retirement_activity_integration_test.go.
SELECT coalesce((EXISTS (SELECT 1 FROM billing.customers WHERE merchant_id = sqlc.arg(merchant_id)::uuid)
	OR EXISTS (SELECT 1 FROM billing.payments WHERE merchant_id = sqlc.arg(merchant_id)::uuid)
	OR EXISTS (SELECT 1 FROM billing.subscriptions WHERE merchant_id = sqlc.arg(merchant_id)::uuid)
	OR EXISTS (SELECT 1 FROM billing.ledger_accounts WHERE merchant_id = sqlc.arg(merchant_id)::uuid)
	OR EXISTS (SELECT 1 FROM billing.psps WHERE merchant_id = sqlc.arg(merchant_id)::uuid)
	OR EXISTS (SELECT 1 FROM billing.custodians WHERE merchant_id = sqlc.arg(merchant_id)::uuid)
	OR EXISTS (SELECT 1 FROM billing.webhook_events WHERE merchant_id = sqlc.arg(merchant_id)::uuid)
	OR EXISTS (SELECT 1 FROM billing.provider_intents WHERE merchant_id = sqlc.arg(merchant_id)::uuid)
	OR EXISTS (SELECT 1 FROM billing.eventlog_events WHERE merchant_id = sqlc.arg(merchant_id)::uuid)
	OR EXISTS (SELECT 1 FROM billing.products WHERE merchant_id = sqlc.arg(merchant_id)::uuid)
	OR EXISTS (SELECT 1 FROM billing.catalog_meters WHERE merchant_id = sqlc.arg(merchant_id)::uuid)), false)::boolean AS used;

-- name: MerchantLiveBilling :one
-- Soft-delete blockers: billing still running for the merchant's customers,
-- who could no longer cancel, pay or use what they paid for once every route
-- refuses the merchant: a subscription that bills or may (pending included),
-- access a subscription paid for that has not run out, an open invoice, an
-- unfinished provider operation. New rows reference billing.merchants, so the
-- merchant's row lock (LockMerchantRetirementState) holds their inserts back.
SELECT
  EXISTS (SELECT 1 FROM billing.subscriptions WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND deleted_at IS NULL
          AND status IN ('pending', 'active', 'past_due', 'awaiting_method', 'unverified'))::boolean AS subscriptions,
  EXISTS (SELECT 1 FROM billing.product_access WHERE merchant_id = sqlc.arg(merchant_id)::uuid
          AND source_type IN ('subscription', 'grace') AND revoked_at IS NULL AND deleted_at IS NULL
          AND (ends_at IS NULL OR ends_at > sqlc.arg(now)::timestamptz))::boolean AS paid_access,
  EXISTS (SELECT 1 FROM billing.invoices WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND status IN ('open', 'processing'))::boolean AS invoices,
  EXISTS (SELECT 1 FROM billing.provider_intents WHERE merchant_id = sqlc.arg(merchant_id)::uuid
          AND status IN ('pending', 'in_flight', 'unknown_needs_verify', 'failed_retryable'))::boolean AS operations;
