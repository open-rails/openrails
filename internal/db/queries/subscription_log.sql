-- What a subscription write changed, written by internal/subscriptionlog in
-- the writer's transaction.

-- name: LockSubscriptionsForChange :many
-- The rows a write is about to change, locked in id order: their images
-- before it.
SELECT * FROM billing.subscriptions
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = ANY(sqlc.arg(ids)::uuid[])
ORDER BY id
FOR NO KEY UPDATE;

-- name: InsertSubscriptionChange :exec
INSERT INTO billing.subscription_changes
    (merchant_id, subscription_id, kind, occurred_at, decision, from_status, to_status,
     from_dunning_state, to_dunning_state, end_reason,
     cancel_action, to_canceled_at, to_ended_at,
     from_current_period_ends_at, to_current_period_ends_at, from_payment_method_id, to_payment_method_id,
     from_grace_ends_at, to_grace_ends_at, origin, actor, executor, operation_id,
     from_price_id, to_price_id, from_quantity, to_quantity, price_migration_id, reason, risk_reason)
VALUES (sqlc.arg(merchant_id)::uuid, sqlc.arg(subscription_id)::uuid, sqlc.arg(kind)::text, sqlc.arg(occurred_at)::timestamptz,
        sqlc.narg(decision)::text, sqlc.narg(from_status)::text, sqlc.narg(to_status)::text,
        sqlc.narg(from_dunning_state)::text, sqlc.narg(to_dunning_state)::text,
        sqlc.narg(end_reason)::text,
        sqlc.narg(cancel_action)::text, sqlc.narg(to_canceled_at)::timestamptz, sqlc.narg(to_ended_at)::timestamptz,
        sqlc.narg(from_current_period_ends_at)::timestamptz, sqlc.narg(to_current_period_ends_at)::timestamptz,
        sqlc.narg(from_payment_method_id)::uuid, sqlc.narg(to_payment_method_id)::uuid,
        sqlc.narg(from_grace_ends_at)::timestamptz, sqlc.narg(to_grace_ends_at)::timestamptz,
        sqlc.narg(origin)::text, sqlc.narg(actor)::text, sqlc.narg(executor)::text, sqlc.narg(operation_id)::uuid,
        sqlc.narg(from_price_id)::uuid, sqlc.narg(to_price_id)::uuid,
        sqlc.narg(from_quantity)::int, sqlc.narg(to_quantity)::int,
        sqlc.narg(price_migration_id)::uuid, sqlc.narg(reason)::text, sqlc.narg(risk_reason)::text);

-- name: LatestCancelChange :one
-- The subscription's latest cancel episode action, dates, and reason.
SELECT id, occurred_at, cancel_action, end_reason, to_canceled_at, to_ended_at, reason
FROM billing.subscription_changes
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND subscription_id = sqlc.arg(subscription_id)::uuid
  AND kind = 'status'
  AND cancel_action IS NOT NULL
ORDER BY occurred_at DESC, id DESC
LIMIT 1;

-- name: LatestSubscriptionChangeTime :one
-- The latest timestamp of any lifecycle/billing/risk change on the subscription,
-- used to keep late-stamped writes monotonically ordered under the row lock.
SELECT occurred_at
FROM billing.subscription_changes
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND subscription_id = sqlc.arg(subscription_id)::uuid
  AND kind IN ('status', 'price', 'risk', 'item_added', 'item_updated', 'item_removed')
ORDER BY occurred_at DESC, id DESC
LIMIT 1;

-- name: LatestSubscriptionRiskState :one
-- The subscription's latest non-ended risk event from subscription_changes_risk_idx.
SELECT kind, to_status, to_dunning_state, risk_reason, occurred_at
FROM billing.subscription_changes
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND subscription_id = sqlc.arg(subscription_id)::uuid
  AND (kind = 'risk' OR (kind = 'status' AND (from_status = 'past_due' OR to_status = 'past_due')))
  AND NOT (kind = 'status' AND to_status = 'ended')
ORDER BY occurred_at DESC, id DESC
LIMIT 1;

-- name: LatestStatusChange :one
-- The subscription's latest status change: its decision, and the end reason
-- and detail a held provider notice stated on it.
SELECT decision, end_reason, reason FROM billing.subscription_changes
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND subscription_id = sqlc.arg(subscription_id)::uuid AND kind = 'status'
ORDER BY occurred_at DESC, id DESC
LIMIT 1;

-- name: InsertRenewalMissed :execrows
-- An NMI renewal decided missed, once per due: a later read never decides it
-- again (no row).
INSERT INTO billing.subscription_changes
    (merchant_id, subscription_id, kind, occurred_at, decision, from_current_period_ends_at, origin, actor, executor, operation_id)
VALUES (sqlc.arg(merchant_id)::uuid, sqlc.arg(subscription_id)::uuid, 'renewal_missed', sqlc.arg(occurred_at)::timestamptz,
        sqlc.arg(reason)::text, sqlc.arg(due_at)::timestamptz,
        sqlc.narg(origin)::text, sqlc.narg(actor)::text, sqlc.narg(executor)::text, sqlc.narg(operation_id)::uuid)
ON CONFLICT (merchant_id, subscription_id, from_current_period_ends_at) WHERE kind = 'renewal_missed' DO NOTHING;

