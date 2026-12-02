-- billing.subscriptions. Every write returns the rows it wrote to
-- subscriptionlog, which records what it changed. A write that moves the
-- product, status or deletion takes the product's tier group, read under a
-- share lock so a tier-group change of the product waits for it.

-- name: CreateSubscription :one
INSERT INTO billing.subscriptions (
    id, merchant_id, customer_id, product_id, price_id,
    access_duration_hours_snapshot, provider_access_default_snapshot, status, started_at,
    ended_at, current_period_starts_at, current_period_ends_at, rail,
    rail_subscription_id, payment_method_id, last_retry_at,
    retry_attempts, next_retry_at, grace_ends_at, cancel_feedback,
    cancel_type, canceled_at, deletion_scheduled_at, gateway_response,
    created_at, updated_at, psp_id, collection_policy, quantity,
    unverified_reason, tier_group
) SELECT
    $1, sqlc.arg(merchant_id)::uuid, $2, $3, $4,
    sqlc.narg(access_duration_hours_snapshot)::int, sqlc.arg(provider_access_default_snapshot)::boolean,
    COALESCE(NULLIF(sqlc.arg(status)::text, ''), 'pending'),
    sqlc.narg(started_at)::timestamptz,
    sqlc.narg(ended_at), sqlc.narg(current_period_starts_at), sqlc.narg(current_period_ends_at),
    sqlc.arg(rail), NULLIF(sqlc.arg(rail_subscription_id)::text, ''),
    sqlc.narg(payment_method_id), sqlc.narg(last_retry_at),
    sqlc.narg(retry_attempts), sqlc.narg(next_retry_at), sqlc.narg(grace_ends_at),
    sqlc.narg(cancel_feedback), sqlc.narg(cancel_type), sqlc.narg(canceled_at),
    sqlc.narg(deletion_scheduled_at), sqlc.narg(gateway_response),
    COALESCE(NULLIF(sqlc.arg(created_at)::timestamptz, '0001-01-01 00:00:00+00'::timestamptz), now()),
    COALESCE(NULLIF(sqlc.arg(updated_at)::timestamptz, '0001-01-01 00:00:00+00'::timestamptz), now()),
    sqlc.arg(psp_id)::uuid,
    COALESCE(NULLIF(sqlc.arg(collection_policy)::text, ''), 'provider'),
    sqlc.narg(quantity)::int,
    CASE WHEN sqlc.arg(status)::text = 'unverified' THEN 'awaiting_provider' END,
    (SELECT p.tier_group FROM billing.products p WHERE p.merchant_id = sqlc.arg(merchant_id)::uuid AND p.id = $3 FOR SHARE)
RETURNING *;

-- name: UpdateSubscriptionAt :many
-- Full-column update (nil pointers CLEAR fields like canceled_at) against the
-- row version it was read at: a stale image never reverts a change.
UPDATE billing.subscriptions SET
    price_id = sqlc.narg(price_id)::uuid,
    product_id = sqlc.arg(product_id)::uuid,
    access_duration_hours_snapshot = sqlc.narg(access_duration_hours_snapshot)::int,
    provider_access_default_snapshot = sqlc.arg(provider_access_default_snapshot)::boolean,
    status = sqlc.arg(status),
    started_at = sqlc.narg(started_at)::timestamptz,
    ended_at = sqlc.narg(ended_at),
    current_period_starts_at = sqlc.narg(current_period_starts_at),
    current_period_ends_at = sqlc.narg(current_period_ends_at),
    rail = sqlc.arg(rail),
    -- An image keeps the stored spelling of the same provider id: only a
    -- provider contact respells it (RespellSubscription).
    rail_subscription_id = CASE WHEN billing.rail_subscription_key(sqlc.arg(rail)::text, NULLIF(sqlc.arg(rail_subscription_id)::text, '')) = subscriptions.rail_subscription_key
        THEN subscriptions.rail_subscription_id ELSE NULLIF(sqlc.arg(rail_subscription_id)::text, '') END,
    payment_method_id = sqlc.narg(payment_method_id),
    last_retry_at = sqlc.narg(last_retry_at),
    retry_attempts = sqlc.narg(retry_attempts),
    transient_retries = sqlc.arg(transient_retries)::int,
    next_retry_at = sqlc.narg(next_retry_at),
    grace_ends_at = sqlc.narg(grace_ends_at),
    retry_advised_at = sqlc.narg(retry_advised_at),
    cancel_feedback = sqlc.narg(cancel_feedback),
    cancel_type = sqlc.narg(cancel_type),
    canceled_at = sqlc.narg(canceled_at),
    deletion_scheduled_at = sqlc.narg(deletion_scheduled_at),
    -- Set only by MarkSubscriptionProviderEnded; a row leaving canceled drops it.
    provider_ended_at = CASE WHEN sqlc.arg(status)::text = 'canceled' THEN subscriptions.provider_ended_at END,
    gateway_response = sqlc.narg(gateway_response),
    quantity = sqlc.narg(quantity)::int,
    dunning_policy = sqlc.narg(dunning_policy)::jsonb,
    -- A resumed case is a dunning case: a row leaving dunning drops it.
    resumed_at = CASE WHEN sqlc.arg(status)::text IN ('past_due', 'awaiting_method') THEN sqlc.narg(resumed_at)::timestamptz END,
    unverified_reason = CASE WHEN sqlc.arg(status)::text = 'unverified'
        THEN COALESCE(CASE WHEN subscriptions.status = 'unverified' THEN subscriptions.unverified_reason END, 'awaiting_provider') END,
    tier_group = (SELECT p.tier_group FROM billing.products p WHERE p.merchant_id = subscriptions.merchant_id AND p.id = sqlc.arg(product_id)::uuid FOR SHARE),
    row_version = row_version + 1,
    updated_at = sqlc.arg(updated_at)
WHERE subscriptions.merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid
  AND row_version = sqlc.arg(expected_version)
  AND deleted_at IS NULL
RETURNING *;

-- name: UpdateSubscriptionDecided :many
-- A lifecycle decision: the full-row write that may change status, paid period
-- and cancellation, against the revision it was decided on. Nil pointers clear
-- fields like canceled_at on reactivation.
UPDATE billing.subscriptions SET
    price_id = sqlc.narg(price_id)::uuid,
    product_id = sqlc.arg(product_id)::uuid,
    access_duration_hours_snapshot = sqlc.narg(access_duration_hours_snapshot)::int,
    provider_access_default_snapshot = sqlc.arg(provider_access_default_snapshot)::boolean,
    status = sqlc.arg(status),
    started_at = sqlc.narg(started_at)::timestamptz,
    ended_at = sqlc.narg(ended_at),
    current_period_starts_at = sqlc.narg(current_period_starts_at),
    current_period_ends_at = sqlc.narg(current_period_ends_at),
    rail = sqlc.arg(rail),
    -- An image keeps the stored spelling of the same provider id: only a
    -- provider contact respells it (RespellSubscription).
    rail_subscription_id = CASE WHEN billing.rail_subscription_key(sqlc.arg(rail)::text, NULLIF(sqlc.arg(rail_subscription_id)::text, '')) = subscriptions.rail_subscription_key
        THEN subscriptions.rail_subscription_id ELSE NULLIF(sqlc.arg(rail_subscription_id)::text, '') END,
    payment_method_id = sqlc.narg(payment_method_id),
    last_retry_at = sqlc.narg(last_retry_at),
    retry_attempts = sqlc.narg(retry_attempts),
    transient_retries = sqlc.arg(transient_retries)::int,
    next_retry_at = sqlc.narg(next_retry_at),
    grace_ends_at = sqlc.narg(grace_ends_at),
    retry_advised_at = sqlc.narg(retry_advised_at),
    cancel_feedback = sqlc.narg(cancel_feedback),
    cancel_type = sqlc.narg(cancel_type),
    canceled_at = sqlc.narg(canceled_at),
    deletion_scheduled_at = sqlc.narg(deletion_scheduled_at),
    -- Set only by MarkSubscriptionProviderEnded; a row leaving canceled drops it.
    provider_ended_at = CASE WHEN sqlc.arg(status)::text = 'canceled' THEN subscriptions.provider_ended_at END,
    gateway_response = sqlc.narg(gateway_response),
    quantity = sqlc.narg(quantity)::int,
    dunning_policy = sqlc.narg(dunning_policy)::jsonb,
    -- A resumed case is a dunning case: a row leaving dunning drops it.
    resumed_at = CASE WHEN sqlc.arg(status)::text IN ('past_due', 'awaiting_method') THEN sqlc.narg(resumed_at)::timestamptz END,
    unverified_reason = CASE WHEN sqlc.arg(status)::text = 'unverified'
        THEN COALESCE(CASE WHEN subscriptions.status = 'unverified' THEN subscriptions.unverified_reason END, 'awaiting_provider') END,
    tier_group = (SELECT p.tier_group FROM billing.products p WHERE p.merchant_id = subscriptions.merchant_id AND p.id = sqlc.arg(product_id)::uuid FOR SHARE),
    row_version = row_version + 1,
    updated_at = sqlc.arg(updated_at),
    lifecycle_rev = lifecycle_rev + 1
WHERE subscriptions.merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid
  AND lifecycle_rev = sqlc.arg(expected_rev)
  AND row_version = sqlc.arg(expected_version)
  AND deleted_at IS NULL
RETURNING *;

-- name: GetSubscriptionByID :one
SELECT * FROM billing.subscriptions WHERE subscriptions.merchant_id = sqlc.arg(merchant_id)::uuid AND id = $1
  AND deleted_at IS NULL;

-- name: GetSubscriptionByIDForUpdate :one
-- Lifecycle read-modify-writes hold this lock through their transaction.
-- NO KEY: no write changes a subscription's key, so a row referencing it
-- (its MRR lines, access, payments) is inserted without waiting on the lock;
-- every subscription lock is taken so.
SELECT * FROM billing.subscriptions WHERE subscriptions.merchant_id = sqlc.arg(merchant_id)::uuid AND id = $1
  AND deleted_at IS NULL
FOR NO KEY UPDATE;

-- name: ListSubscriptionsByIDs :many
SELECT * FROM billing.subscriptions WHERE subscriptions.merchant_id = sqlc.arg(merchant_id)::uuid AND id = ANY(sqlc.arg(ids)::uuid[])
  AND deleted_at IS NULL
ORDER BY created_at DESC, id DESC;

-- name: GetLatestSubscriptionByCustomer :one
SELECT * FROM billing.subscriptions sub
WHERE sub.merchant_id = sqlc.arg(merchant_id)::uuid AND sub.customer_id = $1
  AND sub.deleted_at IS NULL
ORDER BY sub.created_at DESC
LIMIT 1;

-- name: GetLifecycleSubscriptionByCustomerAndProduct :one
-- NULLS FIRST prioritizes indefinite subscriptions.
SELECT * FROM billing.subscriptions sub
WHERE sub.merchant_id = sqlc.arg(merchant_id)::uuid AND sub.customer_id = $1
  AND sub.product_id = $2
  AND sub.status IN ('active', 'pending', 'past_due', 'awaiting_method')
  AND sub.deleted_at IS NULL
ORDER BY sub.current_period_ends_at DESC NULLS FIRST
LIMIT 1;

-- name: GetActiveSubscriptionByCustomerAt :one
SELECT * FROM billing.subscriptions sub
WHERE sub.merchant_id = sqlc.arg(merchant_id)::uuid AND sub.customer_id = $1
  AND sub.status = 'active'
  AND (sub.current_period_ends_at IS NULL OR sub.current_period_ends_at > sqlc.arg(now)::timestamptz)
  AND sub.deleted_at IS NULL
ORDER BY sub.created_at DESC
LIMIT 1;

-- name: GetSubscriptionByPSPSubID :one
SELECT * FROM billing.subscriptions sub
WHERE sub.merchant_id = sqlc.arg(merchant_id)::uuid AND sub.psp_id = sqlc.arg(psp_id)::uuid
  AND sub.rail = sqlc.arg(rail)::text
  AND sub.rail_subscription_key = billing.rail_subscription_key(sqlc.arg(rail)::text, sqlc.arg(rail_subscription_id)::text)
  AND sub.deleted_at IS NULL
LIMIT 1;

-- name: GetSubscriptionByPSPSubIDForUpdate :one
-- Row-locked variant for webhook apply read-modify-writes: locked across
-- the read so a concurrent full-row UpdateAt can't clobber it.
SELECT * FROM billing.subscriptions sub
WHERE sub.merchant_id = sqlc.arg(merchant_id)::uuid AND sub.psp_id = sqlc.arg(psp_id)::uuid
  AND sub.rail = sqlc.arg(rail)::text
  AND sub.rail_subscription_key = billing.rail_subscription_key(sqlc.arg(rail)::text, sqlc.arg(rail_subscription_id)::text)
  AND sub.deleted_at IS NULL
LIMIT 1
FOR NO KEY UPDATE;

