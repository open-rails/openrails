-- openrails prune: excess detection and soft deletion. Excess =
-- a local row of the pulled psp_id whose provider key is absent from the fresh
-- snapshot. Every row belongs to exactly one PSP and matching fails closed: a
-- row whose PSP was not pulled is out of scope. Nothing here DELETEs: a prune
-- sets deleted_at and records the run on the affected rows.

-- name: ListExcessSubscriptionsForPSP :many
-- read_from is when the prune began to read its provider, on the engine
-- clock that stamps created_at: a row created after it was landed by a pull
-- or webhook the snapshot may predate, and is never pruned. An empty
-- present_ids proves nothing, yet `x <> ALL('{}')` is true for every row: the
-- cardinality guard makes it match nothing, so even a caller that skipped its
-- own refusal cannot wipe a PSP's book.
SELECT s.id FROM billing.psps p JOIN billing.subscriptions s ON s.merchant_id = p.merchant_id AND s.psp_id = p.id
WHERE p.merchant_id = sqlc.arg(merchant_id)::uuid
  AND p.id = sqlc.arg(psp_id)::uuid
  AND s.rail_subscription_id IS NOT NULL
  AND s.deleted_at IS NULL
  AND s.created_at < sqlc.arg(read_from)::timestamptz
  AND cardinality(sqlc.arg(present_ids)::text[]) > 0
  AND NOT EXISTS (SELECT 1 FROM unnest(sqlc.arg(present_ids)::text[]) AS r(ref)
      WHERE billing.rail_subscription_key(p.rail, r.ref) = s.rail_subscription_key);

-- name: ListPSPSubscriptionCandidates :many
-- Every account-bound subscription a prune WOULD have considered. Reports what
-- a coverage-blocked pass skipped; never a deletion input.
SELECT id FROM billing.subscriptions
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND psp_id = sqlc.arg(psp_id)::uuid
  AND rail_subscription_id IS NOT NULL
  AND deleted_at IS NULL;

-- name: ListExcessPaymentsForPSP :many
-- Windowed: only payments inside the pulled [since, until] window are eligible
-- (a snapshot only proves absence within the window it covered). Same empty-set
-- refusal as the subscription query. Pending rows are local holds; chargebacks
-- are eligible only when the snapshot covers them.
SELECT id FROM billing.payments
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND psp_id = sqlc.arg(psp_id)::uuid
  AND deleted_at IS NULL
  AND status IS DISTINCT FROM 'pending'
  AND (reversal_kind IS DISTINCT FROM 'chargeback' OR sqlc.arg(covers_chargebacks)::boolean)
  AND reversal_kind IS DISTINCT FROM 'dispute_reversal'
  AND cardinality(sqlc.arg(present_txns)::text[]) > 0
  AND NOT EXISTS (SELECT 1 FROM unnest(sqlc.arg(present_txns)::text[]) AS t(tx) WHERE t.tx = billing.payments.transaction_id)
  AND created_at < sqlc.arg(read_from)::timestamptz
  AND (sqlc.narg(since)::timestamptz IS NULL OR occurred_at >= sqlc.narg(since)::timestamptz)
  AND (sqlc.narg(until)::timestamptz IS NULL OR occurred_at <= sqlc.narg(until)::timestamptz);

-- name: ListPSPPaymentCandidates :many
SELECT id FROM billing.payments
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND psp_id = sqlc.arg(psp_id)::uuid
  AND deleted_at IS NULL
  AND (sqlc.narg(since)::timestamptz IS NULL OR occurred_at >= sqlc.narg(since)::timestamptz)
  AND (sqlc.narg(until)::timestamptz IS NULL OR occurred_at <= sqlc.narg(until)::timestamptz);

-- name: SubscriptionHasGrant :one
-- A subscription that granted access (paid invoice, payment, book history, or
-- verified/book-bridged period) is retracted through convergence, never
-- row-deleted: prune only surfaces it.
SELECT (
  EXISTS(
    SELECT 1 FROM billing.invoices o
    WHERE o.merchant_id = sqlc.arg(merchant_id)::uuid
      AND o.subscription_id = sqlc.arg(subscription_id)::uuid
      AND o.status = 'paid'
  )
  OR EXISTS(
    SELECT 1 FROM billing.payments p
    WHERE p.merchant_id = sqlc.arg(merchant_id)::uuid
      AND p.subscription_id = sqlc.arg(subscription_id)::uuid
      AND p.deleted_at IS NULL
      AND p.reversal_kind IS NULL
      AND p.amount > 0
  )
  OR EXISTS(
    SELECT 1 FROM billing.product_access pa
    WHERE pa.merchant_id = sqlc.arg(merchant_id)::uuid
      AND pa.source_type = 'book_history'
      AND pa.source_id = sqlc.arg(subscription_id)::uuid::text
      AND pa.deleted_at IS NULL
  )
  OR EXISTS(
    SELECT 1 FROM billing.subscriptions s
    WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid
      AND s.id = sqlc.arg(subscription_id)::uuid
      AND s.deleted_at IS NULL
      AND s.status IN ('active', 'past_due')
  )
)::boolean AS has_grant;

