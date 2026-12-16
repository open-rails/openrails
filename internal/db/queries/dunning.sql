-- A dunning case lives on the bill it collects (invoices.dunning_*,
-- collection.Case): a usage invoice, or the renewal invoice of a
-- subscription's due that OpenRails charges or duns.

-- name: LockSubscriptionCase :one
-- The open renewal invoice of a subscription's due, holding its dunning case,
-- locked. Taken after the subscription's own lock.
SELECT * FROM billing.invoices
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND subscription_id = sqlc.arg(subscription_id)::uuid
  AND origin = 'subscription' AND subscription_bill_kind = 'renewal' AND collection_owner IN ('engine', 'nmi_schedule')
  AND period_starts_at = sqlc.arg(due_at)::timestamptz AND status = 'open'
ORDER BY created_at, id
LIMIT 1
FOR UPDATE;

-- name: GetSubscriptionCaseAt :one
-- The open renewal invoice of a subscription's due at a specific period start,
-- read without taking a lock.
SELECT * FROM billing.invoices
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND subscription_id = sqlc.arg(subscription_id)::uuid
  AND origin = 'subscription'
  AND subscription_bill_kind = 'renewal'
  AND collection_owner = sqlc.arg(collection_owner)::text
  AND period_starts_at = sqlc.arg(due_at)::timestamptz
  AND status = 'open'
ORDER BY created_at, id
LIMIT 1;

-- name: ListSubscriptionCases :many
-- The dunning cases of subscriptions: each one's open renewal invoice for its
-- current due.
SELECT DISTINCT ON (i.subscription_id) i.*
FROM billing.invoices i
JOIN billing.subscriptions s ON s.merchant_id = i.merchant_id AND s.id = i.subscription_id
WHERE i.merchant_id = sqlc.arg(merchant_id)::uuid AND s.id = ANY(sqlc.arg(subscription_ids)::uuid[])
  AND i.origin = 'subscription' AND i.subscription_bill_kind = 'renewal' AND i.collection_owner = s.collection_policy
  AND i.period_starts_at = s.current_period_ends_at AND i.status = 'open'
ORDER BY i.subscription_id, i.created_at, i.id;

-- name: SaveDunningCase :execrows
-- Writes a bill's dunning case as the dunning decision left it.
UPDATE billing.invoices
SET collection_method = sqlc.arg(collection_method)::text,
    next_collection_attempt_at = sqlc.narg(next_attempt_at)::timestamptz,
    dunning_declines = sqlc.arg(declines)::int,
    dunning_transient_declines = sqlc.arg(transient_declines)::int,
    dunning_declined_at = sqlc.narg(declined_at)::timestamptz,
    dunning_advised_at = sqlc.narg(advised_at)::timestamptz,
    dunning_wait = sqlc.narg(wait)::text,
    dunning_ends_at = sqlc.narg(ends_at)::timestamptz,
    dunning_resumed_at = sqlc.narg(resumed_at)::timestamptz,
    dunning_retry_reason = sqlc.narg(retry_reason)::text,
    dunning_scheduled_window = sqlc.narg(scheduled_window)::text,
    updated_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid AND dunning_declines IS NOT NULL;

-- name: CloseSubscriptionCase :exec
-- A subscription that left dunning on the due, or whose period moved past
-- it, schedules nothing more on that due's renewal invoice; its counts stay
-- as evidence.
UPDATE billing.invoices
SET next_collection_attempt_at = NULL, dunning_advised_at = NULL, dunning_wait = NULL, dunning_ends_at = NULL, dunning_resumed_at = NULL,
    dunning_retry_reason = NULL, dunning_scheduled_window = NULL,
    updated_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND subscription_id = sqlc.arg(subscription_id)::uuid
  AND origin = 'subscription' AND subscription_bill_kind = 'renewal' AND collection_owner IN ('engine', 'nmi_schedule')
  AND period_starts_at = sqlc.arg(due_at)::timestamptz AND status = 'open' AND dunning_declines IS NOT NULL
  AND num_nonnulls(next_collection_attempt_at, dunning_advised_at, dunning_wait, dunning_ends_at, dunning_resumed_at, dunning_retry_reason, dunning_scheduled_window) > 0;

-- name: ListDunningReplans :many
-- A merchant's open dunning cases a policy edit re-plans: a retry scheduled
-- after a charged decline, and a renewal's wait (its card wait re-ended, its
-- member's access re-granted). Locked, on the due and wait indexes: as many
-- as cases are open.
SELECT * FROM billing.invoices
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND status = 'open'
  AND ((next_collection_attempt_at IS NOT NULL AND payment_status <> 'processing' AND dunning_declines > 0 AND dunning_declined_at IS NOT NULL)
       OR (dunning_wait IS NOT NULL AND dunning_ends_at IS NOT NULL))
ORDER BY id
FOR UPDATE;

-- name: ListHeldRenewalCustomers :many
-- Customers with active, undeleted engine-collected subscriptions whose access
-- reads access_while_renewal_held. On subscriptions_status_idx: as many as
-- active engine members.
SELECT DISTINCT customer_id FROM billing.subscriptions
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND status = 'active'
  AND collection_policy = 'engine' AND deleted_at IS NULL
ORDER BY customer_id;