-- name: ListSubscriptionsByPSPSubIDs :many
-- GetSubscriptionByPSPSubID for many provider ids, each row with the id it
-- was asked by.
SELECT r.psp_id::uuid AS asked_psp_id, r.rail::text AS asked_rail, r.ref::text AS asked_ref, sqlc.embed(sub)
FROM unnest(sqlc.arg(psp_ids)::uuid[], sqlc.arg(rails)::text[], sqlc.arg(refs)::text[]) AS r(psp_id, rail, ref)
JOIN billing.subscriptions sub ON sub.merchant_id = sqlc.arg(merchant_id)::uuid AND sub.psp_id = r.psp_id AND sub.rail = r.rail
    AND sub.rail_subscription_key = billing.rail_subscription_key(r.rail, r.ref) AND sub.deleted_at IS NULL;

-- name: ListRespelledSubscriptions :many
-- The rows naming these provider ids by identity but spelled otherwise: ref
-- as given, spelled as stored.
SELECT r.ref::text AS ref, s.rail_subscription_id::text AS spelled
FROM unnest(sqlc.arg(psp_ids)::uuid[], sqlc.arg(rails)::text[], sqlc.arg(refs)::text[]) AS r(psp_id, rail, ref)
JOIN billing.subscriptions s ON s.merchant_id = sqlc.arg(merchant_id)::uuid AND s.psp_id = r.psp_id AND s.rail = r.rail
    AND s.rail_subscription_key = billing.rail_subscription_key(r.rail, r.ref) AND s.deleted_at IS NULL
WHERE s.rail_subscription_id <> r.ref;

-- name: RespellSubscription :many
-- The provider's spelling of the row's provider id wins: a webhook naming it
-- by identity rewrites it. No row: already so spelled.
UPDATE billing.subscriptions SET rail_subscription_id = sqlc.arg(rail_subscription_id)::text
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid AND deleted_at IS NULL
  AND rail_subscription_key = billing.rail_subscription_key(rail, sqlc.arg(rail_subscription_id)::text)
  AND rail_subscription_id <> sqlc.arg(rail_subscription_id)::text
RETURNING *;

-- name: GetSubscriptionByGatewayOrder :one
SELECT * FROM billing.subscriptions sub
WHERE sub.merchant_id = sqlc.arg(merchant_id)::uuid AND sub.psp_id = sqlc.arg(psp_id)::uuid
  AND sub.rail = sqlc.arg(rail)::text
  AND sub.gateway_response ->> 'order_id' = sqlc.arg(order_id)::text
  AND sub.deleted_at IS NULL
LIMIT 1;

-- name: ListActiveSubscriptionsByCustomer :many
SELECT * FROM billing.subscriptions sub
WHERE sub.merchant_id = sqlc.arg(merchant_id)::uuid
  AND sub.customer_id = sqlc.arg(customer_id)::uuid
  AND sub.status = 'active'
  AND sub.deleted_at IS NULL
ORDER BY sub.created_at DESC;

-- name: ListStripeSubscriptionIDsByRef :many
-- The live subscriptions a Stripe subscription id names on one PSP.
SELECT id FROM billing.subscriptions
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND rail = 'stripe' AND psp_id = sqlc.arg(psp_id)::uuid
  AND rail_subscription_key = billing.rail_subscription_key('stripe', sqlc.arg(rail_subscription_id)::text)
  AND deleted_at IS NULL;

-- name: SetStripeSubscriptionPaymentMethod :many
-- Stripe provider truth owns the payment-method selection for Stripe-managed
-- subscriptions. The exact PSP predicate prevents one account's webhook from
-- relinking a sibling account's subscription.
UPDATE billing.subscriptions SET
    payment_method_id = sqlc.narg(payment_method_id)::uuid,
    row_version = row_version + 1,
    updated_at = now()
WHERE subscriptions.merchant_id = sqlc.arg(merchant_id)::uuid AND id = ANY(sqlc.arg(ids)::uuid[]) AND rail = 'stripe'
  AND psp_id = sqlc.arg(psp_id)::uuid
  AND rail_subscription_key = billing.rail_subscription_key('stripe', sqlc.arg(rail_subscription_id)::text)
  AND deleted_at IS NULL
  AND payment_method_id IS DISTINCT FROM sqlc.narg(payment_method_id)::uuid
RETURNING *;

-- name: ListStripeSubscriptionIDsOnPaymentMethod :many
-- The live Stripe subscriptions on one PSP that select a card.
SELECT id FROM billing.subscriptions
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND rail = 'stripe'
  AND psp_id = sqlc.arg(psp_id)::uuid AND payment_method_id = sqlc.arg(payment_method_id)::uuid
  AND deleted_at IS NULL;

-- name: ClearStripePaymentMethodSubscriptions :many
-- A detached card leaves the Stripe subscriptions that selected it.
UPDATE billing.subscriptions SET payment_method_id = NULL, row_version = row_version + 1, updated_at = now()
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = ANY(sqlc.arg(ids)::uuid[]) AND rail = 'stripe'
  AND psp_id = sqlc.arg(psp_id)::uuid AND payment_method_id = sqlc.arg(payment_method_id)::uuid
  AND deleted_at IS NULL
RETURNING *;

-- name: CountSubscriptionsByCustomer :one
SELECT count(*) FROM billing.subscriptions sub
WHERE sub.merchant_id = sqlc.arg(merchant_id)::uuid AND sub.customer_id = $1
  AND sub.deleted_at IS NULL;

-- name: ListSubscriptionsByCustomerPaged :many
SELECT * FROM billing.subscriptions sub
WHERE sub.merchant_id = sqlc.arg(merchant_id)::uuid AND sub.customer_id = $1
  AND sub.deleted_at IS NULL
ORDER BY sub.created_at DESC
LIMIT sqlc.arg(page_limit)::int OFFSET sqlc.arg(page_offset)::int;

-- One page of a subscription list, newest first; after_at/after_id is the
-- last row of the previous page.
-- name: ListSubscriptionsPage :many
SELECT * FROM billing.subscriptions sub
WHERE sub.merchant_id = sqlc.arg(merchant_id)::uuid AND (sqlc.narg(customer_id)::uuid IS NULL OR sub.customer_id = sqlc.narg(customer_id)::uuid)
  AND (sqlc.narg(status)::text IS NULL OR sub.status::text = sqlc.narg(status)::text)
  AND (sqlc.narg(price_id)::uuid IS NULL OR sub.price_id = sqlc.narg(price_id)::uuid)
  AND (sqlc.narg(rail)::text IS NULL OR sub.rail = sqlc.narg(rail)::text)
  AND (sqlc.narg(created_after)::timestamptz IS NULL OR sub.created_at >= sqlc.narg(created_after)::timestamptz)
  AND (sqlc.narg(created_before)::timestamptz IS NULL OR sub.created_at <= sqlc.narg(created_before)::timestamptz)
  AND (sqlc.narg(canceled_after)::timestamptz IS NULL OR sub.canceled_at >= sqlc.narg(canceled_after)::timestamptz)
  AND (sqlc.narg(canceled_before)::timestamptz IS NULL OR sub.canceled_at <= sqlc.narg(canceled_before)::timestamptz)
  AND (sqlc.narg(expires_before)::timestamptz IS NULL OR sub.current_period_ends_at <= sqlc.narg(expires_before)::timestamptz)
  AND (NOT sqlc.arg(dunning)::boolean OR sub.status IN ('past_due', 'awaiting_method'))
  AND (sqlc.narg(product_id)::uuid IS NULL OR sub.product_id = sqlc.narg(product_id)::uuid)
  AND (sqlc.narg(started_after)::timestamptz IS NULL OR sub.started_at >= sqlc.narg(started_after)::timestamptz)
  AND (sqlc.narg(started_before)::timestamptz IS NULL OR sub.started_at <= sqlc.narg(started_before)::timestamptz)
  AND (sqlc.narg(ends_after)::timestamptz IS NULL OR sub.current_period_ends_at > sqlc.narg(ends_after)::timestamptz)
  AND (sqlc.narg(ended_by)::timestamptz IS NULL OR sub.current_period_ends_at IS NULL OR sub.current_period_ends_at <= sqlc.narg(ended_by)::timestamptz)
  AND (sqlc.narg(after_at)::timestamptz IS NULL OR (sub.created_at, sub.id) < (sqlc.narg(after_at)::timestamptz, sqlc.narg(after_id)::uuid))
  AND sub.deleted_at IS NULL
ORDER BY sub.created_at DESC, sub.id DESC
LIMIT sqlc.arg(row_limit)::int;

-- name: ListSubscriptionsPageByPeriodEnd :many
-- The subscriptions with a current period, the soonest end first.
SELECT * FROM billing.subscriptions sub
WHERE sub.merchant_id = sqlc.arg(merchant_id)::uuid AND (sqlc.narg(customer_id)::uuid IS NULL OR sub.customer_id = sqlc.narg(customer_id)::uuid)
  AND (sqlc.narg(status)::text IS NULL OR sub.status::text = sqlc.narg(status)::text)
  AND (sqlc.narg(price_id)::uuid IS NULL OR sub.price_id = sqlc.narg(price_id)::uuid)
  AND (sqlc.narg(rail)::text IS NULL OR sub.rail = sqlc.narg(rail)::text)
  AND (sqlc.narg(created_after)::timestamptz IS NULL OR sub.created_at >= sqlc.narg(created_after)::timestamptz)
  AND (sqlc.narg(created_before)::timestamptz IS NULL OR sub.created_at <= sqlc.narg(created_before)::timestamptz)
  AND (sqlc.narg(canceled_after)::timestamptz IS NULL OR sub.canceled_at >= sqlc.narg(canceled_after)::timestamptz)
  AND (sqlc.narg(canceled_before)::timestamptz IS NULL OR sub.canceled_at <= sqlc.narg(canceled_before)::timestamptz)
  AND (sqlc.narg(expires_before)::timestamptz IS NULL OR sub.current_period_ends_at <= sqlc.narg(expires_before)::timestamptz)
  AND (NOT sqlc.arg(dunning)::boolean OR sub.status IN ('past_due', 'awaiting_method'))
  AND (sqlc.narg(product_id)::uuid IS NULL OR sub.product_id = sqlc.narg(product_id)::uuid)
  AND (sqlc.narg(started_after)::timestamptz IS NULL OR sub.started_at >= sqlc.narg(started_after)::timestamptz)
  AND (sqlc.narg(started_before)::timestamptz IS NULL OR sub.started_at <= sqlc.narg(started_before)::timestamptz)
  AND (sqlc.narg(ends_after)::timestamptz IS NULL OR sub.current_period_ends_at > sqlc.narg(ends_after)::timestamptz)
  AND (sqlc.narg(ended_by)::timestamptz IS NULL OR sub.current_period_ends_at IS NULL OR sub.current_period_ends_at <= sqlc.narg(ended_by)::timestamptz)
  AND sub.current_period_ends_at IS NOT NULL
  AND (sqlc.narg(after_at)::timestamptz IS NULL OR (sub.current_period_ends_at, sub.id) > (sqlc.narg(after_at)::timestamptz, sqlc.narg(after_id)::uuid))
  AND sub.deleted_at IS NULL
ORDER BY sub.current_period_ends_at, sub.id
LIMIT sqlc.arg(row_limit)::int;

-- name: ListSubscriptionsPageByCanceledAt :many
-- The canceled subscriptions, the latest cancellation first.
SELECT * FROM billing.subscriptions sub
WHERE sub.merchant_id = sqlc.arg(merchant_id)::uuid AND (sqlc.narg(customer_id)::uuid IS NULL OR sub.customer_id = sqlc.narg(customer_id)::uuid)
  AND (sqlc.narg(status)::text IS NULL OR sub.status::text = sqlc.narg(status)::text)
  AND (sqlc.narg(price_id)::uuid IS NULL OR sub.price_id = sqlc.narg(price_id)::uuid)
  AND (sqlc.narg(rail)::text IS NULL OR sub.rail = sqlc.narg(rail)::text)
  AND (sqlc.narg(created_after)::timestamptz IS NULL OR sub.created_at >= sqlc.narg(created_after)::timestamptz)
  AND (sqlc.narg(created_before)::timestamptz IS NULL OR sub.created_at <= sqlc.narg(created_before)::timestamptz)
  AND (sqlc.narg(canceled_after)::timestamptz IS NULL OR sub.canceled_at >= sqlc.narg(canceled_after)::timestamptz)
  AND (sqlc.narg(canceled_before)::timestamptz IS NULL OR sub.canceled_at <= sqlc.narg(canceled_before)::timestamptz)
  AND (sqlc.narg(expires_before)::timestamptz IS NULL OR sub.current_period_ends_at <= sqlc.narg(expires_before)::timestamptz)
  AND (NOT sqlc.arg(dunning)::boolean OR sub.status IN ('past_due', 'awaiting_method'))
  AND (sqlc.narg(product_id)::uuid IS NULL OR sub.product_id = sqlc.narg(product_id)::uuid)
  AND (sqlc.narg(started_after)::timestamptz IS NULL OR sub.started_at >= sqlc.narg(started_after)::timestamptz)
  AND (sqlc.narg(started_before)::timestamptz IS NULL OR sub.started_at <= sqlc.narg(started_before)::timestamptz)
  AND (sqlc.narg(ends_after)::timestamptz IS NULL OR sub.current_period_ends_at > sqlc.narg(ends_after)::timestamptz)
  AND (sqlc.narg(ended_by)::timestamptz IS NULL OR sub.current_period_ends_at IS NULL OR sub.current_period_ends_at <= sqlc.narg(ended_by)::timestamptz)
  AND sub.canceled_at IS NOT NULL
  AND (sqlc.narg(after_at)::timestamptz IS NULL OR (sub.canceled_at, sub.id) < (sqlc.narg(after_at)::timestamptz, sqlc.narg(after_id)::uuid))
  AND sub.deleted_at IS NULL