-- name: PaymentHasProtectedDependents :one
-- A payment that feeds purchase/grant access or a wallet grant, reverses a
-- grant's payment, or backs a refund or an operation is retracted through
-- convergence, never pruned.
SELECT
  EXISTS(SELECT 1 FROM billing.product_access WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND payment_id = sqlc.arg(payment_id)::uuid)
  OR EXISTS(SELECT 1 FROM billing.credit_grants WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND payment_id = sqlc.arg(payment_id)::uuid)
  OR EXISTS(SELECT 1 FROM billing.payments r JOIN billing.credit_grants c ON c.merchant_id = r.merchant_id AND c.payment_id = r.refunded_payment_id
      WHERE r.merchant_id = sqlc.arg(merchant_id)::uuid AND r.id = sqlc.arg(payment_id)::uuid)
  OR EXISTS(SELECT 1 FROM billing.payments r WHERE r.merchant_id = sqlc.arg(merchant_id)::uuid AND r.refunded_payment_id = sqlc.arg(payment_id)::uuid AND r.deleted_at IS NULL)
  OR EXISTS(SELECT 1 FROM billing.payments r WHERE r.merchant_id = sqlc.arg(merchant_id)::uuid AND r.chargeback_payment_id = sqlc.arg(payment_id)::uuid)
  OR EXISTS(SELECT 1 FROM billing.disputes d WHERE d.merchant_id = sqlc.arg(merchant_id)::uuid
      AND sqlc.arg(payment_id)::uuid IN (d.reversal_payment_id, d.recovery_payment_id))
  OR EXISTS(SELECT 1 FROM billing.invoices i WHERE i.merchant_id = sqlc.arg(merchant_id)::uuid AND i.reopens_payment_id = sqlc.arg(payment_id)::uuid)
  OR EXISTS(SELECT 1 FROM billing.actions pi WHERE pi.merchant_id = sqlc.arg(merchant_id)::uuid AND pi.payment_id = sqlc.arg(payment_id)::uuid)
  OR EXISTS(SELECT 1 FROM billing.payment_collections pc WHERE pc.merchant_id = sqlc.arg(merchant_id)::uuid AND pc.payment_id = sqlc.arg(payment_id)::uuid)
  AS protected;

-- name: PruneSoftDeleteAccessBySubscription :many
UPDATE billing.product_access
SET deleted_at = sqlc.arg(now)::timestamptz,
    updated_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND source_type = 'book_history'
  AND source_id = sqlc.arg(subscription_id)::uuid::text
  AND deleted_at IS NULL
RETURNING id;

-- name: PruneSoftDeleteSubscriptionByID :many
UPDATE billing.subscriptions
SET deleted_at = sqlc.arg(now)::timestamptz,
    row_version = row_version + 1,
    tier_group = (SELECT p.tier_group FROM billing.products p WHERE p.merchant_id = subscriptions.merchant_id AND p.id = subscriptions.product_id FOR SHARE),
    updated_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND id = sqlc.arg(id)::uuid
  AND deleted_at IS NULL
RETURNING *;

-- name: PruneSoftDeletePaymentByID :execrows
UPDATE billing.payments
SET deleted_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND id = sqlc.arg(id)::uuid
  AND deleted_at IS NULL;

-- Destructive runs (maintenance_runs kinds prune, approval,
-- merchant_purge). A run is opened before anything is written, so a crash
-- mid-run leaves its starting record.

-- name: CreateDestructiveRun :one
INSERT INTO billing.maintenance_runs (
    id, merchant_id, psp_id, kind, actor, coverage, expected_rows, note
) VALUES (
    sqlc.arg(id)::uuid, sqlc.arg(merchant_id)::uuid, sqlc.narg(psp_id)::uuid,
    sqlc.arg(kind)::text, sqlc.arg(actor)::text,
    sqlc.narg(coverage)::jsonb, sqlc.narg(expected_rows)::bigint, sqlc.narg(note)::text
)
RETURNING *;

-- name: FinishDestructiveRun :one
UPDATE billing.maintenance_runs
SET status = sqlc.arg(status)::text,
    finished_at = sqlc.arg(now)::timestamptz,
    affected = sqlc.narg(affected)::jsonb
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND kind IN ('prune','approval','merchant_purge') AND id = sqlc.arg(id)::uuid
RETURNING *;

-- name: ListDestructiveRuns :many
SELECT * FROM billing.maintenance_runs
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND kind IN ('prune','approval','merchant_purge')
  AND (sqlc.narg(kind)::text IS NULL OR kind = sqlc.narg(kind)::text)
ORDER BY started_at DESC
LIMIT sqlc.arg(lim)::int;
