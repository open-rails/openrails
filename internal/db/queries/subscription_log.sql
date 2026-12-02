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
    (merchant_id, subscription_id, kind, occurred_at, decision, from_status, to_status, cancel_type,
     from_current_period_ends_at, to_current_period_ends_at, from_payment_method_id, to_payment_method_id, method_version_id,
     from_next_retry_at, to_next_retry_at, from_last_retry_at, to_last_retry_at, from_retry_attempts, to_retry_attempts,
     from_transient_retries, to_transient_retries, from_grace_ends_at, to_grace_ends_at, origin, actor, executor, operation_id)
VALUES (sqlc.arg(merchant_id)::uuid, sqlc.arg(subscription_id)::uuid, sqlc.arg(kind)::text, sqlc.arg(occurred_at)::timestamptz,
        sqlc.narg(decision)::text, sqlc.narg(from_status)::text, sqlc.narg(to_status)::text, sqlc.narg(cancel_type)::text,
        sqlc.narg(from_current_period_ends_at)::timestamptz, sqlc.narg(to_current_period_ends_at)::timestamptz,
        sqlc.narg(from_payment_method_id)::uuid, sqlc.narg(to_payment_method_id)::uuid, sqlc.narg(method_version_id)::uuid,
        sqlc.narg(from_next_retry_at)::timestamptz, sqlc.narg(to_next_retry_at)::timestamptz,
        sqlc.narg(from_last_retry_at)::timestamptz, sqlc.narg(to_last_retry_at)::timestamptz,
        sqlc.narg(from_retry_attempts)::int, sqlc.narg(to_retry_attempts)::int,
        sqlc.narg(from_transient_retries)::int, sqlc.narg(to_transient_retries)::int,
        sqlc.narg(from_grace_ends_at)::timestamptz, sqlc.narg(to_grace_ends_at)::timestamptz,
        sqlc.narg(origin)::text, sqlc.narg(actor)::text, sqlc.narg(executor)::text, sqlc.narg(operation_id)::uuid);

-- name: OpenSubscriptionCancellation :exec
INSERT INTO billing.subscription_cancellations (merchant_id, subscription_id, cancel_type, decided_at)
VALUES (sqlc.arg(merchant_id)::uuid, sqlc.arg(subscription_id)::uuid, sqlc.narg(cancel_type)::text, sqlc.arg(decided_at)::timestamptz);

-- name: ReverseSubscriptionCancellation :exec
UPDATE billing.subscription_cancellations SET reversed_at = sqlc.arg(reversed_at)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND subscription_id = sqlc.arg(subscription_id)::uuid AND reversed_at IS NULL;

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
-- became unverified; a second write keeps that.
INSERT INTO billing.psp_reads (merchant_id, subscription_id, psp_id, reason, due_at, created_at)
SELECT s.merchant_id, s.id, s.psp_id, 'unverified', sqlc.arg(unverified_at)::timestamptz, sqlc.arg(unverified_at)::timestamptz
FROM billing.subscriptions s
WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid AND s.id = sqlc.arg(subscription_id)::uuid
  AND s.collection_policy <> 'engine' AND s.rail_subscription_id IS NOT NULL
  AND s.rail IN ('nmi', 'stripe', 'ccbill')
ON CONFLICT (merchant_id, subscription_id, reason) DO NOTHING;

-- name: ForgetSubscriptionUnverified :exec
DELETE FROM billing.psp_reads
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND subscription_id = sqlc.arg(subscription_id)::uuid AND reason = 'unverified';

-- name: ReleaseOwnershipClaims :exec
-- Holders that ended no longer hold their product or tier group.
DELETE FROM billing.ownership_claims
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND holder_type = sqlc.arg(holder_type)::text AND holder_id = ANY(sqlc.arg(holder_ids)::uuid[]);

-- name: GetSubscriptionDefaultCard :one
-- The customer's default card for the price's currency, the card an
-- engine-collected NMI or Stripe subscription without its own uses.
SELECT ms.default_payment_method_id
FROM billing.prices p
JOIN billing.money_settings ms ON ms.merchant_id = p.merchant_id AND ms.customer_id = sqlc.arg(customer_id)::uuid AND ms.currency = p.currency
WHERE p.merchant_id = sqlc.arg(merchant_id)::uuid AND p.id = sqlc.arg(price_id)::uuid;

-- name: MarkStoredCardCheck :exec
-- A stored card a live subscription renews on is checked before the renewal:
-- due at once.
INSERT INTO billing.stored_card_checks (merchant_id, payment_method_id, due_at)
SELECT pm.merchant_id, pm.id, '-infinity' FROM billing.payment_methods pm
WHERE pm.merchant_id = sqlc.arg(merchant_id)::uuid AND pm.id = sqlc.arg(payment_method_id)::uuid
  AND pm.custodian IN ('basis_theory', 'platform') AND pm.status = 'active'