ORDER BY sub.canceled_at DESC, sub.id DESC
LIMIT sqlc.arg(row_limit)::int;

-- name: ListSubscriptionsPageByStart :many
-- The latest start first: one no read has dated sorts at when OpenRails
-- recorded it.
SELECT * FROM billing.subscriptions sub
WHERE sub.merchant_id = sqlc.arg(merchant_id)::uuid AND (sqlc.narg(customer_id)::uuid IS NULL OR sub.customer_id = sqlc.narg(customer_id)::uuid)
  AND (sqlc.narg(status)::text IS NULL OR sub.status::text = sqlc.narg(status)::text)
  AND (sqlc.narg(price_id)::uuid IS NULL OR sub.price_id = sqlc.narg(price_id)::uuid)
  AND (sqlc.narg(rail)::text IS NULL OR sub.rail = sqlc.narg(rail)::text)
  AND (sqlc.narg(created_after)::timestamptz IS NULL OR sub.created_at >= sqlc.narg(created_after)::timestamptz)
  AND (sqlc.narg(created_before)::timestamptz IS NULL OR sub.created_at <= sqlc.narg(created_before)::timestamptz)
  AND (sqlc.narg(canceled_after)::timestamptz IS NULL OR sub.canceled_at >= sqlc.narg(canceled_after)::timestamptz)
  AND (sqlc.narg(canceled_before)::timestamptz IS NULL OR sub.canceled_at <= sqlc.narg(canceled_before)::timestamptz)
  AND (sqlc.narg(expires_before)::timestamptz IS NULL OR sub.current_period_ends_at <= sqlc.narg(expires_before)::timestamptz)
  AND (NOT sqlc.arg(dunning)::boolean OR sub.status IN ('past_due', 'awaiting_method'))
  AND (sqlc.narg(product_id)::uuid IS NULL OR sub.product_id = sqlc.narg(product_id)::uuid)
  AND (sqlc.narg(started_after)::timestamptz IS NULL OR sub.started_at >= sqlc.narg(started_after)::timestamptz)
  AND (sqlc.narg(started_before)::timestamptz IS NULL OR sub.started_at <= sqlc.narg(started_before)::timestamptz)
  AND (sqlc.narg(ends_after)::timestamptz IS NULL OR sub.current_period_ends_at > sqlc.narg(ends_after)::timestamptz)
  AND (sqlc.narg(ended_by)::timestamptz IS NULL OR sub.current_period_ends_at IS NULL OR sub.current_period_ends_at <= sqlc.narg(ended_by)::timestamptz)
  AND (sqlc.narg(after_at)::timestamptz IS NULL OR (COALESCE(sub.started_at, sub.created_at), sub.id) < (sqlc.narg(after_at)::timestamptz, sqlc.narg(after_id)::uuid))
  AND sub.deleted_at IS NULL
ORDER BY COALESCE(sub.started_at, sub.created_at) DESC, sub.id DESC
LIMIT sqlc.arg(row_limit)::int;

-- The subscriptions whose MRR is scheduled to change by scheduled_change_before:
-- a cancellation at period end ending by then (subscription_mrr's index of
-- ends) or a scheduled change a renewal bills by then. The same filters and
-- orders as above.
-- name: ListScheduledSubscriptionsPage :many
SELECT sub.* FROM billing.subscriptions sub
WHERE sub.id IN (SELECT m.subscription_id FROM billing.subscription_mrr m
                 WHERE m.merchant_id = sqlc.arg(merchant_id)::uuid AND m.mrr > 0
                   AND m.ends_at > sqlc.arg(at)::timestamptz AND m.ends_at <= sqlc.arg(scheduled_change_before)::timestamptz
                 UNION ALL
                 SELECT c.subscription_id FROM billing.scheduled_changes c
                 JOIN billing.subscription_mrr m ON m.merchant_id = c.merchant_id AND m.subscription_id = c.subscription_id
                 JOIN billing.subscriptions s ON s.merchant_id = c.merchant_id AND s.id = c.subscription_id
                 JOIN billing.prices p ON p.merchant_id = c.merchant_id AND p.id = c.price_id
                 WHERE c.merchant_id = sqlc.arg(merchant_id)::uuid AND c.status = 'scheduled' AND m.mrr > 0 AND m.ends_at IS NULL AND p.currency = m.currency
                   AND least(c.unit_mrr::numeric * greatest(COALESCE(c.quantity, s.quantity), 1), 1000000000000000) <> m.mrr
                   AND greatest(s.current_period_ends_at, c.effective_at) <= sqlc.arg(scheduled_change_before)::timestamptz
                 UNION ALL
                 -- A live price migration's pending moves (price_migrations.sql).
                 SELECT s.id FROM billing.price_migrations g
                 JOIN billing.prices sp ON sp.merchant_id = g.merchant_id
                   AND (sp.id = g.from_price_id OR (sp.product_id = g.from_product_id AND sp.key = g.from_price_key AND sp.id <> g.to_price_id AND sp.created_at <= g.created_at))
                 JOIN billing.prices tp ON tp.merchant_id = g.merchant_id AND tp.id = g.to_price_id
                 JOIN billing.subscriptions s ON s.merchant_id = sp.merchant_id AND s.price_id = sp.id AND s.created_at <= g.created_at
                   AND s.status IN ('active', 'past_due', 'awaiting_method') AND s.deleted_at IS NULL AND s.rail NOT IN ('ccbill', 'solana')
                 JOIN billing.subscription_mrr m ON m.merchant_id = s.merchant_id AND m.subscription_id = s.id
                 WHERE g.merchant_id = sqlc.arg(merchant_id)::uuid AND g.canceled_at IS NULL AND m.mrr > 0 AND m.ends_at IS NULL AND tp.currency = m.currency AND NOT tp.archived
                   AND NOT (s.collection_policy = 'engine' AND (sp.billing_interval_months IS NOT NULL OR tp.billing_interval_months IS NOT NULL))
                   AND NOT EXISTS (SELECT 1 FROM billing.scheduled_changes c WHERE c.merchant_id = s.merchant_id AND c.subscription_id = s.id AND c.status = 'scheduled')
                   AND NOT EXISTS (SELECT 1 FROM billing.provider_intents i WHERE i.merchant_id = s.merchant_id
                     AND i.idempotency_key = 'price_migration_push:' || g.id::text || ':' || s.id::text AND i.status IN ('failed_terminal', 'superseded', 'expired'))
                   AND least(g.unit_mrr::numeric * CASE WHEN tp.quantity IS NULL THEN 1 ELSE greatest(COALESCE(s.quantity, (tp.quantity->>'min')::integer), 1) END, 1000000000000000) <> m.mrr
                   AND greatest(s.current_period_ends_at, g.effective_at, g.notice_ends_at) <= sqlc.arg(scheduled_change_before)::timestamptz)
  AND sub.merchant_id = sqlc.arg(merchant_id)::uuid AND (sqlc.narg(customer_id)::uuid IS NULL OR sub.customer_id = sqlc.narg(customer_id)::uuid)
  AND (sqlc.narg(status)::text IS NULL OR sub.status::text = sqlc.narg(status)::text)
  AND (sqlc.narg(price_id)::uuid IS NULL OR sub.price_id = sqlc.narg(price_id)::uuid)
  AND (sqlc.narg(rail)::text IS NULL OR sub.rail = sqlc.narg(rail)::text)
  AND (sqlc.narg(created_after)::timestamptz IS NULL OR sub.created_at >= sqlc.narg(created_after)::timestamptz)
  AND (sqlc.narg(created_before)::timestamptz IS NULL OR sub.created_at <= sqlc.narg(created_before)::timestamptz)
  AND (sqlc.narg(canceled_after)::timestamptz IS NULL OR sub.canceled_at >= sqlc.narg(canceled_after)::timestamptz)
  AND (sqlc.narg(canceled_before)::timestamptz IS NULL OR sub.canceled_at <= sqlc.narg(canceled_before)::timestamptz)
  AND (sqlc.narg(expires_before)::timestamptz IS NULL OR sub.current_period_ends_at <= sqlc.narg(expires_before)::timestamptz)
  AND (NOT sqlc.arg(dunning)::boolean OR sub.status IN ('past_due', 'awaiting_method'))
  AND (sqlc.narg(product_id)::uuid IS NULL OR sub.product_id = sqlc.narg(product_id)::uuid)
  AND (sqlc.narg(started_after)::timestamptz IS NULL OR sub.started_at >= sqlc.narg(started_after)::timestamptz)
  AND (sqlc.narg(started_before)::timestamptz IS NULL OR sub.started_at <= sqlc.narg(started_before)::timestamptz)
  AND (sqlc.narg(ends_after)::timestamptz IS NULL OR sub.current_period_ends_at > sqlc.narg(ends_after)::timestamptz)
  AND (sqlc.narg(ended_by)::timestamptz IS NULL OR sub.current_period_ends_at IS NULL OR sub.current_period_ends_at <= sqlc.narg(ended_by)::timestamptz)
  AND (sqlc.narg(after_at)::timestamptz IS NULL OR (sub.created_at, sub.id) < (sqlc.narg(after_at)::timestamptz, sqlc.narg(after_id)::uuid))
  AND sub.deleted_at IS NULL
ORDER BY sub.created_at DESC, sub.id DESC
LIMIT sqlc.arg(row_limit)::int;

-- name: ListScheduledSubscriptionsPageByPeriodEnd :many
-- The subscriptions with a current period, the soonest end first.
SELECT sub.* FROM billing.subscriptions sub
WHERE sub.id IN (SELECT m.subscription_id FROM billing.subscription_mrr m
                 WHERE m.merchant_id = sqlc.arg(merchant_id)::uuid AND m.mrr > 0
                   AND m.ends_at > sqlc.arg(at)::timestamptz AND m.ends_at <= sqlc.arg(scheduled_change_before)::timestamptz
                 UNION ALL
                 SELECT c.subscription_id FROM billing.scheduled_changes c
                 JOIN billing.subscription_mrr m ON m.merchant_id = c.merchant_id AND m.subscription_id = c.subscription_id
                 JOIN billing.subscriptions s ON s.merchant_id = c.merchant_id AND s.id = c.subscription_id
                 JOIN billing.prices p ON p.merchant_id = c.merchant_id AND p.id = c.price_id
                 WHERE c.merchant_id = sqlc.arg(merchant_id)::uuid AND c.status = 'scheduled' AND m.mrr > 0 AND m.ends_at IS NULL AND p.currency = m.currency
                   AND least(c.unit_mrr::numeric * greatest(COALESCE(c.quantity, s.quantity), 1), 1000000000000000) <> m.mrr
                   AND greatest(s.current_period_ends_at, c.effective_at) <= sqlc.arg(scheduled_change_before)::timestamptz
                 UNION ALL
                 -- A live price migration's pending moves (price_migrations.sql).
                 SELECT s.id FROM billing.price_migrations g
                 JOIN billing.prices sp ON sp.merchant_id = g.merchant_id
                   AND (sp.id = g.from_price_id OR (sp.product_id = g.from_product_id AND sp.key = g.from_price_key AND sp.id <> g.to_price_id AND sp.created_at <= g.created_at))
                 JOIN billing.prices tp ON tp.merchant_id = g.merchant_id AND tp.id = g.to_price_id
                 JOIN billing.subscriptions s ON s.merchant_id = sp.merchant_id AND s.price_id = sp.id AND s.created_at <= g.created_at
                   AND s.status IN ('active', 'past_due', 'awaiting_method') AND s.deleted_at IS NULL AND s.rail NOT IN ('ccbill', 'solana')
                 JOIN billing.subscription_mrr m ON m.merchant_id = s.merchant_id AND m.subscription_id = s.id
                 WHERE g.merchant_id = sqlc.arg(merchant_id)::uuid AND g.canceled_at IS NULL AND m.mrr > 0 AND m.ends_at IS NULL AND tp.currency = m.currency AND NOT tp.archived
                   AND NOT (s.collection_policy = 'engine' AND (sp.billing_interval_months IS NOT NULL OR tp.billing_interval_months IS NOT NULL))
                   AND NOT EXISTS (SELECT 1 FROM billing.scheduled_changes c WHERE c.merchant_id = s.merchant_id AND c.subscription_id = s.id AND c.status = 'scheduled')
                   AND NOT EXISTS (SELECT 1 FROM billing.provider_intents i WHERE i.merchant_id = s.merchant_id
                     AND i.idempotency_key = 'price_migration_push:' || g.id::text || ':' || s.id::text AND i.status IN ('failed_terminal', 'superseded', 'expired'))
                   AND least(g.unit_mrr::numeric * CASE WHEN tp.quantity IS NULL THEN 1 ELSE greatest(COALESCE(s.quantity, (tp.quantity->>'min')::integer), 1) END, 1000000000000000) <> m.mrr
                   AND greatest(s.current_period_ends_at, g.effective_at, g.notice_ends_at) <= sqlc.arg(scheduled_change_before)::timestamptz)
  AND sub.merchant_id = sqlc.arg(merchant_id)::uuid AND (sqlc.narg(customer_id)::uuid IS NULL OR sub.customer_id = sqlc.narg(customer_id)::uuid)
  AND (sqlc.narg(status)::text IS NULL OR sub.status::text = sqlc.narg(status)::text)
  AND (sqlc.narg(price_id)::uuid IS NULL OR sub.price_id = sqlc.narg(price_id)::uuid)
  AND (sqlc.narg(rail)::text IS NULL OR sub.rail = sqlc.narg(rail)::text)
  AND (sqlc.narg(created_after)::timestamptz IS NULL OR sub.created_at >= sqlc.narg(created_after)::timestamptz)
  AND (sqlc.narg(created_before)::timestamptz IS NULL OR sub.created_at <= sqlc.narg(created_before)::timestamptz)
  AND (sqlc.narg(canceled_after)::timestamptz IS NULL OR sub.canceled_at >= sqlc.narg(canceled_after)::timestamptz)
  AND (sqlc.narg(canceled_before)::timestamptz IS NULL OR sub.canceled_at <= sqlc.narg(canceled_before)::timestamptz)
  AND (sqlc.narg(expires_before)::timestamptz IS NULL OR sub.current_period_ends_at <= sqlc.narg(expires_before)::timestamptz)
  AND (NOT sqlc.arg(dunning)::boolean OR sub.status IN ('past_due', 'awaiting_method'))
  AND (sqlc.narg(product_id)::uuid IS NULL OR sub.product_id = sqlc.narg(product_id)::uuid)
  AND (sqlc.narg(started_after)::timestamptz IS NULL OR sub.started_at >= sqlc.narg(started_after)::timestamptz)
  AND (sqlc.narg(started_before)::timestamptz IS NULL OR sub.started_at <= sqlc.narg(started_before)::timestamptz)
  AND (sqlc.narg(ends_after)::timestamptz IS NULL OR sub.current_period_ends_at > sqlc.narg(ends_after)::timestamptz)
  AND (sqlc.narg(ended_by)::timestamptz IS NULL OR sub.current_period_ends_at IS NULL OR sub.current_period_ends_at <= sqlc.narg(ended_by)::timestamptz)
  AND sub.current_period_ends_at IS NOT NULL
  AND (sqlc.narg(after_at)::timestamptz IS NULL OR (sub.current_period_ends_at, sub.id) > (sqlc.narg(after_at)::timestamptz, sqlc.narg(after_id)::uuid))
  AND sub.deleted_at IS NULL