-- name: SubscriptionDecidedAfter :one
-- Whether the subscription's change log holds a change of one of decisions
-- recorded after after.
SELECT EXISTS (
    SELECT 1 FROM billing.subscription_changes
    WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND subscription_id = sqlc.arg(subscription_id)::uuid
      AND decision = ANY(sqlc.arg(decisions)::text[]) AND occurred_at > sqlc.arg(after)::timestamptz
);

-- name: ListPendingImportEnds :many
-- The end a book left pending on a subscription its provider is now ending.
-- The end's write applies it; ApplyPendingImportEnd spends it after.
SELECT pending_end FROM billing.import_records
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND object_id = sqlc.arg(subscription_id)::uuid AND kind = 'subscription'
  AND pending_end IS NOT NULL;

-- name: DropPendingImportEnd :exec
-- A cancel that says why supersedes the end a book left pending on the
-- subscription's import record.
UPDATE billing.import_records SET pending_end = NULL, updated_at = now()
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND object_id = sqlc.arg(subscription_id)::uuid AND kind = 'subscription'
  AND pending_end IS NOT NULL;

-- name: TrackSubscriptionUnverified :execrows
-- An unverified subscription awaits its verification read from when it
-- became unverified, a read already queued brought forward to then; a second
-- write keeps it. A blocked read stays blocked: its release reads it.
INSERT INTO billing.psp_reads (merchant_id, subscription_id, psp_id, reasons, due_at)
SELECT s.merchant_id, s.id, s.psp_id, '{unverified}', sqlc.arg(unverified_at)::timestamptz
FROM billing.subscriptions s
WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid AND s.id = sqlc.arg(subscription_id)::uuid
  AND s.collection_policy <> 'engine' AND s.rail_subscription_id IS NOT NULL
  AND s.rail IN ('nmi', 'stripe', 'ccbill')
ON CONFLICT (merchant_id, subscription_id) DO UPDATE
SET reasons = billing.psp_reads.reasons || EXCLUDED.reasons, due_at = LEAST(billing.psp_reads.due_at, EXCLUDED.due_at), updated_at = now()
WHERE NOT 'unverified' = ANY(billing.psp_reads.reasons);

-- name: ForgetSubscriptionUnverified :exec
-- Its verification leaves the subscription's queued read, and a read queued
-- for nothing else goes.
WITH gone AS (
    DELETE FROM billing.psp_reads
    WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND subscription_id = sqlc.arg(subscription_id)::uuid AND reasons = '{unverified}'
)
UPDATE billing.psp_reads SET reasons = array_remove(reasons, 'unverified'), updated_at = now()
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND subscription_id = sqlc.arg(subscription_id)::uuid
  AND 'unverified' = ANY(reasons) AND reasons <> '{unverified}';

-- name: GetSubscriptionDefaultCard :one
-- The customer's default card, the card a priced card subscription without
-- its own uses.
SELECT default_payment_method_id FROM billing.customers
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(customer_id)::uuid;

-- name: MarkStoredCardCheck :exec
-- A stored card a live subscription renews on is checked before the renewal:
-- due at once.
INSERT INTO billing.stored_card_checks (merchant_id, payment_method_id, due_at)
SELECT pm.merchant_id, pm.id, '-infinity' FROM billing.payment_methods pm
WHERE pm.merchant_id = sqlc.arg(merchant_id)::uuid AND pm.id = sqlc.arg(payment_method_id)::uuid
  AND pm.custodian = ANY(sqlc.arg(custodians)::text[]) AND pm.status = 'active'
ON CONFLICT (merchant_id, payment_method_id) DO UPDATE SET due_at = '-infinity';

-- name: RecordDefaultCardChanges :exec
-- A customer's default card changing is a change of every live subscription
-- that follows it.
INSERT INTO billing.subscription_changes
    (merchant_id, subscription_id, kind, from_payment_method_id, to_payment_method_id, origin, actor, executor, operation_id)
SELECT s.merchant_id, s.id, 'default_card', sqlc.narg(from_payment_method_id)::uuid, sqlc.narg(to_payment_method_id)::uuid,
       sqlc.narg(origin)::text, sqlc.narg(actor)::text, sqlc.narg(executor)::text, sqlc.narg(operation_id)::uuid
FROM billing.subscriptions s
WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid AND s.customer_id = sqlc.arg(customer_id)::uuid AND s.price_id IS NOT NULL
  AND s.payment_method_id IS NULL AND s.rail IN ('stripe', 'nmi') AND s.collection_policy IN ('engine', 'nmi_schedule')
  AND s.deleted_at IS NULL AND s.status IN ('active', 'past_due');

-- name: ReleaseInactiveDefaults :many
-- A default card no longer active is not its customer's default.
UPDATE billing.customers c SET default_payment_method_id = NULL
FROM billing.payment_methods pm
WHERE pm.merchant_id = sqlc.arg(merchant_id)::uuid AND pm.id = sqlc.arg(payment_method_id)::uuid AND pm.status <> 'active'
  AND c.merchant_id = pm.merchant_id AND c.id = pm.customer_id AND c.default_payment_method_id = pm.id
RETURNING c.id AS customer_id;

