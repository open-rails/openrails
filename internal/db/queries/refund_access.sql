-- name: MarkPaymentAccessRevoked :exec
-- This local access decision survives later policy changes and receipt replay.
UPDATE billing.payments
SET metadata = (coalesce(metadata, '{}'::jsonb) - 'refund_access_waiting_for_credit') || '{"refund_access_revoked":true}'::jsonb
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(payment_id)::uuid AND deleted_at IS NULL;

-- name: DeferRefundAccessUntilCreditReturn :exec
UPDATE billing.payments
SET metadata = coalesce(metadata, '{}'::jsonb) || '{"refund_access_waiting_for_credit":true}'::jsonb
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(payment_id)::uuid AND deleted_at IS NULL
  AND metadata->>'refund_access_revoked' IS DISTINCT FROM 'true';

-- name: LockPaymentSubscriptions :many
-- A cart payment can fund more than one membership. The caller locks the
-- customer first; all affected memberships follow in a stable order.
SELECT s.id FROM billing.subscriptions s
WHERE s.deleted_at IS NULL AND s.merchant_id=sqlc.arg(merchant_id)::uuid AND EXISTS (
 SELECT 1 FROM billing.payments p
 LEFT JOIN billing.invoices o ON o.merchant_id=p.merchant_id AND o.id=p.invoice_id
 LEFT JOIN billing.invoice_lines l ON l.merchant_id=o.merchant_id AND l.invoice_id=o.id
 WHERE p.deleted_at IS NULL AND p.merchant_id=s.merchant_id AND p.id=sqlc.arg(payment_id)::uuid
   AND p.customer_id=s.customer_id AND s.id IN (p.subscription_id,o.subscription_id,l.subscription_id)
)
ORDER BY s.id FOR NO KEY UPDATE;

-- name: RefundRevokedAccessWindow :one
-- Checks whether a purchase payment's refund already revoked its access so
-- retries and repair never reinstate revoked purchase windows.
SELECT EXISTS (
    SELECT 1 FROM billing.payments p
    WHERE p.merchant_id = sqlc.arg(merchant_id)::uuid
      AND p.customer_id = sqlc.arg(customer_id)::uuid
      AND p.id = sqlc.narg(payment_id)::uuid
      AND p.metadata->>'refund_access_revoked' = 'true'
);

-- name: RefundAccessNeedsReview :one
-- Adjustment bills and payments whose subscription underwent a seat or product
-- change for the same period may combine several payments. Without their
-- funding lineage, preserve access and raise a review finding.
WITH periods AS (
SELECT p.id AS payment_id, p.merchant_id, p.customer_id,
       s.id AS subscription_id, s.product_id AS current_product_id, s.quantity AS current_quantity,
       s.current_period_starts_at, s.current_period_ends_at,
       l.product_id, l.quantity, o.subscription_bill_kind,
       coalesce(o.period_starts_at, s.started_at) AS starts_at,
       CASE WHEN l.billing_interval_months IS NOT NULL AND l.access_duration_hours IS NULL THEN
         coalesce(o.period_ends_at, ((s.started_at AT TIME ZONE 'UTC') + make_interval(months => l.billing_interval_months)) AT TIME ZONE 'UTC')
       WHEN l.provider_access_default THEN
         coalesce(o.period_ends_at, pt.from_due_at, CASE WHEN s.terms_source='order:' || o.id::text THEN s.terms_due_at END, s.started_at + l.billing_interval_hours * interval '1 hour')
       ELSE coalesce(o.period_starts_at, s.started_at) + l.access_duration_hours * interval '1 hour' END AS ends_at
FROM billing.payments p
JOIN billing.invoices o ON o.merchant_id=p.merchant_id AND o.id=p.invoice_id AND o.customer_id=p.customer_id
JOIN billing.invoice_lines l ON l.merchant_id=o.merchant_id AND l.invoice_id=o.id
JOIN billing.subscriptions s ON s.merchant_id=p.merchant_id AND s.customer_id=p.customer_id
  AND s.deleted_at IS NULL AND s.id=coalesce(o.subscription_id,l.subscription_id)
LEFT JOIN billing.subscription_changes pt ON pt.merchant_id=p.merchant_id
  AND pt.subscription_id=s.id AND pt.kind='terms' AND pt.from_source='order:' || o.id::text
WHERE p.deleted_at IS NULL AND p.merchant_id=sqlc.arg(merchant_id)::uuid AND p.id=sqlc.arg(payment_id)::uuid
)
SELECT EXISTS (SELECT 1 WHERE NOT EXISTS (
 SELECT 1 FROM billing.payments p
 WHERE p.deleted_at IS NULL AND p.merchant_id=sqlc.arg(merchant_id)::uuid AND p.id=sqlc.arg(payment_id)::uuid
   AND p.metadata->>'refund_access_revoked'='true'
) AND (EXISTS (SELECT 1 FROM periods w WHERE w.subscription_bill_kind='adjustment')
 OR EXISTS (
   SELECT 1 FROM periods w
   JOIN billing.invoices adj ON adj.merchant_id = w.merchant_id AND adj.subscription_id = w.subscription_id
     AND adj.subscription_bill_kind = 'adjustment' AND adj.status = 'paid'
     AND adj.period_starts_at >= w.starts_at AND adj.period_starts_at < w.ends_at
 )
 OR EXISTS (
   SELECT 1 FROM billing.payments p WHERE p.deleted_at IS NULL AND p.merchant_id=sqlc.arg(merchant_id)::uuid
     AND p.id=sqlc.arg(payment_id)::uuid AND p.subscription_id IS NOT NULL AND NOT EXISTS (SELECT 1 FROM periods)
 )));