ORDER BY sub.current_period_ends_at, sub.id
LIMIT sqlc.arg(row_limit)::int;

-- name: ListScheduledSubscriptionsPageByCanceledAt :many
-- The canceled subscriptions, the latest cancellation first.
SELECT sub.* FROM billing.subscriptions sub
WHERE sub.id IN (SELECT m.subscription_id FROM billing.subscription_mrr m
                 WHERE m.merchant_id = sqlc.arg(merchant_id)::uuid AND m.mrr > 0
                   AND m.ends_at > sqlc.arg(at)::timestamptz AND m.ends_at <= sqlc.arg(scheduled_change_before)::timestamptz
                 UNION ALL
                 SELECT c.subscription_id FROM billing.scheduled_changes c
                 JOIN billing.subscription_mrr m ON m.merchant_id = c.merchant_id AND m.subscription_id = c.subscription_id
                 JOIN billing.subscriptions s ON s.merchant_id = c.merchant_id AND s.id = c.subscription_id
                 JOIN billing.prices p ON p.merchant_id = c.merchant_id AND p.id = c.price_id
                 WHERE c.merchant_id = sqlc.arg(merchant_id)::uuid AND c.status = 'scheduled' AND m.mrr > 0 AND m.ends_at IS NULL AND p.currency = m.currency
                   AND least(c.unit_mrr::numeric * greatest(COALESCE(c.quantity, s.quantity), 1), 1000000000000000) <> m.mrr
                   AND greatest(s.current_period_ends_at, c.effective_at) <= sqlc.arg(scheduled_change_before)::timestamptz
                 UNION ALL
                 -- A live price migration's pending moves (price_migrations.sql).
                 SELECT s.id FROM billing.price_migrations g
                 JOIN billing.prices sp ON sp.merchant_id = g.merchant_id
                   AND (sp.id = g.from_price_id OR (sp.product_id = g.from_product_id AND sp.key = g.from_price_key AND sp.id <> g.to_price_id AND sp.created_at <= g.created_at))
                 JOIN billing.prices tp ON tp.merchant_id = g.merchant_id AND tp.id = g.to_price_id
                 JOIN billing.subscriptions s ON s.merchant_id = sp.merchant_id AND s.price_id = sp.id AND s.created_at <= g.created_at
                   AND s.status IN ('active', 'past_due', 'awaiting_method') AND s.deleted_at IS NULL AND s.rail NOT IN ('ccbill', 'solana')
                 JOIN billing.subscription_mrr m ON m.merchant_id = s.merchant_id AND m.subscription_id = s.id
                 WHERE g.merchant_id = sqlc.arg(merchant_id)::uuid AND g.canceled_at IS NULL AND m.mrr > 0 AND m.ends_at IS NULL AND tp.currency = m.currency AND NOT tp.archived
                   AND NOT (s.collection_policy = 'engine' AND (sp.billing_interval_months IS NOT NULL OR tp.billing_interval_months IS NOT NULL))
                   AND NOT EXISTS (SELECT 1 FROM billing.scheduled_changes c WHERE c.merchant_id = s.merchant_id AND c.subscription_id = s.id AND c.status = 'scheduled')
                   AND NOT EXISTS (SELECT 1 FROM billing.provider_intents i WHERE i.merchant_id = s.merchant_id
                     AND i.idempotency_key = 'price_migration_push:' || g.id::text || ':' || s.id::text AND i.status IN ('failed_terminal', 'superseded', 'expired'))
                   AND least(g.unit_mrr::numeric * CASE WHEN tp.quantity IS NULL THEN 1 ELSE greatest(COALESCE(s.quantity, (tp.quantity->>'min')::integer), 1) END, 1000000000000000) <> m.mrr
                   AND greatest(s.current_period_ends_at, g.effective_at, g.notice_ends_at) <= sqlc.arg(scheduled_change_before)::timestamptz)
  AND sub.merchant_id = sqlc.arg(merchant_id)::uuid AND (sqlc.narg(customer_id)::uuid IS NULL OR sub.customer_id = sqlc.narg(customer_id)::uuid)
  AND (sqlc.narg(status)::text IS NULL OR sub.status::text = sqlc.narg(status)::text)
  AND (sqlc.narg(price_id)::uuid IS NULL OR sub.price_id = sqlc.narg(price_id)::uuid)
  AND (sqlc.narg(rail)::text IS NULL OR sub.rail = sqlc.narg(rail)::text)
  AND (sqlc.narg(created_after)::timestamptz IS NULL OR sub.created_at >= sqlc.narg(created_after)::timestamptz)
  AND (sqlc.narg(created_before)::timestamptz IS NULL OR sub.created_at <= sqlc.narg(created_before)::timestamptz)
  AND (sqlc.narg(canceled_after)::timestamptz IS NULL OR sub.canceled_at >= sqlc.narg(canceled_after)::timestamptz)
  AND (sqlc.narg(canceled_before)::timestamptz IS NULL OR sub.canceled_at <= sqlc.narg(canceled_before)::timestamptz)
  AND (sqlc.narg(expires_before)::timestamptz IS NULL OR sub.current_period_ends_at <= sqlc.narg(expires_before)::timestamptz)
  AND (NOT sqlc.arg(dunning)::boolean OR sub.status IN ('past_due', 'awaiting_method'))
  AND (sqlc.narg(product_id)::uuid IS NULL OR sub.product_id = sqlc.narg(product_id)::uuid)
  AND (sqlc.narg(started_after)::timestamptz IS NULL OR sub.started_at >= sqlc.narg(started_after)::timestamptz)
  AND (sqlc.narg(started_before)::timestamptz IS NULL OR sub.started_at <= sqlc.narg(started_before)::timestamptz)
  AND (sqlc.narg(ends_after)::timestamptz IS NULL OR sub.current_period_ends_at > sqlc.narg(ends_after)::timestamptz)
  AND (sqlc.narg(ended_by)::timestamptz IS NULL OR sub.current_period_ends_at IS NULL OR sub.current_period_ends_at <= sqlc.narg(ended_by)::timestamptz)
  AND sub.canceled_at IS NOT NULL
  AND (sqlc.narg(after_at)::timestamptz IS NULL OR (sub.canceled_at, sub.id) < (sqlc.narg(after_at)::timestamptz, sqlc.narg(after_id)::uuid))
  AND sub.deleted_at IS NULL
ORDER BY sub.canceled_at DESC, sub.id DESC
LIMIT sqlc.arg(row_limit)::int;

-- name: ListScheduledSubscriptionsPageByStart :many
-- The latest start first: one no read has dated sorts at when OpenRails
-- recorded it.
SELECT sub.* FROM billing.subscriptions sub
WHERE sub.id IN (SELECT m.subscription_id FROM billing.subscription_mrr m
                 WHERE m.merchant_id = sqlc.arg(merchant_id)::uuid AND m.mrr > 0
                   AND m.ends_at > sqlc.arg(at)::timestamptz AND m.ends_at <= sqlc.arg(scheduled_change_before)::timestamptz
                 UNION ALL
                 SELECT c.subscription_id FROM billing.scheduled_changes c
                 JOIN billing.subscription_mrr m ON m.merchant_id = c.merchant_id AND m.subscription_id = c.subscription_id
                 JOIN billing.subscriptions s ON s.merchant_id = c.merchant_id AND s.id = c.subscription_id
                 JOIN billing.prices p ON p.merchant_id = c.merchant_id AND p.id = c.price_id
                 WHERE c.merchant_id = sqlc.arg(merchant_id)::uuid AND c.status = 'scheduled' AND m.mrr > 0 AND m.ends_at IS NULL AND p.currency = m.currency
                   AND least(c.unit_mrr::numeric * greatest(COALESCE(c.quantity, s.quantity), 1), 1000000000000000) <> m.mrr
                   AND greatest(s.current_period_ends_at, c.effective_at) <= sqlc.arg(scheduled_change_before)::timestamptz
                 UNION ALL
                 -- A live price migration's pending moves (price_migrations.sql).
                 SELECT s.id FROM billing.price_migrations g
                 JOIN billing.prices sp ON sp.merchant_id = g.merchant_id
                   AND (sp.id = g.from_price_id OR (sp.product_id = g.from_product_id AND sp.key = g.from_price_key AND sp.id <> g.to_price_id AND sp.created_at <= g.created_at))
                 JOIN billing.prices tp ON tp.merchant_id = g.merchant_id AND tp.id = g.to_price_id
                 JOIN billing.subscriptions s ON s.merchant_id = sp.merchant_id AND s.price_id = sp.id AND s.created_at <= g.created_at
                   AND s.status IN ('active', 'past_due', 'awaiting_method') AND s.deleted_at IS NULL AND s.rail NOT IN ('ccbill', 'solana')
                 JOIN billing.subscription_mrr m ON m.merchant_id = s.merchant_id AND m.subscription_id = s.id
                 WHERE g.merchant_id = sqlc.arg(merchant_id)::uuid AND g.canceled_at IS NULL AND m.mrr > 0 AND m.ends_at IS NULL AND tp.currency = m.currency AND NOT tp.archived
                   AND NOT (s.collection_policy = 'engine' AND (sp.billing_interval_months IS NOT NULL OR tp.billing_interval_months IS NOT NULL))
                   AND NOT EXISTS (SELECT 1 FROM billing.scheduled_changes c WHERE c.merchant_id = s.merchant_id AND c.subscription_id = s.id AND c.status = 'scheduled')
                   AND NOT EXISTS (SELECT 1 FROM billing.provider_intents i WHERE i.merchant_id = s.merchant_id
                     AND i.idempotency_key = 'price_migration_push:' || g.id::text || ':' || s.id::text AND i.status IN ('failed_terminal', 'superseded', 'expired'))
                   AND least(g.unit_mrr::numeric * CASE WHEN tp.quantity IS NULL THEN 1 ELSE greatest(COALESCE(s.quantity, (tp.quantity->>'min')::integer), 1) END, 1000000000000000) <> m.mrr
                   AND greatest(s.current_period_ends_at, g.effective_at, g.notice_ends_at) <= sqlc.arg(scheduled_change_before)::timestamptz)
  AND sub.merchant_id = sqlc.arg(merchant_id)::uuid AND (sqlc.narg(customer_id)::uuid IS NULL OR sub.customer_id = sqlc.narg(customer_id)::uuid)
  AND (sqlc.narg(status)::text IS NULL OR sub.status::text = sqlc.narg(status)::text)
  AND (sqlc.narg(price_id)::uuid IS NULL OR sub.price_id = sqlc.narg(price_id)::uuid)
  AND (sqlc.narg(rail)::text IS NULL OR sub.rail = sqlc.narg(rail)::text)
  AND (sqlc.narg(created_after)::timestamptz IS NULL OR sub.created_at >= sqlc.narg(created_after)::timestamptz)
  AND (sqlc.narg(created_before)::timestamptz IS NULL OR sub.created_at <= sqlc.narg(created_before)::timestamptz)
  AND (sqlc.narg(canceled_after)::timestamptz IS NULL OR sub.canceled_at >= sqlc.narg(canceled_after)::timestamptz)
  AND (sqlc.narg(canceled_before)::timestamptz IS NULL OR sub.canceled_at <= sqlc.narg(canceled_before)::timestamptz)
  AND (sqlc.narg(expires_before)::timestamptz IS NULL OR sub.current_period_ends_at <= sqlc.narg(expires_before)::timestamptz)
  AND (NOT sqlc.arg(dunning)::boolean OR sub.status IN ('past_due', 'awaiting_method'))
  AND (sqlc.narg(product_id)::uuid IS NULL OR sub.product_id = sqlc.narg(product_id)::uuid)
  AND (sqlc.narg(started_after)::timestamptz IS NULL OR sub.started_at >= sqlc.narg(started_after)::timestamptz)
  AND (sqlc.narg(started_before)::timestamptz IS NULL OR sub.started_at <= sqlc.narg(started_before)::timestamptz)
  AND (sqlc.narg(ends_after)::timestamptz IS NULL OR sub.current_period_ends_at > sqlc.narg(ends_after)::timestamptz)
  AND (sqlc.narg(ended_by)::timestamptz IS NULL OR sub.current_period_ends_at IS NULL OR sub.current_period_ends_at <= sqlc.narg(ended_by)::timestamptz)
  AND (sqlc.narg(after_at)::timestamptz IS NULL OR (COALESCE(sub.started_at, sub.created_at), sub.id) < (sqlc.narg(after_at)::timestamptz, sqlc.narg(after_id)::uuid))
  AND sub.deleted_at IS NULL
