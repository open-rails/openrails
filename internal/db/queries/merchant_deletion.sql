-- name: ListUnusedMerchants :many
-- CROSS-MERCHANT: live, group-bound, unreserved merchants that never used
-- OpenRails, oldest first, created before the cutoff; merchant_id narrows it
-- to one. Paired test books are never listed independently, and a paired live
-- merchant is unused only when neither its live book nor its paired test book
-- has activity. Every table here references billing.merchants, so a merchant's
-- row lock (LockMerchantDeletionState) holds back the inserts that would make
-- it used. Tables reached through a NOT NULL foreign key from one of these are
-- implied.
SELECT m.id, m.slug, m.created_at, m.permission_group_id::text AS group_id
FROM billing.merchants m
WHERE m.deleted_at IS NULL AND m.status = 'active' AND m.permission_group_id IS NOT NULL
  AND NOT (m.environment = 'test' AND m.paired_merchant_id IS NOT NULL)
  AND (sqlc.narg(created_before)::timestamptz IS NULL OR m.created_at < sqlc.narg(created_before)::timestamptz)
  AND NOT (m.slug = ANY(sqlc.arg(reserved_slugs)::text[]))
  AND (sqlc.narg(merchant_id)::uuid IS NULL OR m.id = sqlc.narg(merchant_id)::uuid)
  AND (m.created_at, m.id) > (sqlc.arg(after_created_at)::timestamptz, sqlc.arg(after_id)::uuid)
  AND NOT EXISTS (SELECT 1 FROM billing.customers x WHERE x.merchant_id = ANY(ARRAY[m.id, m.paired_merchant_id]))
  AND NOT EXISTS (SELECT 1 FROM billing.payments x WHERE x.merchant_id = ANY(ARRAY[m.id, m.paired_merchant_id]))
  AND NOT EXISTS (SELECT 1 FROM billing.subscriptions x WHERE x.merchant_id = ANY(ARRAY[m.id, m.paired_merchant_id]))
  AND NOT EXISTS (SELECT 1 FROM billing.credit_balances x WHERE x.merchant_id = ANY(ARRAY[m.id, m.paired_merchant_id]))
  AND NOT EXISTS (SELECT 1 FROM billing.receivables x WHERE x.merchant_id = ANY(ARRAY[m.id, m.paired_merchant_id]))
  AND NOT EXISTS (SELECT 1 FROM billing.psps x WHERE x.merchant_id = ANY(ARRAY[m.id, m.paired_merchant_id]))
  AND NOT EXISTS (SELECT 1 FROM billing.card_vaults x WHERE x.merchant_id = ANY(ARRAY[m.id, m.paired_merchant_id]))
  AND NOT EXISTS (SELECT 1 FROM billing.webhook_events x WHERE x.merchant_id = ANY(ARRAY[m.id, m.paired_merchant_id]))
  AND NOT EXISTS (SELECT 1 FROM billing.actions x WHERE x.merchant_id = ANY(ARRAY[m.id, m.paired_merchant_id]))
  AND NOT EXISTS (SELECT 1 FROM billing.payment_collections x WHERE x.merchant_id = ANY(ARRAY[m.id, m.paired_merchant_id]))
  AND NOT EXISTS (SELECT 1 FROM billing.eventlog_events x WHERE x.merchant_id = ANY(ARRAY[m.id, m.paired_merchant_id]))
  AND NOT EXISTS (SELECT 1 FROM billing.products x WHERE x.merchant_id = ANY(ARRAY[m.id, m.paired_merchant_id]))
  AND NOT EXISTS (SELECT 1 FROM billing.catalog_meters x WHERE x.merchant_id = ANY(ARRAY[m.id, m.paired_merchant_id]))
  AND NOT EXISTS (SELECT 1 FROM billing.discounts x WHERE x.merchant_id = ANY(ARRAY[m.id, m.paired_merchant_id]))
  AND NOT EXISTS (SELECT 1 FROM billing.credit_notes x WHERE x.merchant_id = ANY(ARRAY[m.id, m.paired_merchant_id]))
  AND NOT EXISTS (SELECT 1 FROM billing.merchant_document_sequences x WHERE x.merchant_id = ANY(ARRAY[m.id, m.paired_merchant_id]))
  AND NOT EXISTS (SELECT 1 FROM billing.shipping_rates x WHERE x.merchant_id = ANY(ARRAY[m.id, m.paired_merchant_id]))
  AND NOT EXISTS (SELECT 1 FROM billing.usage_event_corrections x WHERE x.merchant_id = ANY(ARRAY[m.id, m.paired_merchant_id]))
  AND NOT EXISTS (SELECT 1 FROM billing.usage_backfill_jobs x WHERE x.merchant_id = ANY(ARRAY[m.id, m.paired_merchant_id]))
  AND NOT EXISTS (SELECT 1 FROM billing.usage_rating_watermarks x WHERE x.merchant_id = ANY(ARRAY[m.id, m.paired_merchant_id]))
  AND NOT EXISTS (SELECT 1 FROM billing.usage_rating_failures x WHERE x.merchant_id = ANY(ARRAY[m.id, m.paired_merchant_id]))
  AND NOT EXISTS (SELECT 1 FROM billing.mrr_recompute_queue x WHERE x.merchant_id = ANY(ARRAY[m.id, m.paired_merchant_id]))
  AND NOT EXISTS (SELECT 1 FROM billing.mrr_movements x WHERE x.merchant_id = ANY(ARRAY[m.id, m.paired_merchant_id]))
  AND NOT EXISTS (SELECT 1 FROM billing.mrr_movement_lines x WHERE x.merchant_id = ANY(ARRAY[m.id, m.paired_merchant_id]))
  AND NOT EXISTS (SELECT 1 FROM billing.mrr_cancel_episodes x WHERE x.merchant_id = ANY(ARRAY[m.id, m.paired_merchant_id]))
  AND NOT EXISTS (SELECT 1 FROM billing.mrr_rollup_hourly x WHERE x.merchant_id = ANY(ARRAY[m.id, m.paired_merchant_id]))
  AND NOT EXISTS (SELECT 1 FROM billing.mrr_checkpoint_daily x WHERE x.merchant_id = ANY(ARRAY[m.id, m.paired_merchant_id]))
  AND NOT EXISTS (SELECT 1 FROM billing.mrr_cohort_monthly x WHERE x.merchant_id = ANY(ARRAY[m.id, m.paired_merchant_id]))
  AND NOT EXISTS (SELECT 1 FROM billing.mrr_retention_monthly x WHERE x.merchant_id = ANY(ARRAY[m.id, m.paired_merchant_id]))
  AND NOT EXISTS (SELECT 1 FROM billing.mrr_checkpoint_watermark x WHERE x.merchant_id = ANY(ARRAY[m.id, m.paired_merchant_id]) AND (x.max_log_occurred_at IS NOT NULL OR x.projected_through_id > 0))
