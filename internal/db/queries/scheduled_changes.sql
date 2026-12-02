-- billing.scheduled_changes: a customer's or staff's change waiting for its
-- renewal. At most one is scheduled per subscription
-- (scheduled_changes_subscription_id_key).

-- name: CreateScheduledChange :one
INSERT INTO billing.scheduled_changes (
    merchant_id, subscription_id, from_price_id, price_id, quantity, unit_mrr, effective_at,
    status, invoker, reason, created_at
) VALUES (
    sqlc.arg(merchant_id)::uuid, sqlc.arg(subscription_id)::uuid, sqlc.arg(from_price_id)::uuid,
    sqlc.arg(price_id)::uuid, sqlc.narg(quantity)::int, sqlc.arg(unit_mrr)::bigint, sqlc.arg(effective_at)::timestamptz,
    'scheduled', sqlc.narg(invoker)::text, sqlc.narg(reason)::text, sqlc.arg(created_at)::timestamptz
)
RETURNING *;

-- name: GetScheduledChange :one
SELECT * FROM billing.scheduled_changes
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid;

-- name: GetPendingScheduledChange :one
SELECT * FROM billing.scheduled_changes
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND subscription_id = sqlc.arg(subscription_id)::uuid
  AND status = 'scheduled';

-- The pending changes of a page of subscriptions.
-- name: ListPendingScheduledChanges :many
SELECT * FROM billing.scheduled_changes
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND subscription_id = ANY(sqlc.arg(subscription_ids)::uuid[])
  AND status = 'scheduled';

-- name: CancelScheduledChange :one
UPDATE billing.scheduled_changes SET status = 'canceled', canceled_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid AND status = 'scheduled'
RETURNING *;

-- name: ApplyScheduledChange :one
UPDATE billing.scheduled_changes SET status = 'applied', applied_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid AND status = 'scheduled'
RETURNING *;