ORDER BY COALESCE(sub.started_at, sub.created_at) DESC, sub.id DESC
LIMIT sqlc.arg(row_limit)::int;

-- The subscriptions whose MRR is at risk at at (for risk_reason, when set), as
-- state says (its status reasons, an expiring card, delinquency: the
-- delinquency module's customers and currencies): the same filters and orders.
-- name: ListAtRiskSubscriptionsPage :many
SELECT sub.* FROM billing.subscriptions sub
WHERE sub.id IN (SELECT m.subscription_id FROM billing.subscription_mrr m
                 JOIN billing.subscriptions s ON s.merchant_id = m.merchant_id AND s.id = m.subscription_id
                 LEFT JOIN billing.money_settings ms ON ms.merchant_id = s.merchant_id AND ms.customer_id = s.customer_id AND ms.currency = m.currency
                     AND s.collection_policy = 'engine' AND s.payment_method_id IS NULL AND s.rail IN ('nmi', 'stripe')
                 LEFT JOIN billing.payment_methods pm ON pm.merchant_id = s.merchant_id
                     AND pm.id = CASE WHEN s.collection_policy IN ('engine', 'nmi_schedule') THEN COALESCE(s.payment_method_id, ms.default_payment_method_id) END
                 LEFT JOIN unnest(sqlc.arg(delinquent_customer_ids)::uuid[], sqlc.arg(delinquent_currencies)::text[]) AS d (customer_id, currency)
                     ON d.customer_id = m.customer_id AND d.currency = m.currency
                 CROSS JOIN LATERAL (SELECT m.risk
                     || CASE WHEN (make_date(pm.card_exp_year, pm.card_exp_month, 1) + interval '1 month') AT TIME ZONE 'UTC' <= s.current_period_ends_at
                             AND NOT (s.status = 'unverified' AND s.collection_policy IN ('nmi_schedule', 'provider')) THEN '{card_expiring}'::text[] ELSE '{}'::text[] END
                     || CASE WHEN d.customer_id IS NOT NULL THEN '{delinquent}'::text[] ELSE '{}'::text[] END AS reasons) r
                 WHERE m.merchant_id = sqlc.arg(merchant_id)::uuid AND m.mrr > 0 AND (m.ends_at IS NULL OR m.ends_at > sqlc.arg(at)::timestamptz)
                   AND s.deleted_at IS NULL AND r.reasons <> '{}'
                   AND (sqlc.narg(risk_reason)::text IS NULL OR sqlc.narg(risk_reason)::text = ANY(r.reasons)))
  AND (sqlc.narg(scheduled_change_before)::timestamptz IS NULL OR sub.id IN (
      SELECT m.subscription_id FROM billing.subscription_mrr m
      WHERE m.merchant_id = sqlc.arg(merchant_id)::uuid AND m.mrr > 0
        AND m.ends_at > sqlc.arg(at)::timestamptz AND m.ends_at <= sqlc.narg(scheduled_change_before)::timestamptz
      UNION ALL
      SELECT c.subscription_id FROM billing.scheduled_changes c
      JOIN billing.subscription_mrr m ON m.merchant_id = c.merchant_id AND m.subscription_id = c.subscription_id
      JOIN billing.subscriptions s ON s.merchant_id = c.merchant_id AND s.id = c.subscription_id
      JOIN billing.prices p ON p.merchant_id = c.merchant_id AND p.id = c.price_id
      WHERE c.merchant_id = sqlc.arg(merchant_id)::uuid AND c.status = 'scheduled' AND m.mrr > 0 AND m.ends_at IS NULL AND p.currency = m.currency
        AND least(c.unit_mrr::numeric * greatest(COALESCE(c.quantity, s.quantity), 1), 1000000000000000) <> m.mrr
        AND greatest(s.current_period_ends_at, c.effective_at) <= sqlc.narg(scheduled_change_before)::timestamptz
      UNION ALL
      -- A live price migration's pending moves (price_migrations.sql).
      SELECT s.id FROM billing.price_migrations g
      JOIN billing.prices sp ON sp.merchant_id = g.merchant_id
        AND (sp.id = g.from_price_id OR (sp.product_id = g.from_product_id AND sp.key = g.from_price_key AND sp.id <> g.to_price_id AND sp.created_at <= g.created_at))
      JOIN billing.prices tp ON tp.merchant_id = g.merchant_id AND tp.id = g.to_price_id
      JOIN billing.subscriptions s ON s.merchant_id = sp.merchant_id AND s.price_id = sp.id AND s.created_at <= g.created_at
        AND s.status IN ('active', 'past_due', 'awaiting_method') AND s.deleted_at IS NULL AND s.rail NOT IN ('ccbill', 'solana')
      JOIN billing.subscription_mrr m ON m.merchant_id = s.merchant_id AND m.subscription_id = s.id
      WHERE g.merchant_id = sqlc.arg(merchant_id)::uuid AND g.canceled_at IS NULL AND m.mrr > 0 AND m.ends_at IS NULL AND tp.currency = m.currency AND NOT tp.archived
        AND NOT (s.collection_policy = 'engine' AND (sp.billing_interval_months IS NOT NULL OR tp.billing_interval_months IS NOT NULL))
        AND NOT EXISTS (SELECT 1 FROM billing.scheduled_changes c WHERE c.merchant_id = s.merchant_id AND c.subscription_id = s.id AND c.status = 'scheduled')
        AND NOT EXISTS (SELECT 1 FROM billing.provider_intents i WHERE i.merchant_id = s.merchant_id
          AND i.idempotency_key = 'price_migration_push:' || g.id::text || ':' || s.id::text AND i.status IN ('failed_terminal', 'superseded', 'expired'))
        AND least(g.unit_mrr::numeric * CASE WHEN tp.quantity IS NULL THEN 1 ELSE greatest(COALESCE(s.quantity, (tp.quantity->>'min')::integer), 1) END, 1000000000000000) <> m.mrr
        AND greatest(s.current_period_ends_at, g.effective_at, g.notice_ends_at) <= sqlc.narg(scheduled_change_before)::timestamptz))
  AND sub.merchant_id = sqlc.arg(merchant_id)::uuid AND (sqlc.narg(customer_id)::uuid IS NULL OR sub.customer_id = sqlc.narg(customer_id)::uuid)
  AND (sqlc.narg(status)::text IS NULL OR sub.status::text = sqlc.narg(status)::text)
  AND (sqlc.narg(price_id)::uuid IS NULL OR sub.price_id = sqlc.narg(price_id)::uuid)
  AND (sqlc.narg(rail)::text IS NULL OR sub.rail = sqlc.narg(rail)::text)
  AND (sqlc.narg(created_after)::timestamptz IS NULL OR sub.created_at >= sqlc.narg(created_after)::timestamptz)
  AND (sqlc.narg(created_before)::timestamptz IS NULL OR sub.created_at <= sqlc.narg(created_before)::timestamptz)
  AND (sqlc.narg(canceled_after)::timestamptz IS NULL OR sub.canceled_at >= sqlc.narg(canceled_after)::timestamptz)
  AND (sqlc.narg(canceled_before)::timestamptz IS NULL OR sub.canceled_at <= sqlc.narg(canceled_before)::timestamptz)
  AND (sqlc.narg(expires_before)::timestamptz IS NULL OR sub.current_period_ends_at <= sqlc.narg(expires_before)::timestamptz)
  AND (NOT sqlc.arg(dunning)::boolean OR sub.status IN ('past_due', 'awaiting_method'))
  AND (sqlc.narg(product_id)::uuid IS NULL OR sub.product_id = sqlc.narg(product_id)::uuid)
  AND (sqlc.narg(started_after)::timestamptz IS NULL OR sub.started_at >= sqlc.narg(started_after)::timestamptz)
  AND (sqlc.narg(started_before)::timestamptz IS NULL OR sub.started_at <= sqlc.narg(started_before)::timestamptz)
  AND (sqlc.narg(ends_after)::timestamptz IS NULL OR sub.current_period_ends_at > sqlc.narg(ends_after)::timestamptz)
  AND (sqlc.narg(ended_by)::timestamptz IS NULL OR sub.current_period_ends_at IS NULL OR sub.current_period_ends_at <= sqlc.narg(ended_by)::timestamptz)
  AND (sqlc.narg(after_at)::timestamptz IS NULL OR (sub.created_at, sub.id) < (sqlc.narg(after_at)::timestamptz, sqlc.narg(after_id)::uuid))
  AND sub.deleted_at IS NULL
ORDER BY sub.created_at DESC, sub.id DESC
LIMIT sqlc.arg(row_limit)::int;

-- name: ListAtRiskSubscriptionsPageByPeriodEnd :many
-- The subscriptions with a current period, the soonest end first.
SELECT sub.* FROM billing.subscriptions sub
WHERE sub.id IN (SELECT m.subscription_id FROM billing.subscription_mrr m
                 JOIN billing.subscriptions s ON s.merchant_id = m.merchant_id AND s.id = m.subscription_id
                 LEFT JOIN billing.money_settings ms ON ms.merchant_id = s.merchant_id AND ms.customer_id = s.customer_id AND ms.currency = m.currency
                     AND s.collection_policy = 'engine' AND s.payment_method_id IS NULL AND s.rail IN ('nmi', 'stripe')
                 LEFT JOIN billing.payment_methods pm ON pm.merchant_id = s.merchant_id
                     AND pm.id = CASE WHEN s.collection_policy IN ('engine', 'nmi_schedule') THEN COALESCE(s.payment_method_id, ms.default_payment_method_id) END
                 LEFT JOIN unnest(sqlc.arg(delinquent_customer_ids)::uuid[], sqlc.arg(delinquent_currencies)::text[]) AS d (customer_id, currency)
                     ON d.customer_id = m.customer_id AND d.currency = m.currency
                 CROSS JOIN LATERAL (SELECT m.risk
                     || CASE WHEN (make_date(pm.card_exp_year, pm.card_exp_month, 1) + interval '1 month') AT TIME ZONE 'UTC' <= s.current_period_ends_at
                             AND NOT (s.status = 'unverified' AND s.collection_policy IN ('nmi_schedule', 'provider')) THEN '{card_expiring}'::text[] ELSE '{}'::text[] END
                     || CASE WHEN d.customer_id IS NOT NULL THEN '{delinquent}'::text[] ELSE '{}'::text[] END AS reasons) r
                 WHERE m.merchant_id = sqlc.arg(merchant_id)::uuid AND m.mrr > 0 AND (m.ends_at IS NULL OR m.ends_at > sqlc.arg(at)::timestamptz)
                   AND s.deleted_at IS NULL AND r.reasons <> '{}'
                   AND (sqlc.narg(risk_reason)::text IS NULL OR sqlc.narg(risk_reason)::text = ANY(r.reasons)))
  AND (sqlc.narg(scheduled_change_before)::timestamptz IS NULL OR sub.id IN (
      SELECT m.subscription_id FROM billing.subscription_mrr m
      WHERE m.merchant_id = sqlc.arg(merchant_id)::uuid AND m.mrr > 0
        AND m.ends_at > sqlc.arg(at)::timestamptz AND m.ends_at <= sqlc.narg(scheduled_change_before)::timestamptz
      UNION ALL
      SELECT c.subscription_id FROM billing.scheduled_changes c
      JOIN billing.subscription_mrr m ON m.merchant_id = c.merchant_id AND m.subscription_id = c.subscription_id
      JOIN billing.subscriptions s ON s.merchant_id = c.merchant_id AND s.id = c.subscription_id
      JOIN billing.prices p ON p.merchant_id = c.merchant_id AND p.id = c.price_id
      WHERE c.merchant_id = sqlc.arg(merchant_id)::uuid AND c.status = 'scheduled' AND m.mrr > 0 AND m.ends_at IS NULL AND p.currency = m.currency
        AND least(c.unit_mrr::numeric * greatest(COALESCE(c.quantity, s.quantity), 1), 1000000000000000) <> m.mrr
        AND greatest(s.current_period_ends_at, c.effective_at) <= sqlc.narg(scheduled_change_before)::timestamptz
      UNION ALL
      -- A live price migration's pending moves (price_migrations.sql).
      SELECT s.id FROM billing.price_migrations g
      JOIN billing.prices sp ON sp.merchant_id = g.merchant_id
        AND (sp.id = g.from_price_id OR (sp.product_id = g.from_product_id AND sp.key = g.from_price_key AND sp.id <> g.to_price_id AND sp.created_at <= g.created_at))
      JOIN billing.prices tp ON tp.merchant_id = g.merchant_id AND tp.id = g.to_price_id
      JOIN billing.subscriptions s ON s.merchant_id = sp.merchant_id AND s.price_id = sp.id AND s.created_at <= g.created_at
        AND s.status IN ('active', 'past_due', 'awaiting_method') AND s.deleted_at IS NULL AND s.rail NOT IN ('ccbill', 'solana')
      JOIN billing.subscription_mrr m ON m.merchant_id = s.merchant_id AND m.subscription_id = s.id
      WHERE g.merchant_id = sqlc.arg(merchant_id)::uuid AND g.canceled_at IS NULL AND m.mrr > 0 AND m.ends_at IS NULL AND tp.currency = m.currency AND NOT tp.archived
        AND NOT (s.collection_policy = 'engine' AND (sp.billing_interval_months IS NOT NULL OR tp.billing_interval_months IS NOT NULL))
        AND NOT EXISTS (SELECT 1 FROM billing.scheduled_changes c WHERE c.merchant_id = s.merchant_id AND c.subscription_id = s.id AND c.status = 'scheduled')
        AND NOT EXISTS (SELECT 1 FROM billing.provider_intents i WHERE i.merchant_id = s.merchant_id
          AND i.idempotency_key = 'price_migration_push:' || g.id::text || ':' || s.id::text AND i.status IN ('failed_terminal', 'superseded', 'expired'))
        AND least(g.unit_mrr::numeric * CASE WHEN tp.quantity IS NULL THEN 1 ELSE greatest(COALESCE(s.quantity, (tp.quantity->>'min')::integer), 1) END, 1000000000000000) <> m.mrr
        AND greatest(s.current_period_ends_at, g.effective_at, g.notice_ends_at) <= sqlc.narg(scheduled_change_before)::timestamptz))
  AND sub.merchant_id = sqlc.arg(merchant_id)::uuid AND (sqlc.narg(customer_id)::uuid IS NULL OR sub.customer_id = sqlc.narg(customer_id)::uuid)
  AND (sqlc.narg(status)::text IS NULL OR sub.status::text = sqlc.narg(status)::text)
  AND (sqlc.narg(price_id)::uuid IS NULL OR sub.price_id = sqlc.narg(price_id)::uuid)
  AND (sqlc.narg(rail)::text IS NULL OR sub.rail = sqlc.narg(rail)::text)
  AND (sqlc.narg(created_after)::timestamptz IS NULL OR sub.created_at >= sqlc.narg(created_after)::timestamptz)
  AND (sqlc.narg(created_before)::timestamptz IS NULL OR sub.created_at <= sqlc.narg(created_before)::timestamptz)
  AND (sqlc.narg(canceled_after)::timestamptz IS NULL OR sub.canceled_at >= sqlc.narg(canceled_after)::timestamptz)
  AND (sqlc.narg(canceled_before)::timestamptz IS NULL OR sub.canceled_at <= sqlc.narg(canceled_before)::timestamptz)
  AND (sqlc.narg(expires_before)::timestamptz IS NULL OR sub.current_period_ends_at <= sqlc.narg(expires_before)::timestamptz)
  AND (NOT sqlc.arg(dunning)::boolean OR sub.status IN ('past_due', 'awaiting_method'))
  AND (sqlc.narg(product_id)::uuid IS NULL OR sub.product_id = sqlc.narg(product_id)::uuid)
  AND (sqlc.narg(started_after)::timestamptz IS NULL OR sub.started_at >= sqlc.narg(started_after)::timestamptz)
  AND (sqlc.narg(started_before)::timestamptz IS NULL OR sub.started_at <= sqlc.narg(started_before)::timestamptz)
  AND (sqlc.narg(ends_after)::timestamptz IS NULL OR sub.current_period_ends_at > sqlc.narg(ends_after)::timestamptz)
  AND (sqlc.narg(ended_by)::timestamptz IS NULL OR sub.current_period_ends_at IS NULL OR sub.current_period_ends_at <= sqlc.narg(ended_by)::timestamptz)
  AND sub.current_period_ends_at IS NOT NULL
  AND (sqlc.narg(after_at)::timestamptz IS NULL OR (sub.current_period_ends_at, sub.id) > (sqlc.narg(after_at)::timestamptz, sqlc.narg(after_id)::uuid))
  AND sub.deleted_at IS NULL
ORDER BY sub.current_period_ends_at, sub.id
LIMIT sqlc.arg(row_limit)::int;

-- name: ListAtRiskSubscriptionsPageByCanceledAt :many
-- The canceled subscriptions, the latest cancellation first.
SELECT sub.* FROM billing.subscriptions sub
WHERE sub.id IN (SELECT m.subscription_id FROM billing.subscription_mrr m
                 JOIN billing.subscriptions s ON s.merchant_id = m.merchant_id AND s.id = m.subscription_id
                 LEFT JOIN billing.money_settings ms ON ms.merchant_id = s.merchant_id AND ms.customer_id = s.customer_id AND ms.currency = m.currency
                     AND s.collection_policy = 'engine' AND s.payment_method_id IS NULL AND s.rail IN ('nmi', 'stripe')
                 LEFT JOIN billing.payment_methods pm ON pm.merchant_id = s.merchant_id
                     AND pm.id = CASE WHEN s.collection_policy IN ('engine', 'nmi_schedule') THEN COALESCE(s.payment_method_id, ms.default_payment_method_id) END
                 LEFT JOIN unnest(sqlc.arg(delinquent_customer_ids)::uuid[], sqlc.arg(delinquent_currencies)::text[]) AS d (customer_id, currency)
                     ON d.customer_id = m.customer_id AND d.currency = m.currency
                 CROSS JOIN LATERAL (SELECT m.risk
                     || CASE WHEN (make_date(pm.card_exp_year, pm.card_exp_month, 1) + interval '1 month') AT TIME ZONE 'UTC' <= s.current_period_ends_at
                             AND NOT (s.status = 'unverified' AND s.collection_policy IN ('nmi_schedule', 'provider')) THEN '{card_expiring}'::text[] ELSE '{}'::text[] END
                     || CASE WHEN d.customer_id IS NOT NULL THEN '{delinquent}'::text[] ELSE '{}'::text[] END AS reasons) r
                 WHERE m.merchant_id = sqlc.arg(merchant_id)::uuid AND m.mrr > 0 AND (m.ends_at IS NULL OR m.ends_at > sqlc.arg(at)::timestamptz)
                   AND s.deleted_at IS NULL AND r.reasons <> '{}'
                   AND (sqlc.narg(risk_reason)::text IS NULL OR sqlc.narg(risk_reason)::text = ANY(r.reasons)))
  AND (sqlc.narg(scheduled_change_before)::timestamptz IS NULL OR sub.id IN (
      SELECT m.subscription_id FROM billing.subscription_mrr m
      WHERE m.merchant_id = sqlc.arg(merchant_id)::uuid AND m.mrr > 0
        AND m.ends_at > sqlc.arg(at)::timestamptz AND m.ends_at <= sqlc.narg(scheduled_change_before)::timestamptz
      UNION ALL
      SELECT c.subscription_id FROM billing.scheduled_changes c
      JOIN billing.subscription_mrr m ON m.merchant_id = c.merchant_id AND m.subscription_id = c.subscription_id
      JOIN billing.subscriptions s ON s.merchant_id = c.merchant_id AND s.id = c.subscription_id
      JOIN billing.prices p ON p.merchant_id = c.merchant_id AND p.id = c.price_id
      WHERE c.merchant_id = sqlc.arg(merchant_id)::uuid AND c.status = 'scheduled' AND m.mrr > 0 AND m.ends_at IS NULL AND p.currency = m.currency
        AND least(c.unit_mrr::numeric * greatest(COALESCE(c.quantity, s.quantity), 1), 1000000000000000) <> m.mrr
        AND greatest(s.current_period_ends_at, c.effective_at) <= sqlc.narg(scheduled_change_before)::timestamptz
      UNION ALL
      -- A live price migration's pending moves (price_migrations.sql).
      SELECT s.id FROM billing.price_migrations g
      JOIN billing.prices sp ON sp.merchant_id = g.merchant_id
        AND (sp.id = g.from_price_id OR (sp.product_id = g.from_product_id AND sp.key = g.from_price_key AND sp.id <> g.to_price_id AND sp.created_at <= g.created_at))
      JOIN billing.prices tp ON tp.merchant_id = g.merchant_id AND tp.id = g.to_price_id
      JOIN billing.subscriptions s ON s.merchant_id = sp.merchant_id AND s.price_id = sp.id AND s.created_at <= g.created_at
        AND s.status IN ('active', 'past_due', 'awaiting_method') AND s.deleted_at IS NULL AND s.rail NOT IN ('ccbill', 'solana')
      JOIN billing.subscription_mrr m ON m.merchant_id = s.merchant_id AND m.subscription_id = s.id
      WHERE g.merchant_id = sqlc.arg(merchant_id)::uuid AND g.canceled_at IS NULL AND m.mrr > 0 AND m.ends_at IS NULL AND tp.currency = m.currency AND NOT tp.archived
        AND NOT (s.collection_policy = 'engine' AND (sp.billing_interval_months IS NOT NULL OR tp.billing_interval_months IS NOT NULL))
        AND NOT EXISTS (SELECT 1 FROM billing.scheduled_changes c WHERE c.merchant_id = s.merchant_id AND c.subscription_id = s.id AND c.status = 'scheduled')
        AND NOT EXISTS (SELECT 1 FROM billing.provider_intents i WHERE i.merchant_id = s.merchant_id
          AND i.idempotency_key = 'price_migration_push:' || g.id::text || ':' || s.id::text AND i.status IN ('failed_terminal', 'superseded', 'expired'))
        AND least(g.unit_mrr::numeric * CASE WHEN tp.quantity IS NULL THEN 1 ELSE greatest(COALESCE(s.quantity, (tp.quantity->>'min')::integer), 1) END, 1000000000000000) <> m.mrr
        AND greatest(s.current_period_ends_at, g.effective_at, g.notice_ends_at) <= sqlc.narg(scheduled_change_before)::timestamptz))
  AND sub.merchant_id = sqlc.arg(merchant_id)::uuid AND (sqlc.narg(customer_id)::uuid IS NULL OR sub.customer_id = sqlc.narg(customer_id)::uuid)
  AND (sqlc.narg(status)::text IS NULL OR sub.status::text = sqlc.narg(status)::text)
  AND (sqlc.narg(price_id)::uuid IS NULL OR sub.price_id = sqlc.narg(price_id)::uuid)
  AND (sqlc.narg(rail)::text IS NULL OR sub.rail = sqlc.narg(rail)::text)
  AND (sqlc.narg(created_after)::timestamptz IS NULL OR sub.created_at >= sqlc.narg(created_after)::timestamptz)
  AND (sqlc.narg(created_before)::timestamptz IS NULL OR sub.created_at <= sqlc.narg(created_before)::timestamptz)
  AND (sqlc.narg(canceled_after)::timestamptz IS NULL OR sub.canceled_at >= sqlc.narg(canceled_after)::timestamptz)
  AND (sqlc.narg(canceled_before)::timestamptz IS NULL OR sub.canceled_at <= sqlc.narg(canceled_before)::timestamptz)
  AND (sqlc.narg(expires_before)::timestamptz IS NULL OR sub.current_period_ends_at <= sqlc.narg(expires_before)::timestamptz)
  AND (NOT sqlc.arg(dunning)::boolean OR sub.status IN ('past_due', 'awaiting_method'))
  AND (sqlc.narg(product_id)::uuid IS NULL OR sub.product_id = sqlc.narg(product_id)::uuid)
  AND (sqlc.narg(started_after)::timestamptz IS NULL OR sub.started_at >= sqlc.narg(started_after)::timestamptz)
  AND (sqlc.narg(started_before)::timestamptz IS NULL OR sub.started_at <= sqlc.narg(started_before)::timestamptz)
  AND (sqlc.narg(ends_after)::timestamptz IS NULL OR sub.current_period_ends_at > sqlc.narg(ends_after)::timestamptz)
  AND (sqlc.narg(ended_by)::timestamptz IS NULL OR sub.current_period_ends_at IS NULL OR sub.current_period_ends_at <= sqlc.narg(ended_by)::timestamptz)
  AND sub.canceled_at IS NOT NULL
  AND (sqlc.narg(after_at)::timestamptz IS NULL OR (sub.canceled_at, sub.id) < (sqlc.narg(after_at)::timestamptz, sqlc.narg(after_id)::uuid))
  AND sub.deleted_at IS NULL
ORDER BY sub.canceled_at DESC, sub.id DESC
LIMIT sqlc.arg(row_limit)::int;

-- name: ListAtRiskSubscriptionsPageByStart :many
-- The latest start first: one no read has dated sorts at when OpenRails
-- recorded it.
SELECT sub.* FROM billing.subscriptions sub
WHERE sub.id IN (SELECT m.subscription_id FROM billing.subscription_mrr m
                 JOIN billing.subscriptions s ON s.merchant_id = m.merchant_id AND s.id = m.subscription_id
                 LEFT JOIN billing.money_settings ms ON ms.merchant_id = s.merchant_id AND ms.customer_id = s.customer_id AND ms.currency = m.currency
                     AND s.collection_policy = 'engine' AND s.payment_method_id IS NULL AND s.rail IN ('nmi', 'stripe')
                 LEFT JOIN billing.payment_methods pm ON pm.merchant_id = s.merchant_id
                     AND pm.id = CASE WHEN s.collection_policy IN ('engine', 'nmi_schedule') THEN COALESCE(s.payment_method_id, ms.default_payment_method_id) END
                 LEFT JOIN unnest(sqlc.arg(delinquent_customer_ids)::uuid[], sqlc.arg(delinquent_currencies)::text[]) AS d (customer_id, currency)
                     ON d.customer_id = m.customer_id AND d.currency = m.currency
                 CROSS JOIN LATERAL (SELECT m.risk
                     || CASE WHEN (make_date(pm.card_exp_year, pm.card_exp_month, 1) + interval '1 month') AT TIME ZONE 'UTC' <= s.current_period_ends_at
                             AND NOT (s.status = 'unverified' AND s.collection_policy IN ('nmi_schedule', 'provider')) THEN '{card_expiring}'::text[] ELSE '{}'::text[] END
                     || CASE WHEN d.customer_id IS NOT NULL THEN '{delinquent}'::text[] ELSE '{}'::text[] END AS reasons) r
                 WHERE m.merchant_id = sqlc.arg(merchant_id)::uuid AND m.mrr > 0 AND (m.ends_at IS NULL OR m.ends_at > sqlc.arg(at)::timestamptz)
                   AND s.deleted_at IS NULL AND r.reasons <> '{}'
                   AND (sqlc.narg(risk_reason)::text IS NULL OR sqlc.narg(risk_reason)::text = ANY(r.reasons)))
  AND (sqlc.narg(scheduled_change_before)::timestamptz IS NULL OR sub.id IN (
      SELECT m.subscription_id FROM billing.subscription_mrr m
      WHERE m.merchant_id = sqlc.arg(merchant_id)::uuid AND m.mrr > 0
        AND m.ends_at > sqlc.arg(at)::timestamptz AND m.ends_at <= sqlc.narg(scheduled_change_before)::timestamptz
      UNION ALL
      SELECT c.subscription_id FROM billing.scheduled_changes c
      JOIN billing.subscription_mrr m ON m.merchant_id = c.merchant_id AND m.subscription_id = c.subscription_id
      JOIN billing.subscriptions s ON s.merchant_id = c.merchant_id AND s.id = c.subscription_id
      JOIN billing.prices p ON p.merchant_id = c.merchant_id AND p.id = c.price_id
      WHERE c.merchant_id = sqlc.arg(merchant_id)::uuid AND c.status = 'scheduled' AND m.mrr > 0 AND m.ends_at IS NULL AND p.currency = m.currency
        AND least(c.unit_mrr::numeric * greatest(COALESCE(c.quantity, s.quantity), 1), 1000000000000000) <> m.mrr
        AND greatest(s.current_period_ends_at, c.effective_at) <= sqlc.narg(scheduled_change_before)::timestamptz
      UNION ALL
      -- A live price migration's pending moves (price_migrations.sql).
      SELECT s.id FROM billing.price_migrations g
      JOIN billing.prices sp ON sp.merchant_id = g.merchant_id
        AND (sp.id = g.from_price_id OR (sp.product_id = g.from_product_id AND sp.key = g.from_price_key AND sp.id <> g.to_price_id AND sp.created_at <= g.created_at))
      JOIN billing.prices tp ON tp.merchant_id = g.merchant_id AND tp.id = g.to_price_id
      JOIN billing.subscriptions s ON s.merchant_id = sp.merchant_id AND s.price_id = sp.id AND s.created_at <= g.created_at
        AND s.status IN ('active', 'past_due', 'awaiting_method') AND s.deleted_at IS NULL AND s.rail NOT IN ('ccbill', 'solana')
      JOIN billing.subscription_mrr m ON m.merchant_id = s.merchant_id AND m.subscription_id = s.id
      WHERE g.merchant_id = sqlc.arg(merchant_id)::uuid AND g.canceled_at IS NULL AND m.mrr > 0 AND m.ends_at IS NULL AND tp.currency = m.currency AND NOT tp.archived
        AND NOT (s.collection_policy = 'engine' AND (sp.billing_interval_months IS NOT NULL OR tp.billing_interval_months IS NOT NULL))
        AND NOT EXISTS (SELECT 1 FROM billing.scheduled_changes c WHERE c.merchant_id = s.merchant_id AND c.subscription_id = s.id AND c.status = 'scheduled')
        AND NOT EXISTS (SELECT 1 FROM billing.provider_intents i WHERE i.merchant_id = s.merchant_id
          AND i.idempotency_key = 'price_migration_push:' || g.id::text || ':' || s.id::text AND i.status IN ('failed_terminal', 'superseded', 'expired'))
        AND least(g.unit_mrr::numeric * CASE WHEN tp.quantity IS NULL THEN 1 ELSE greatest(COALESCE(s.quantity, (tp.quantity->>'min')::integer), 1) END, 1000000000000000) <> m.mrr
        AND greatest(s.current_period_ends_at, g.effective_at, g.notice_ends_at) <= sqlc.narg(scheduled_change_before)::timestamptz))
  AND sub.merchant_id = sqlc.arg(merchant_id)::uuid AND (sqlc.narg(customer_id)::uuid IS NULL OR sub.customer_id = sqlc.narg(customer_id)::uuid)
  AND (sqlc.narg(status)::text IS NULL OR sub.status::text = sqlc.narg(status)::text)
  AND (sqlc.narg(price_id)::uuid IS NULL OR sub.price_id = sqlc.narg(price_id)::uuid)
  AND (sqlc.narg(rail)::text IS NULL OR sub.rail = sqlc.narg(rail)::text)
  AND (sqlc.narg(created_after)::timestamptz IS NULL OR sub.created_at >= sqlc.narg(created_after)::timestamptz)
  AND (sqlc.narg(created_before)::timestamptz IS NULL OR sub.created_at <= sqlc.narg(created_before)::timestamptz)
  AND (sqlc.narg(canceled_after)::timestamptz IS NULL OR sub.canceled_at >= sqlc.narg(canceled_after)::timestamptz)
  AND (sqlc.narg(canceled_before)::timestamptz IS NULL OR sub.canceled_at <= sqlc.narg(canceled_before)::timestamptz)
  AND (sqlc.narg(expires_before)::timestamptz IS NULL OR sub.current_period_ends_at <= sqlc.narg(expires_before)::timestamptz)
  AND (NOT sqlc.arg(dunning)::boolean OR sub.status IN ('past_due', 'awaiting_method'))
  AND (sqlc.narg(product_id)::uuid IS NULL OR sub.product_id = sqlc.narg(product_id)::uuid)
  AND (sqlc.narg(started_after)::timestamptz IS NULL OR sub.started_at >= sqlc.narg(started_after)::timestamptz)
  AND (sqlc.narg(started_before)::timestamptz IS NULL OR sub.started_at <= sqlc.narg(started_before)::timestamptz)
  AND (sqlc.narg(ends_after)::timestamptz IS NULL OR sub.current_period_ends_at > sqlc.narg(ends_after)::timestamptz)
  AND (sqlc.narg(ended_by)::timestamptz IS NULL OR sub.current_period_ends_at IS NULL OR sub.current_period_ends_at <= sqlc.narg(ended_by)::timestamptz)
  AND (sqlc.narg(after_at)::timestamptz IS NULL OR (COALESCE(sub.started_at, sub.created_at), sub.id) < (sqlc.narg(after_at)::timestamptz, sqlc.narg(after_id)::uuid))
  AND sub.deleted_at IS NULL
ORDER BY COALESCE(sub.started_at, sub.created_at) DESC, sub.id DESC
LIMIT sqlc.arg(row_limit)::int;

-- name: GetLifecycleSubscriptionByCustomerAndTierGroup :one
SELECT sub.* FROM billing.subscriptions sub
JOIN billing.products prod ON prod.id = sub.product_id
WHERE sub.merchant_id = sqlc.arg(merchant_id)::uuid AND prod.merchant_id = sqlc.arg(merchant_id)::uuid AND sub.customer_id = $1
  AND sub.status IN ('active', 'pending', 'past_due', 'awaiting_method')
  AND prod.tier_group = $2
  AND sub.deleted_at IS NULL
ORDER BY sub.current_period_ends_at DESC NULLS FIRST
LIMIT 1;

-- name: ListSubscriptionsPaidByMethods :many
-- The subscriptions the cards pay: as their own card, or as the customer's
-- default they follow.
SELECT sqlc.embed(sub), pm.id AS paid_by
FROM billing.payment_methods pm
JOIN billing.subscriptions sub ON sub.merchant_id = pm.merchant_id AND sub.customer_id = pm.customer_id
WHERE pm.merchant_id = sqlc.arg(merchant_id)::uuid AND pm.id = ANY(sqlc.arg(payment_method_ids)::uuid[])
  AND sub.deleted_at IS NULL
  AND billing.subscription_payment_method_id(sub.merchant_id, sub.customer_id, sub.payment_method_id, sub.price_id, sub.rail, sub.collection_policy) = pm.id;

-- name: ResolveSubscriptionPaymentMethodID :one
-- The card a subscription with these facts charges: its own, else the default
-- it follows.
SELECT pm.id AS payment_method_id
FROM (SELECT 1) one
LEFT JOIN billing.payment_methods pm ON pm.merchant_id = sqlc.arg(merchant_id)::uuid
  AND pm.id = billing.subscription_payment_method_id(sqlc.arg(merchant_id)::uuid, sqlc.arg(customer_id)::uuid,
      sqlc.narg(own_payment_method_id)::uuid, sqlc.narg(price_id)::uuid, sqlc.arg(rail)::text, sqlc.arg(collection_policy)::text);

-- name: ListSubscriptionsFollowingDefault :many
-- A customer's card subscriptions in one currency that follow their default
-- card and still use it: live ones, and canceled ones whose recurring
-- agreement a resume would charge under. Locked for the move, in id order.
SELECT s.* FROM billing.subscriptions s
JOIN billing.prices p ON p.merchant_id = s.merchant_id AND p.id = s.price_id
WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid AND s.customer_id = sqlc.arg(customer_id)::uuid
  AND p.currency = sqlc.arg(currency)::text
  AND s.payment_method_id IS NULL AND s.rail IN ('nmi', 'stripe') AND s.collection_policy IN ('engine', 'nmi_schedule')
  AND s.deleted_at IS NULL
  AND (s.status IN ('active', 'past_due', 'awaiting_method')
       OR EXISTS (SELECT 1 FROM billing.mandates m
                  WHERE m.merchant_id = s.merchant_id AND m.subscription_id = s.id
                    AND m.kind = 'recurring' AND m.status IN ('active', 'requires_reconsent')))
ORDER BY s.id
FOR NO KEY UPDATE OF s;

-- CROSS-MERCHANT: merchants with due dunning work. Four legs, each served by
-- its own partial index so a pass reads only due rows: provider-billed NMI
-- retries with no retry already queued, expired awaiting_method grace,
-- past_due rows whose grace ended with no retry scheduled (provider-billed,
-- any rail: the provider never said renewed or canceled; or a case network
-- advice deferred to its next renewal, or a held engine case whose merchant
-- is now armed), and engine
-- collections due. A merchant whose rebills are held has no retry or engine
-- collection due. A row the pass left unchanged is due again at the next pass. Ids only, in id
-- order after a cursor, so a pass reaches every merchant; due rows run per merchant.
-- name: ListDueDunningMerchants :many
SELECT d.merchant_id
FROM (
    SELECT s.merchant_id
      FROM billing.subscriptions s
     WHERE s.status = 'past_due' AND s.next_retry_at IS NOT NULL
       AND s.next_retry_at <= sqlc.arg(now)::timestamptz
       AND s.rail = 'nmi' AND s.rail = ANY(sqlc.arg(rails)::text[])
       AND s.collection_policy <> 'engine'
       AND s.deleted_at IS NULL
       AND NOT EXISTS (
             SELECT 1 FROM billing.provider_intents i
              WHERE i.merchant_id = s.merchant_id AND i.subscription_id = s.id
                AND i.intent_type = 'manual_rebill'
                AND i.status IN ('pending', 'in_flight', 'unknown_needs_verify', 'failed_retryable'))
       AND EXISTS (SELECT 1 FROM billing.merchants c WHERE c.id = s.merchant_id AND NOT c.rebills_held)
       AND NOT EXISTS (SELECT 1 FROM billing.psp_sync_state f WHERE f.merchant_id = s.merchant_id AND f.psp_id = s.psp_id AND f.stale_since IS NOT NULL)
    UNION ALL
    SELECT s.merchant_id
      FROM billing.subscriptions s
     WHERE s.grace_ends_at IS NOT NULL
       AND s.grace_ends_at <= sqlc.arg(now)::timestamptz
       AND s.status = 'awaiting_method'
       AND s.rail = ANY(sqlc.arg(rails)::text[])
       AND ((sqlc.arg(include_engine)::boolean AND s.collection_policy = 'engine')
            OR (s.collection_policy = 'nmi_schedule' AND s.rail = 'nmi'))
       AND s.deleted_at IS NULL
    UNION ALL
    SELECT s.merchant_id
      FROM billing.subscriptions s
     WHERE s.grace_ends_at IS NOT NULL
       AND s.grace_ends_at <= sqlc.arg(now)::timestamptz
       AND s.status = 'past_due' AND s.next_retry_at IS NULL
       AND ((s.collection_policy <> 'engine'
             AND NOT EXISTS (SELECT 1 FROM billing.psp_sync_state f WHERE f.merchant_id = s.merchant_id AND f.psp_id = s.psp_id AND f.stale_since IS NOT NULL))
            OR (sqlc.arg(include_engine)::boolean AND (s.retry_advised_at IS NOT NULL OR EXISTS (SELECT 1 FROM billing.merchants c WHERE c.id = s.merchant_id AND c.destructive_armed))))
       AND s.deleted_at IS NULL
    UNION ALL
    SELECT s.merchant_id
      FROM billing.subscriptions s
     WHERE sqlc.arg(include_engine)::boolean
       AND s.collection_policy = 'engine' AND s.status IN ('active', 'past_due') AND s.deleted_at IS NULL
       AND s.current_period_ends_at <= sqlc.arg(now)::timestamptz
       AND ((s.status = 'active' AND s.next_retry_at IS NULL) OR s.next_retry_at <= sqlc.arg(now)::timestamptz)
       AND s.rail = ANY(sqlc.arg(rails)::text[])
       AND NOT EXISTS (
             SELECT 1 FROM billing.provider_intents i
              WHERE i.merchant_id = s.merchant_id AND i.subscription_id = s.id
                AND i.intent_type = 'subscription_collection'
                AND i.status IN ('pending', 'in_flight', 'unknown_needs_verify', 'failed_retryable'))
       AND EXISTS (SELECT 1 FROM billing.merchants c WHERE c.id = s.merchant_id AND NOT c.rebills_held)
) d
WHERE d.merchant_id > sqlc.arg(after_merchant_id)::uuid
GROUP BY d.merchant_id
ORDER BY d.merchant_id
LIMIT sqlc.arg(merchant_limit)::int;

-- name: ListDueDunningSubscriptions :many
-- Dunning work due in one merchant (see ListDueDunningMerchants): NMI retries
-- due with none queued, awaiting_method past grace (due to end), past_due past
-- grace with no retry (a provider-billed row due to be read by id, or a case
-- network advice deferred to its next renewal, or a held engine case whose
-- merchant is now armed, due to end), and engine
-- collections due (an active one held by a refusal at its next_retry_at),
-- including one whose stored method is unusable, which
-- admission routes to awaiting_method (never the default card). A stale PSP's
-- provider-billed rows wait: neither retried nor read past grace. Most overdue
-- first, a page after the (due instant, id) cursor: a row the pass left due is
-- behind the cursor, so it never hides later due work.
SELECT * FROM billing.subscriptions sub
WHERE sub.merchant_id = sqlc.arg(merchant_id)::uuid
  AND ((sub.collection_policy <> 'engine' AND sub.rail='nmi' AND sub.rail = ANY(sqlc.arg(rails)::text[]) AND sub.status='past_due' AND sub.next_retry_at IS NOT NULL AND sub.next_retry_at <= sqlc.arg(now)::timestamptz
        AND NOT EXISTS (SELECT 1 FROM billing.provider_intents i WHERE i.merchant_id=sub.merchant_id AND i.subscription_id=sub.id AND i.intent_type='manual_rebill' AND i.status IN ('pending','in_flight','unknown_needs_verify','failed_retryable')))
       OR (sub.status='awaiting_method' AND sub.grace_ends_at <= sqlc.arg(now)::timestamptz AND sub.rail = ANY(sqlc.arg(rails)::text[])
           AND ((sqlc.arg(include_engine)::boolean AND sub.collection_policy='engine') OR (sub.collection_policy='nmi_schedule' AND sub.rail='nmi')))
       OR ((sub.collection_policy <> 'engine' OR (sqlc.arg(include_engine)::boolean AND (sub.retry_advised_at IS NOT NULL OR EXISTS (SELECT 1 FROM billing.merchants c WHERE c.id = sub.merchant_id AND c.destructive_armed)))) AND sub.status='past_due' AND sub.next_retry_at IS NULL AND sub.grace_ends_at <= sqlc.arg(now)::timestamptz)
       OR (sqlc.arg(include_engine)::boolean AND sub.collection_policy='engine' AND sub.rail = ANY(sqlc.arg(rails)::text[]) AND sub.current_period_ends_at <= sqlc.arg(now)::timestamptz
           AND ((sub.status='active' AND sub.next_retry_at IS NULL) OR (sub.status IN ('active', 'past_due') AND sub.next_retry_at <= sqlc.arg(now)::timestamptz))
           AND NOT EXISTS (SELECT 1 FROM billing.provider_intents i WHERE i.merchant_id=sub.merchant_id AND i.subscription_id=sub.id AND i.intent_type='subscription_collection' AND i.status IN ('pending','in_flight','unknown_needs_verify','failed_retryable'))))
  AND sub.deleted_at IS NULL
  AND NOT (sub.collection_policy <> 'engine' AND sub.status = 'past_due'
           AND EXISTS (SELECT 1 FROM billing.psp_sync_state f WHERE f.merchant_id = sub.merchant_id AND f.psp_id = sub.psp_id AND f.stale_since IS NOT NULL))
  -- A merchant's held rebills wait: neither its
  -- retries nor its engine renewals are due.
  AND NOT (((sub.status='past_due' AND sub.next_retry_at IS NOT NULL) OR (sub.collection_policy='engine' AND sub.status='active'))
           AND NOT EXISTS (SELECT 1 FROM billing.merchants c WHERE c.id = sub.merchant_id AND NOT c.rebills_held))
  AND (sqlc.narg(after_due_at)::timestamptz IS NULL
       OR (CASE WHEN sub.status='awaiting_method' OR (sub.status='past_due' AND sub.next_retry_at IS NULL) THEN sub.grace_ends_at WHEN sub.collection_policy='engine' AND sub.status='active' THEN sub.current_period_ends_at ELSE sub.next_retry_at END, sub.id)
          > (sqlc.narg(after_due_at)::timestamptz, sqlc.arg(after_id)::uuid))
ORDER BY CASE WHEN sub.status='awaiting_method' OR (sub.status='past_due' AND sub.next_retry_at IS NULL) THEN sub.grace_ends_at WHEN sub.collection_policy='engine' AND sub.status='active' THEN sub.current_period_ends_at ELSE sub.next_retry_at END, sub.id
LIMIT sqlc.arg(row_limit)::int;

-- name: CountPriceCohort :many
-- A preview of a price migration: the prices' subscribers still billing (or
-- still being dunned), grouped by what decides each one's move.
SELECT sub.price_id, sub.rail, sub.collection_policy, sub.psp_id, (sub.rail_subscription_id IS NOT NULL)::boolean AS has_rail_reference, count(*) AS subscriptions
FROM billing.subscriptions sub
WHERE sub.merchant_id = sqlc.arg(merchant_id)::uuid AND sub.price_id = ANY(sqlc.arg(price_ids)::uuid[])
  AND sub.status IN ('active', 'past_due', 'awaiting_method')
  AND sub.deleted_at IS NULL