ORDER BY m.created_at, m.id LIMIT sqlc.arg(page_limit)::bigint;

-- name: LockMerchantDeletionState :one
SELECT slug, permission_group_id, coalesce(deleted_at IS NULL AND status = 'active', false)::boolean AS live
FROM billing.merchants WHERE id = sqlc.arg(id)::uuid FOR UPDATE;

-- name: LockPendingGroupDeletion :one
-- The merchant's row while its group deletion is still pending: a restore
-- waits for the deletion, and then finds the group gone.
SELECT id FROM billing.merchants
WHERE id = sqlc.arg(id)::uuid AND permission_group_id = sqlc.arg(group_id)::text
  AND deleted_at IS NOT NULL AND permission_group_deleted_at IS NULL
FOR UPDATE;

-- name: MarkPermissionGroupDeleted :exec
UPDATE billing.merchants SET permission_group_deleted_at = now(), updated_at = now()
WHERE id = sqlc.arg(id)::uuid AND permission_group_id = sqlc.arg(group_id)::text
  AND deleted_at IS NOT NULL AND permission_group_deleted_at IS NULL;

-- name: ListPendingGroupDeletions :many
-- CROSS-MERCHANT: deleted merchants whose permission group is not yet
-- deleted, longest deleted first.
SELECT id, permission_group_id::text AS group_id FROM billing.merchants
WHERE deleted_at IS NOT NULL AND permission_group_id IS NOT NULL AND permission_group_deleted_at IS NULL
ORDER BY deleted_at, id LIMIT sqlc.arg(batch_limit)::bigint;

-- name: MerchantLiveBilling :one
-- Soft-delete blockers: billing still running for the merchant's customers,
-- who could no longer cancel, pay or use what they paid for once every route
-- refuses the merchant: a subscription that bills or may (pending included),
-- access a subscription paid for that has not run out, an open invoice or
-- checkout, or an unfinished provider operation. New rows reference billing.merchants, so the
-- merchant's row lock (LockMerchantDeletionState) holds their inserts back.
SELECT
  EXISTS (SELECT 1 FROM billing.subscriptions WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND deleted_at IS NULL
          AND status IN ('active', 'past_due')
          AND NOT cancel_at_period_end)::boolean AS subscriptions,
  EXISTS (SELECT 1 FROM billing.product_access WHERE merchant_id = sqlc.arg(merchant_id)::uuid
          AND source_type IN ('subscription', 'grace') AND revoked_at IS NULL AND deleted_at IS NULL
          AND (ends_at IS NULL OR ends_at > sqlc.arg(now)::timestamptz))::boolean AS paid_access,
  EXISTS (SELECT 1 FROM billing.invoices WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND status = 'open')::boolean AS invoices,
  EXISTS (SELECT 1 FROM billing.checkout_sessions WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND status = 'open'
          AND (expires_at > sqlc.arg(now)::timestamptz OR payment_status = 'processing'))::boolean AS checkouts,
  (EXISTS (SELECT 1 FROM billing.actions WHERE merchant_id = sqlc.arg(merchant_id)::uuid
          AND status IN ('pending', 'in_flight', 'unknown_needs_verify', 'failed_retryable'))
   OR EXISTS (SELECT 1 FROM billing.payment_collections WHERE merchant_id = sqlc.arg(merchant_id)::uuid
          AND status IN ('requires_action', 'processing')))::boolean AS operations;