ON CONFLICT (merchant_id, payment_method_id) DO UPDATE SET due_at = '-infinity';

-- name: ReleaseLandedParks :many
-- A provider subscription that landed is no longer parked.
UPDATE billing.parked_provider_subscriptions p
SET released_at = now(), released_by = 'landed'
WHERE p.merchant_id = sqlc.arg(merchant_id)::uuid AND p.psp_id = sqlc.arg(psp_id)::uuid
  AND billing.rail_subscription_key(p.rail, p.subscription_ref) = sqlc.arg(rail_subscription_key)::text
  AND p.released_at IS NULL
RETURNING p.subscription_ref;

-- name: ListLandedParkSubjects :many
-- Select a landed subscription's open records on its PSP's park findings.
SELECT s.* FROM billing.operator_finding_records s
JOIN billing.operator_findings f ON f.merchant_id = s.merchant_id AND f.id = s.finding_id
WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid AND s.finding_type IN ('life.subscription.unattributed', 'catalog.price.unmapped')
  AND s.subject_key = ANY(sqlc.arg(subscription_refs)::text[]) AND s.cleared_at IS NULL
  AND f.psp_id = sqlc.arg(psp_id)::uuid;

-- name: RecordCardVersionChanges :exec
-- A new version of a card is a change of every live subscription renewing on
-- it.
INSERT INTO billing.subscription_changes
    (merchant_id, subscription_id, kind, decision, from_payment_method_id, to_payment_method_id, method_version_id, origin, actor, executor, operation_id)
SELECT s.merchant_id, s.id, 'card_version', sqlc.arg(kind)::text, sqlc.arg(payment_method_id)::uuid, sqlc.arg(payment_method_id)::uuid,
       sqlc.arg(version_id)::uuid, sqlc.narg(origin)::text, sqlc.narg(actor)::text, sqlc.narg(executor)::text, sqlc.narg(operation_id)::uuid
FROM billing.subscriptions s
WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid AND s.customer_id = sqlc.arg(customer_id)::uuid
  AND billing.subscription_payment_method_id(s.merchant_id, s.customer_id, s.payment_method_id, s.price_id, s.rail, s.collection_policy) = sqlc.arg(payment_method_id)::uuid
  AND s.deleted_at IS NULL AND s.status IN ('active', 'past_due', 'awaiting_method', 'unverified');

-- name: RecordDefaultCardChanges :exec
-- A customer's default card changing in a currency is a change of every live
-- subscription that follows it there.
INSERT INTO billing.subscription_changes
    (merchant_id, subscription_id, kind, from_payment_method_id, to_payment_method_id, origin, actor, executor, operation_id)
SELECT s.merchant_id, s.id, 'default_card', sqlc.narg(from_payment_method_id)::uuid, sqlc.narg(to_payment_method_id)::uuid,
       sqlc.narg(origin)::text, sqlc.narg(actor)::text, sqlc.narg(executor)::text, sqlc.narg(operation_id)::uuid
FROM billing.subscriptions s
JOIN billing.prices p ON p.merchant_id = s.merchant_id AND p.id = s.price_id
WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid AND s.customer_id = sqlc.arg(customer_id)::uuid AND p.currency = sqlc.arg(currency)::text
  AND s.payment_method_id IS NULL AND s.rail IN ('stripe', 'nmi') AND s.collection_policy IN ('engine', 'nmi_schedule')
  AND s.deleted_at IS NULL AND s.status IN ('active', 'past_due', 'awaiting_method', 'unverified');

-- name: ReleaseInactiveDefaults :many
-- A default card no longer active is no customer's default.
WITH released AS (
    SELECT ms.customer_id, ms.currency FROM billing.money_settings ms
    JOIN billing.payment_methods pm ON pm.merchant_id = ms.merchant_id AND pm.id = ms.default_payment_method_id
    WHERE ms.merchant_id = sqlc.arg(merchant_id)::uuid AND ms.default_payment_method_id = sqlc.arg(payment_method_id)::uuid AND pm.status <> 'active'
    FOR UPDATE OF ms
)
UPDATE billing.money_settings ms SET default_payment_method_id = NULL, updated_at = now()
FROM released r
WHERE ms.merchant_id = sqlc.arg(merchant_id)::uuid AND ms.customer_id = r.customer_id AND ms.currency = r.currency
RETURNING ms.customer_id, ms.currency;

-- name: ReleaseEndedAccessClaims :exec
-- Access windows revoked or deleted no longer hold their product or tier
-- group.
DELETE FROM billing.ownership_claims c
USING billing.product_access a
WHERE c.merchant_id = sqlc.arg(merchant_id)::uuid AND c.holder_type = 'product_access' AND c.holder_id = a.id
  AND a.merchant_id = c.merchant_id AND a.id = ANY(sqlc.arg(ids)::uuid[])
  AND (a.revoked_at IS NOT NULL OR a.deleted_at IS NOT NULL);