GROUP BY 1, 2, 3, 4, 5;

-- A verified provider stop owns only this marker. A full-row replay can undo
-- another command's price/card/period/quote while waiting for the lock.
-- name: ClearSubscriptionDeletionMarker :many
UPDATE billing.subscriptions
SET deletion_scheduled_at=NULL, row_version=row_version+1, updated_at=sqlc.arg(now)::timestamptz
WHERE merchant_id=sqlc.arg(merchant_id)::uuid AND id=sqlc.arg(id)::uuid
  AND psp_id=sqlc.arg(psp_id)::uuid
  AND rail_subscription_key=billing.rail_subscription_key(rail, sqlc.arg(rail_subscription_id)::text)
  AND deleted_at IS NULL
  AND deletion_scheduled_at IS NOT NULL
RETURNING *;

-- name: GetInitialMembershipForUpdate :one
-- Accepted completion must see tombstones so it never resurrects a membership.
SELECT * FROM billing.subscriptions
WHERE merchant_id=sqlc.arg(merchant_id)::uuid AND id=sqlc.arg(id)::uuid
FOR NO KEY UPDATE;

-- name: GetInitialMembershipForArchive :one
SELECT * FROM billing.subscriptions
WHERE merchant_id=sqlc.arg(merchant_id)::uuid AND id=sqlc.arg(id)::uuid;

-- name: ListSubscriptionsToWake :many
-- The delinquent memberships OpenRails collects that a replaced card retries
-- at the next due pass (a retry not yet due, or one network advice on the old
-- card set), and those awaiting a card
-- (subscriptions.WakeForReplacedMethod).
SELECT s.id FROM billing.payment_methods pm
JOIN billing.subscriptions s ON s.merchant_id = pm.merchant_id AND s.customer_id = pm.customer_id
WHERE pm.merchant_id = sqlc.arg(merchant_id)::uuid AND pm.id = sqlc.arg(payment_method_id)::uuid
  AND billing.subscription_payment_method_id(s.merchant_id, s.customer_id, s.payment_method_id, s.price_id, s.rail, s.collection_policy) = pm.id
  AND s.collection_policy IN ('engine', 'nmi_schedule')
  AND (s.status = 'awaiting_method' OR (s.status = 'past_due' AND (s.next_retry_at IS NULL OR s.next_retry_at > sqlc.arg(now)::timestamptz OR s.retry_advised_at IS NOT NULL)))
  AND s.deleted_at IS NULL
ORDER BY s.id;

-- name: ListLiveSubscriptionsOnMethod :many
-- The memberships a stored card pays for, as their own card or as the default
-- they follow.
SELECT s.id FROM billing.payment_methods pm
JOIN billing.subscriptions s ON s.merchant_id = pm.merchant_id AND s.customer_id = pm.customer_id
WHERE pm.merchant_id = sqlc.arg(merchant_id)::uuid AND pm.id = sqlc.arg(payment_method_id)::uuid
  AND billing.subscription_payment_method_id(s.merchant_id, s.customer_id, s.payment_method_id, s.price_id, s.rail, s.collection_policy) = pm.id
  AND s.status IN ('active', 'past_due', 'awaiting_method', 'unverified')
  AND s.deleted_at IS NULL
ORDER BY s.id;

-- name: LinkImportedSubscriptionPaymentMethod :many
UPDATE billing.subscriptions SET payment_method_id = sqlc.arg(payment_method_id)::uuid, row_version = row_version + 1
WHERE id = sqlc.arg(id)::uuid AND merchant_id = sqlc.arg(merchant_id)::uuid AND payment_method_id IS NULL
  AND deleted_at IS NULL
RETURNING *;

-- A cancel about to end the subscription at its provider is made final first,
-- under the row lock, so no resume is answered for an ended subscription. No
-- row: it is no longer canceled.
-- name: MarkSubscriptionProviderEnded :many
UPDATE billing.subscriptions
SET provider_ended_at = COALESCE(provider_ended_at, sqlc.arg(at)::timestamptz), row_version = row_version + 1, updated_at = sqlc.arg(at)::timestamptz
WHERE id = sqlc.arg(id)::uuid AND merchant_id = sqlc.arg(merchant_id)::uuid
  AND status = 'canceled' AND deleted_at IS NULL
RETURNING *;

-- A queued provider stop holds the customer's slot until it is verified. A row
-- not yet canceled in the database takes the marker from its own full-row write.
-- name: MarkProviderStopPending :many
UPDATE billing.subscriptions
SET deletion_scheduled_at = sqlc.arg(at)::timestamptz, row_version = row_version + 1, updated_at = sqlc.arg(at)::timestamptz
WHERE id = sqlc.arg(id)::uuid AND merchant_id = sqlc.arg(merchant_id)::uuid AND deletion_scheduled_at IS NULL
  AND status = 'canceled' AND deleted_at IS NULL
RETURNING *;
