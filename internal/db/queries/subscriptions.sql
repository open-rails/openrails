-- billing.subscriptions. Every write returns the rows it wrote to
-- subscriptionlog, which records what it changed. A write that moves the
-- product, status or deletion takes the product's tier group, read under a
-- share lock so a tier-group change of the product waits for it.

-- name: CreateSubscription :one
INSERT INTO billing.subscriptions (
    id, merchant_id, customer_id, product_id, price_id,
    access_duration_hours_snapshot, provider_access_default_snapshot, status, cancel_at_period_end, started_at,
    ended_at, current_period_starts_at, current_period_ends_at, rail,
    rail_subscription_id, payment_method_id,
    end_reason, canceled_at, deletion_scheduled_at,
    created_at, updated_at, psp_id, collection_policy, card_subscription, quantity,
    tier_group, calendar_anchor_at, provider_read_at
) SELECT
    $1, sqlc.arg(merchant_id)::uuid, $2, $3, $4,
    sqlc.narg(access_duration_hours_snapshot)::int, sqlc.arg(provider_access_default_snapshot)::boolean,
    sqlc.arg(status)::text,
    sqlc.arg(cancel_at_period_end)::boolean,
    sqlc.narg(started_at)::timestamptz,
    sqlc.narg(ended_at), sqlc.narg(current_period_starts_at), sqlc.narg(current_period_ends_at),
    sqlc.arg(rail), NULLIF(sqlc.arg(rail_subscription_id)::text, ''),
    sqlc.narg(payment_method_id),
    sqlc.narg(end_reason), sqlc.narg(canceled_at),
    sqlc.narg(deletion_scheduled_at),
    sqlc.arg(created_at)::timestamptz, sqlc.arg(updated_at)::timestamptz,
    sqlc.arg(psp_id)::uuid,
    COALESCE(NULLIF(sqlc.arg(collection_policy)::text, ''), 'provider'), sqlc.arg(card_subscription)::boolean,
    sqlc.narg(quantity)::int,
    (SELECT p.tier_group FROM billing.products p WHERE p.merchant_id = sqlc.arg(merchant_id)::uuid AND p.id = $3 FOR SHARE),
    sqlc.narg(calendar_anchor_at)::timestamptz,
    COALESCE(sqlc.narg(provider_read_at)::timestamptz,
        CASE WHEN COALESCE(NULLIF(sqlc.arg(collection_policy)::text, ''), 'provider') <> 'engine'
             THEN sqlc.arg(created_at)::timestamptz END)
RETURNING *;

-- name: SetSubscriptionTierChangeReceipt :many
-- The confirmed Solana plan change that replaced the subscription, written
-- once in its confirmation's transaction.
UPDATE billing.subscriptions SET tier_change_receipt = sqlc.arg(receipt)::jsonb, updated_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid AND deleted_at IS NULL
RETURNING *;

-- name: SetSubscriptionCCBillSubacc :execrows
-- Records a CCBill subscription's resolved subaccount in rail_state when absent
-- or changed; rail_state does not advance row_version.
UPDATE billing.subscriptions
SET rail_state = COALESCE(rail_state, '{}'::jsonb) || jsonb_build_object('client_subacc', sqlc.arg(subacc)::text),
    updated_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND id = sqlc.arg(id)::uuid
  AND rail = 'ccbill'
  AND deleted_at IS NULL
  AND COALESCE(rail_state ->> 'client_subacc', '') <> sqlc.arg(subacc)::text;

-- name: SetSubscriptionRailState :exec
-- Replaces a subscription's rail_state JSONB metadata; rail_state does not
-- advance row_version.
UPDATE billing.subscriptions
SET rail_state = sqlc.narg(rail_state)::jsonb,
    updated_at = GREATEST(updated_at, sqlc.arg(now)::timestamptz)
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND id = sqlc.arg(id)::uuid;

-- name: ListSubscriptionCCBillSubaccsForPSP :many
-- Distinct CCBill subaccounts recorded on subscriptions for a PSP, ordered
-- deterministically so restoring a PSP whose Vault document is missing recovers
-- its known subaccounts.
SELECT DISTINCT (rail_state ->> 'client_subacc')::text AS client_subacc
FROM billing.subscriptions
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND psp_id = sqlc.arg(psp_id)::uuid
  AND rail = 'ccbill'
  AND COALESCE(rail_state ->> 'client_subacc', '') <> ''
ORDER BY 1;

-- name: UpdateSubscriptionAt :many
-- Full-column update (nil pointers CLEAR fields like canceled_at) against the
-- row version it was read at: a stale image never reverts a change. A
-- lifecycle decision (status, paid period, cancellation) is this write too,
-- named in Go (SubscriptionRepo.UpdateAt).
UPDATE billing.subscriptions SET
    price_id = sqlc.narg(price_id)::uuid,
    product_id = sqlc.arg(product_id)::uuid,
    access_duration_hours_snapshot = sqlc.narg(access_duration_hours_snapshot)::int,
    provider_access_default_snapshot = sqlc.arg(provider_access_default_snapshot)::boolean,
    status = sqlc.arg(status),
    cancel_at_period_end = sqlc.arg(cancel_at_period_end)::boolean,
    started_at = sqlc.narg(started_at)::timestamptz,
    ended_at = sqlc.narg(ended_at),
    current_period_starts_at = sqlc.narg(current_period_starts_at),
    current_period_ends_at = sqlc.narg(current_period_ends_at),
    grace_cutoff_at = sqlc.narg(grace_cutoff_at)::timestamptz,
    rail = sqlc.arg(rail),
    psp_id = sqlc.arg(psp_id)::uuid,
    -- An image keeps the stored spelling of the same provider id: only a
    -- provider contact respells it (RespellSubscription).
    rail_subscription_id = CASE WHEN billing.rail_subscription_key(sqlc.arg(rail)::text, NULLIF(sqlc.arg(rail_subscription_id)::text, '')) = subscriptions.rail_subscription_key
        THEN subscriptions.rail_subscription_id ELSE NULLIF(sqlc.arg(rail_subscription_id)::text, '') END,
    payment_method_id = sqlc.narg(payment_method_id),
    end_reason = sqlc.narg(end_reason),
    canceled_at = sqlc.narg(canceled_at),
    deletion_scheduled_at = sqlc.narg(deletion_scheduled_at),
    quantity = sqlc.narg(quantity)::int,
    calendar_anchor_at = sqlc.narg(calendar_anchor_at)::timestamptz,
    tier_group = (SELECT p.tier_group FROM billing.products p WHERE p.merchant_id = subscriptions.merchant_id AND p.id = sqlc.arg(product_id)::uuid FOR SHARE),
    row_version = row_version + 1,
    updated_at = sqlc.arg(updated_at)
WHERE subscriptions.merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid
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

-- name: GetLifecycleSubscriptionByCustomerAndProduct :one
-- NULLS FIRST prioritizes indefinite subscriptions.
SELECT sub.* FROM billing.subscriptions sub
JOIN billing.products target ON target.merchant_id = sub.merchant_id AND target.id = sqlc.arg(product_id)::uuid
LEFT JOIN billing.products existing ON existing.merchant_id = sub.merchant_id AND existing.id = sub.product_id
WHERE sub.merchant_id = sqlc.arg(merchant_id)::uuid AND sub.customer_id = $1
  AND (
      sub.product_id = sqlc.arg(product_id)::uuid
      OR (target.tier_group IS NOT NULL AND COALESCE(sub.tier_group, existing.tier_group) = target.tier_group)
      OR EXISTS (
          SELECT 1 FROM billing.subscription_items si
          LEFT JOIN billing.products ip ON ip.merchant_id = si.merchant_id AND ip.id = si.product_id
          WHERE si.merchant_id = sub.merchant_id AND si.subscription_id = sub.id
            AND si.removed_at IS NULL
            AND (si.product_id = sqlc.arg(product_id)::uuid OR (target.tier_group IS NOT NULL AND COALESCE(si.tier_group, ip.tier_group) = target.tier_group))
      )
  )
  AND sub.status IN ('active', 'past_due')
  AND sub.deleted_at IS NULL
ORDER BY sub.current_period_ends_at DESC NULLS FIRST
LIMIT 1;

-- name: HasActiveSiblingSubscription :one
-- Reports whether the customer already holds another live active sibling
-- subscription covering any product or tier group of subscription_id
-- (checking both primary subscription columns and live subscription_items).
WITH target_cov AS (
    SELECT s.product_id, COALESCE(s.tier_group, p.tier_group) AS tier_group
    FROM billing.subscriptions s
    LEFT JOIN billing.products p ON p.merchant_id = s.merchant_id AND p.id = s.product_id
    WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid
      AND s.id = sqlc.arg(subscription_id)::uuid
      AND s.deleted_at IS NULL
    UNION
    SELECT si.product_id, COALESCE(si.tier_group, p.tier_group) AS tier_group
    FROM billing.subscription_items si
    LEFT JOIN billing.products p ON p.merchant_id = si.merchant_id AND p.id = si.product_id
    WHERE si.merchant_id = sqlc.arg(merchant_id)::uuid
      AND si.subscription_id = sqlc.arg(subscription_id)::uuid
      AND si.removed_at IS NULL
)
SELECT EXISTS (
    SELECT 1
    FROM billing.subscriptions o
    LEFT JOIN billing.products op ON op.merchant_id = o.merchant_id AND op.id = o.product_id
    JOIN target_cov tc ON (
        o.product_id = tc.product_id
        OR (tc.tier_group IS NOT NULL AND COALESCE(o.tier_group, op.tier_group) = tc.tier_group)
    )
    WHERE o.merchant_id = sqlc.arg(merchant_id)::uuid
      AND o.customer_id = sqlc.arg(customer_id)::uuid
      AND o.id <> sqlc.arg(subscription_id)::uuid
      AND o.status = 'active'
      AND o.deleted_at IS NULL
    UNION ALL
    SELECT 1
    FROM billing.subscriptions o
    JOIN billing.subscription_items osi ON osi.merchant_id = o.merchant_id AND osi.subscription_id = o.id AND osi.removed_at IS NULL
    LEFT JOIN billing.products oip ON oip.merchant_id = osi.merchant_id AND oip.id = osi.product_id
    JOIN target_cov tc ON (
        osi.product_id = tc.product_id
        OR (tc.tier_group IS NOT NULL AND COALESCE(osi.tier_group, oip.tier_group) = tc.tier_group)
    )
    WHERE o.merchant_id = sqlc.arg(merchant_id)::uuid
      AND o.customer_id = sqlc.arg(customer_id)::uuid
      AND o.id <> sqlc.arg(subscription_id)::uuid
      AND o.status = 'active'
      AND o.deleted_at IS NULL
)::boolean;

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
FROM ROWS FROM (unnest(sqlc.arg(psp_ids)::uuid[]), unnest(sqlc.arg(rails)::text[]), unnest(sqlc.arg(refs)::text[])) AS r(psp_id, rail, ref)
JOIN billing.subscriptions sub ON sub.merchant_id = sqlc.arg(merchant_id)::uuid AND sub.psp_id = r.psp_id AND sub.rail = r.rail
    AND sub.rail_subscription_key = billing.rail_subscription_key(r.rail, r.ref) AND sub.deleted_at IS NULL;

-- name: RespellSubscription :many
-- The provider's spelling of the row's provider id wins: a webhook naming it
-- by identity rewrites it. No row: already so spelled.
UPDATE billing.subscriptions SET rail_subscription_id = sqlc.arg(rail_subscription_id)::text
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid AND deleted_at IS NULL
  AND rail_subscription_key = billing.rail_subscription_key(rail, sqlc.arg(rail_subscription_id)::text)
  AND rail_subscription_id <> sqlc.arg(rail_subscription_id)::text
RETURNING *;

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
    updated_at = sqlc.arg(now)::timestamptz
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
UPDATE billing.subscriptions SET payment_method_id = NULL, row_version = row_version + 1, updated_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = ANY(sqlc.arg(ids)::uuid[]) AND rail = 'stripe'
  AND psp_id = sqlc.arg(psp_id)::uuid AND payment_method_id = sqlc.arg(payment_method_id)::uuid
  AND deleted_at IS NULL
RETURNING *;

-- One page of a subscription list, newest first; after_at/after_id is the
-- last row of the previous page.
-- name: ListSubscriptionsPage :many
-- Awaiting method mirrors the dunning view: the derived case state or the
-- latest eligible decline of the current renewal, including before a resume.
SELECT sub.* FROM billing.subscriptions sub
LEFT JOIN LATERAL (
    SELECT i.id, i.dunning_wait, i.dunning_resumed_at, i.dunning_declines, i.dunning_transient_declines, i.next_collection_attempt_at
      FROM billing.invoices i
     WHERE (sqlc.narg(dunning_state)::text IS NOT NULL OR sqlc.arg(awaiting_method)::boolean)
       AND sub.status = 'past_due'
       AND i.merchant_id = sub.merchant_id
       AND i.subscription_id = sub.id
       AND i.origin = 'subscription'
       AND i.subscription_bill_kind = 'renewal'
       AND i.collection_owner = sub.collection_policy
       AND i.period_starts_at = sub.current_period_ends_at
       AND i.status = 'open'
     ORDER BY i.created_at, i.id
     LIMIT 1
) dc ON true
WHERE sub.merchant_id = sqlc.arg(merchant_id)::uuid AND (sqlc.narg(customer_id)::uuid IS NULL OR sub.customer_id = sqlc.narg(customer_id)::uuid)
  AND (sqlc.narg(status)::text IS NULL OR sub.status::text = sqlc.narg(status)::text)
  AND (sqlc.narg(dunning_state)::text IS NULL OR (
      sub.status = 'past_due'
      AND billing.derive_dunning_state(
          sub.status, sub.collection_policy, dc.id IS NOT NULL,
          dc.dunning_wait, dc.dunning_resumed_at, dc.dunning_declines, dc.dunning_transient_declines
      ) = sqlc.narg(dunning_state)::text
  ))
  AND (sqlc.narg(end_reason)::text IS NULL OR sub.end_reason::text = sqlc.narg(end_reason)::text)
  AND (sqlc.narg(price_id)::uuid IS NULL OR sub.price_id = sqlc.narg(price_id)::uuid)
  AND (sqlc.narg(rail)::text IS NULL OR sub.rail = sqlc.narg(rail)::text)
  AND (sqlc.narg(created_after)::timestamptz IS NULL OR sub.created_at >= sqlc.narg(created_after)::timestamptz)
  AND (sqlc.narg(created_before)::timestamptz IS NULL OR sub.created_at <= sqlc.narg(created_before)::timestamptz)
  AND (sqlc.narg(canceled_after)::timestamptz IS NULL OR sub.canceled_at >= sqlc.narg(canceled_after)::timestamptz)
  AND (sqlc.narg(canceled_before)::timestamptz IS NULL OR sub.canceled_at <= sqlc.narg(canceled_before)::timestamptz)
  AND (sqlc.narg(expires_before)::timestamptz IS NULL OR sub.current_period_ends_at <= sqlc.narg(expires_before)::timestamptz)
  AND (sqlc.narg(renewing_from)::timestamptz IS NULL OR (
      sub.status = 'active' AND NOT sub.cancel_at_period_end
      AND sub.current_period_ends_at >= sqlc.narg(renewing_from)::timestamptz
  ))
  AND CASE
      WHEN NOT sqlc.arg(awaiting_method)::boolean THEN true
      WHEN sub.status <> 'past_due' THEN false
      WHEN billing.derive_dunning_state(
          sub.status, sub.collection_policy, dc.id IS NOT NULL,
          dc.dunning_wait, dc.dunning_resumed_at, dc.dunning_declines, dc.dunning_transient_declines
      ) = 'awaiting_method' THEN true
      WHEN dc.next_collection_attempt_at IS NULL OR (
          dc.dunning_resumed_at IS NOT NULL AND dc.dunning_declines + dc.dunning_transient_declines = 0
      ) THEN (
          SELECT pa.action
          FROM billing.payment_attempts pa
          WHERE pa.merchant_id = sub.merchant_id AND pa.subscription_id = sub.id
            AND pa.renewal_due_at = sub.current_period_ends_at AND pa.outcome <> 'approved'
            AND NOT (pa.owner = 'engine' AND pa.rail = 'nmi' AND pa.response_code IN ('410', '411', '440', '441', '460'))
          ORDER BY pa.attempted_at DESC, pa.id DESC
          LIMIT 1
      ) = 'fix_payment_method'
      ELSE false
  END
  AND (NOT sqlc.arg(dunning)::boolean OR sub.status = 'past_due')
  AND (sqlc.narg(product_id)::uuid IS NULL OR sub.product_id = sqlc.narg(product_id)::uuid)
  AND (sqlc.narg(started_after)::timestamptz IS NULL OR sub.started_at >= sqlc.narg(started_after)::timestamptz)
  AND (sqlc.narg(started_before)::timestamptz IS NULL OR sub.started_at <= sqlc.narg(started_before)::timestamptz)
  AND (sqlc.narg(cancel_at_period_end)::boolean IS NULL OR sub.cancel_at_period_end = sqlc.narg(cancel_at_period_end)::boolean)
  AND (sqlc.narg(after_at)::timestamptz IS NULL OR (sub.created_at, sub.id) < (sqlc.narg(after_at)::timestamptz, sqlc.narg(after_id)::uuid))
  AND (sqlc.narg(ids)::uuid[] IS NULL OR sub.id = ANY(sqlc.narg(ids)::uuid[]))
  AND sub.deleted_at IS NULL
ORDER BY sub.created_at DESC, sub.id DESC
LIMIT sqlc.arg(row_limit)::int;

-- name: ListSubscriptionsPageByPeriodEnd :many
-- The subscriptions with a current period, the soonest end first.
SELECT sub.* FROM billing.subscriptions sub
LEFT JOIN LATERAL (
    SELECT i.id, i.dunning_wait, i.dunning_resumed_at, i.dunning_declines, i.dunning_transient_declines, i.next_collection_attempt_at
      FROM billing.invoices i
     WHERE (sqlc.narg(dunning_state)::text IS NOT NULL OR sqlc.arg(awaiting_method)::boolean)
       AND sub.status = 'past_due'
       AND i.merchant_id = sub.merchant_id
       AND i.subscription_id = sub.id
       AND i.origin = 'subscription'
       AND i.subscription_bill_kind = 'renewal'
       AND i.collection_owner = sub.collection_policy
       AND i.period_starts_at = sub.current_period_ends_at
       AND i.status = 'open'
     ORDER BY i.created_at, i.id
     LIMIT 1
) dc ON true
WHERE sub.merchant_id = sqlc.arg(merchant_id)::uuid AND (sqlc.narg(customer_id)::uuid IS NULL OR sub.customer_id = sqlc.narg(customer_id)::uuid)
  AND (sqlc.narg(status)::text IS NULL OR sub.status::text = sqlc.narg(status)::text)
  AND (sqlc.narg(dunning_state)::text IS NULL OR (
      sub.status = 'past_due'
      AND billing.derive_dunning_state(
          sub.status, sub.collection_policy, dc.id IS NOT NULL,
          dc.dunning_wait, dc.dunning_resumed_at, dc.dunning_declines, dc.dunning_transient_declines
      ) = sqlc.narg(dunning_state)::text
  ))
  AND (sqlc.narg(end_reason)::text IS NULL OR sub.end_reason::text = sqlc.narg(end_reason)::text)
  AND (sqlc.narg(price_id)::uuid IS NULL OR sub.price_id = sqlc.narg(price_id)::uuid)
  AND (sqlc.narg(rail)::text IS NULL OR sub.rail = sqlc.narg(rail)::text)
  AND (sqlc.narg(created_after)::timestamptz IS NULL OR sub.created_at >= sqlc.narg(created_after)::timestamptz)
  AND (sqlc.narg(created_before)::timestamptz IS NULL OR sub.created_at <= sqlc.narg(created_before)::timestamptz)
  AND (sqlc.narg(canceled_after)::timestamptz IS NULL OR sub.canceled_at >= sqlc.narg(canceled_after)::timestamptz)
  AND (sqlc.narg(canceled_before)::timestamptz IS NULL OR sub.canceled_at <= sqlc.narg(canceled_before)::timestamptz)
  AND (sqlc.narg(expires_before)::timestamptz IS NULL OR sub.current_period_ends_at <= sqlc.narg(expires_before)::timestamptz)
  AND (sqlc.narg(renewing_from)::timestamptz IS NULL OR (
      sub.status = 'active' AND NOT sub.cancel_at_period_end
      AND sub.current_period_ends_at >= sqlc.narg(renewing_from)::timestamptz
  ))
  AND CASE
      WHEN NOT sqlc.arg(awaiting_method)::boolean THEN true
      WHEN sub.status <> 'past_due' THEN false
      WHEN billing.derive_dunning_state(
          sub.status, sub.collection_policy, dc.id IS NOT NULL,
          dc.dunning_wait, dc.dunning_resumed_at, dc.dunning_declines, dc.dunning_transient_declines
      ) = 'awaiting_method' THEN true
      WHEN dc.next_collection_attempt_at IS NULL OR (
          dc.dunning_resumed_at IS NOT NULL AND dc.dunning_declines + dc.dunning_transient_declines = 0
      ) THEN (
          SELECT pa.action
          FROM billing.payment_attempts pa
          WHERE pa.merchant_id = sub.merchant_id AND pa.subscription_id = sub.id
            AND pa.renewal_due_at = sub.current_period_ends_at AND pa.outcome <> 'approved'
            AND NOT (pa.owner = 'engine' AND pa.rail = 'nmi' AND pa.response_code IN ('410', '411', '440', '441', '460'))
          ORDER BY pa.attempted_at DESC, pa.id DESC
          LIMIT 1
      ) = 'fix_payment_method'
      ELSE false
  END
  AND (NOT sqlc.arg(dunning)::boolean OR sub.status = 'past_due')
  AND (sqlc.narg(product_id)::uuid IS NULL OR sub.product_id = sqlc.narg(product_id)::uuid)
  AND (sqlc.narg(started_after)::timestamptz IS NULL OR sub.started_at >= sqlc.narg(started_after)::timestamptz)
  AND (sqlc.narg(started_before)::timestamptz IS NULL OR sub.started_at <= sqlc.narg(started_before)::timestamptz)
  AND (sqlc.narg(cancel_at_period_end)::boolean IS NULL OR sub.cancel_at_period_end = sqlc.narg(cancel_at_period_end)::boolean)
  AND sub.current_period_ends_at IS NOT NULL
  AND (sqlc.narg(after_at)::timestamptz IS NULL OR (sub.current_period_ends_at, sub.id) > (sqlc.narg(after_at)::timestamptz, sqlc.narg(after_id)::uuid))
  AND (sqlc.narg(ids)::uuid[] IS NULL OR sub.id = ANY(sqlc.narg(ids)::uuid[]))
  AND sub.deleted_at IS NULL
ORDER BY sub.current_period_ends_at, sub.id
LIMIT sqlc.arg(row_limit)::int;

-- name: ListSubscriptionsPageByCanceledAt :many
-- The canceled subscriptions, the latest cancellation first.
SELECT sub.* FROM billing.subscriptions sub
LEFT JOIN LATERAL (
    SELECT i.id, i.dunning_wait, i.dunning_resumed_at, i.dunning_declines, i.dunning_transient_declines, i.next_collection_attempt_at
      FROM billing.invoices i
     WHERE (sqlc.narg(dunning_state)::text IS NOT NULL OR sqlc.arg(awaiting_method)::boolean)
       AND sub.status = 'past_due'
       AND i.merchant_id = sub.merchant_id
       AND i.subscription_id = sub.id
       AND i.origin = 'subscription'
       AND i.subscription_bill_kind = 'renewal'
       AND i.collection_owner = sub.collection_policy
       AND i.period_starts_at = sub.current_period_ends_at
       AND i.status = 'open'
     ORDER BY i.created_at, i.id
     LIMIT 1
) dc ON true
WHERE sub.merchant_id = sqlc.arg(merchant_id)::uuid AND (sqlc.narg(customer_id)::uuid IS NULL OR sub.customer_id = sqlc.narg(customer_id)::uuid)
  AND (sqlc.narg(status)::text IS NULL OR sub.status::text = sqlc.narg(status)::text)
  AND (sqlc.narg(dunning_state)::text IS NULL OR (
      sub.status = 'past_due'
      AND billing.derive_dunning_state(
          sub.status, sub.collection_policy, dc.id IS NOT NULL,
          dc.dunning_wait, dc.dunning_resumed_at, dc.dunning_declines, dc.dunning_transient_declines
      ) = sqlc.narg(dunning_state)::text
  ))
  AND (sqlc.narg(end_reason)::text IS NULL OR sub.end_reason::text = sqlc.narg(end_reason)::text)
  AND (sqlc.narg(price_id)::uuid IS NULL OR sub.price_id = sqlc.narg(price_id)::uuid)
  AND (sqlc.narg(rail)::text IS NULL OR sub.rail = sqlc.narg(rail)::text)
  AND (sqlc.narg(created_after)::timestamptz IS NULL OR sub.created_at >= sqlc.narg(created_after)::timestamptz)
  AND (sqlc.narg(created_before)::timestamptz IS NULL OR sub.created_at <= sqlc.narg(created_before)::timestamptz)
  AND (sqlc.narg(canceled_after)::timestamptz IS NULL OR sub.canceled_at >= sqlc.narg(canceled_after)::timestamptz)
  AND (sqlc.narg(canceled_before)::timestamptz IS NULL OR sub.canceled_at <= sqlc.narg(canceled_before)::timestamptz)
  AND (sqlc.narg(expires_before)::timestamptz IS NULL OR sub.current_period_ends_at <= sqlc.narg(expires_before)::timestamptz)
  AND (sqlc.narg(renewing_from)::timestamptz IS NULL OR (
      sub.status = 'active' AND NOT sub.cancel_at_period_end
      AND sub.current_period_ends_at >= sqlc.narg(renewing_from)::timestamptz
  ))
  AND CASE
      WHEN NOT sqlc.arg(awaiting_method)::boolean THEN true
      WHEN sub.status <> 'past_due' THEN false
      WHEN billing.derive_dunning_state(
          sub.status, sub.collection_policy, dc.id IS NOT NULL,
          dc.dunning_wait, dc.dunning_resumed_at, dc.dunning_declines, dc.dunning_transient_declines
      ) = 'awaiting_method' THEN true
      WHEN dc.next_collection_attempt_at IS NULL OR (
          dc.dunning_resumed_at IS NOT NULL AND dc.dunning_declines + dc.dunning_transient_declines = 0
      ) THEN (
          SELECT pa.action
          FROM billing.payment_attempts pa
          WHERE pa.merchant_id = sub.merchant_id AND pa.subscription_id = sub.id
            AND pa.renewal_due_at = sub.current_period_ends_at AND pa.outcome <> 'approved'
            AND NOT (pa.owner = 'engine' AND pa.rail = 'nmi' AND pa.response_code IN ('410', '411', '440', '441', '460'))
          ORDER BY pa.attempted_at DESC, pa.id DESC
          LIMIT 1
      ) = 'fix_payment_method'
      ELSE false
  END
  AND (NOT sqlc.arg(dunning)::boolean OR sub.status = 'past_due')
  AND (sqlc.narg(product_id)::uuid IS NULL OR sub.product_id = sqlc.narg(product_id)::uuid)
  AND (sqlc.narg(started_after)::timestamptz IS NULL OR sub.started_at >= sqlc.narg(started_after)::timestamptz)
  AND (sqlc.narg(started_before)::timestamptz IS NULL OR sub.started_at <= sqlc.narg(started_before)::timestamptz)
  AND (sqlc.narg(cancel_at_period_end)::boolean IS NULL OR sub.cancel_at_period_end = sqlc.narg(cancel_at_period_end)::boolean)
  AND sub.canceled_at IS NOT NULL
  AND (sqlc.narg(after_at)::timestamptz IS NULL OR (sub.canceled_at, sub.id) < (sqlc.narg(after_at)::timestamptz, sqlc.narg(after_id)::uuid))
  AND (sqlc.narg(ids)::uuid[] IS NULL OR sub.id = ANY(sqlc.narg(ids)::uuid[]))
  AND sub.deleted_at IS NULL
ORDER BY sub.canceled_at DESC, sub.id DESC
LIMIT sqlc.arg(row_limit)::int;

-- name: ListSubscriptionsPageByStart :many
-- The latest start first, with rows whose start was never dated placed last
-- (ordered by created_at DESC, id DESC) so imported ended rows without a start
-- date never bury active subscriptions.
SELECT sub.* FROM billing.subscriptions sub
LEFT JOIN LATERAL (
    SELECT i.id, i.dunning_wait, i.dunning_resumed_at, i.dunning_declines, i.dunning_transient_declines, i.next_collection_attempt_at
      FROM billing.invoices i
     WHERE (sqlc.narg(dunning_state)::text IS NOT NULL OR sqlc.arg(awaiting_method)::boolean)
       AND sub.status = 'past_due'
       AND i.merchant_id = sub.merchant_id
       AND i.subscription_id = sub.id
       AND i.origin = 'subscription'
       AND i.subscription_bill_kind = 'renewal'
       AND i.collection_owner = sub.collection_policy
       AND i.period_starts_at = sub.current_period_ends_at
       AND i.status = 'open'
     ORDER BY i.created_at, i.id
     LIMIT 1
) dc ON true
WHERE sub.merchant_id = sqlc.arg(merchant_id)::uuid AND (sqlc.narg(customer_id)::uuid IS NULL OR sub.customer_id = sqlc.narg(customer_id)::uuid)
  AND (sqlc.narg(status)::text IS NULL OR sub.status::text = sqlc.narg(status)::text)
  AND (sqlc.narg(dunning_state)::text IS NULL OR (
      sub.status = 'past_due'
      AND billing.derive_dunning_state(
          sub.status, sub.collection_policy, dc.id IS NOT NULL,
          dc.dunning_wait, dc.dunning_resumed_at, dc.dunning_declines, dc.dunning_transient_declines
      ) = sqlc.narg(dunning_state)::text
  ))
  AND (sqlc.narg(end_reason)::text IS NULL OR sub.end_reason::text = sqlc.narg(end_reason)::text)
  AND (sqlc.narg(price_id)::uuid IS NULL OR sub.price_id = sqlc.narg(price_id)::uuid)
  AND (sqlc.narg(rail)::text IS NULL OR sub.rail = sqlc.narg(rail)::text)
  AND (sqlc.narg(created_after)::timestamptz IS NULL OR sub.created_at >= sqlc.narg(created_after)::timestamptz)
  AND (sqlc.narg(created_before)::timestamptz IS NULL OR sub.created_at <= sqlc.narg(created_before)::timestamptz)
  AND (sqlc.narg(canceled_after)::timestamptz IS NULL OR sub.canceled_at >= sqlc.narg(canceled_after)::timestamptz)
  AND (sqlc.narg(canceled_before)::timestamptz IS NULL OR sub.canceled_at <= sqlc.narg(canceled_before)::timestamptz)
  AND (sqlc.narg(expires_before)::timestamptz IS NULL OR sub.current_period_ends_at <= sqlc.narg(expires_before)::timestamptz)
  AND (sqlc.narg(renewing_from)::timestamptz IS NULL OR (
      sub.status = 'active' AND NOT sub.cancel_at_period_end
      AND sub.current_period_ends_at >= sqlc.narg(renewing_from)::timestamptz
  ))
  AND CASE
      WHEN NOT sqlc.arg(awaiting_method)::boolean THEN true
      WHEN sub.status <> 'past_due' THEN false
      WHEN billing.derive_dunning_state(
          sub.status, sub.collection_policy, dc.id IS NOT NULL,
          dc.dunning_wait, dc.dunning_resumed_at, dc.dunning_declines, dc.dunning_transient_declines
      ) = 'awaiting_method' THEN true
      WHEN dc.next_collection_attempt_at IS NULL OR (
          dc.dunning_resumed_at IS NOT NULL AND dc.dunning_declines + dc.dunning_transient_declines = 0
      ) THEN (
          SELECT pa.action
          FROM billing.payment_attempts pa
          WHERE pa.merchant_id = sub.merchant_id AND pa.subscription_id = sub.id
            AND pa.renewal_due_at = sub.current_period_ends_at AND pa.outcome <> 'approved'
            AND NOT (pa.owner = 'engine' AND pa.rail = 'nmi' AND pa.response_code IN ('410', '411', '440', '441', '460'))
          ORDER BY pa.attempted_at DESC, pa.id DESC
          LIMIT 1
      ) = 'fix_payment_method'
      ELSE false
  END
  AND (NOT sqlc.arg(dunning)::boolean OR sub.status = 'past_due')
  AND (sqlc.narg(product_id)::uuid IS NULL OR sub.product_id = sqlc.narg(product_id)::uuid)
  AND (sqlc.narg(started_after)::timestamptz IS NULL OR sub.started_at >= sqlc.narg(started_after)::timestamptz)
  AND (sqlc.narg(started_before)::timestamptz IS NULL OR sub.started_at <= sqlc.narg(started_before)::timestamptz)
  AND (sqlc.narg(cancel_at_period_end)::boolean IS NULL OR sub.cancel_at_period_end = sqlc.narg(cancel_at_period_end)::boolean)
  AND (
      sqlc.narg(after_id)::uuid IS NULL
      OR (
          sqlc.narg(after_started_at)::timestamptz IS NOT NULL
          AND (
              sub.started_at IS NULL
              OR (sub.started_at, sub.created_at, sub.id) < (
                  sqlc.narg(after_started_at)::timestamptz,
                  sqlc.narg(after_created_at)::timestamptz,
                  sqlc.narg(after_id)::uuid
              )
          )
      )
      OR (
          sqlc.narg(after_started_at)::timestamptz IS NULL
          AND sub.started_at IS NULL
          AND (sub.created_at, sub.id) < (
              sqlc.narg(after_created_at)::timestamptz,
              sqlc.narg(after_id)::uuid
          )
      )
  )
  AND (sqlc.narg(ids)::uuid[] IS NULL OR sub.id = ANY(sqlc.narg(ids)::uuid[]))
  AND sub.deleted_at IS NULL
ORDER BY sub.started_at DESC NULLS LAST, sub.created_at DESC, sub.id DESC
LIMIT sqlc.arg(row_limit)::int;

-- name: ListSubscriptionsPaidByMethods :many
-- The subscriptions the cards pay, with their product: as their own card, or
-- as the customer's default they follow.
SELECT sqlc.embed(sub), sqlc.embed(p), pm.id AS paid_by
FROM billing.payment_methods pm
JOIN billing.subscriptions sub ON sub.merchant_id = pm.merchant_id AND sub.customer_id = pm.customer_id
JOIN billing.products p ON p.merchant_id = sub.merchant_id AND p.id = sub.product_id
LEFT JOIN billing.customers cu ON cu.merchant_id = sub.merchant_id AND cu.id = sub.customer_id AND sub.payment_method_id IS NULL AND sub.price_id IS NOT NULL AND sub.card_subscription
WHERE pm.merchant_id = sqlc.arg(merchant_id)::uuid AND pm.id = ANY(sqlc.arg(payment_method_ids)::uuid[])
  AND sub.deleted_at IS NULL
  AND COALESCE(sub.payment_method_id, cu.default_payment_method_id) = pm.id;

-- name: ResolveSubscriptionPaymentMethodID :one
-- The card a subscription with these facts charges: its own, else the default
-- a priced card subscription follows.
SELECT pm.id AS payment_method_id
FROM (SELECT 1) one
LEFT JOIN billing.customers cu ON cu.merchant_id = sqlc.arg(merchant_id)::uuid AND cu.id = sqlc.arg(customer_id)::uuid
  AND sqlc.narg(own_payment_method_id)::uuid IS NULL AND sqlc.narg(price_id)::uuid IS NOT NULL AND sqlc.arg(card_subscription)::boolean
LEFT JOIN billing.payment_methods pm ON pm.merchant_id = sqlc.arg(merchant_id)::uuid AND pm.id = COALESCE(sqlc.narg(own_payment_method_id)::uuid, cu.default_payment_method_id);

-- name: ListSubscriptionsFollowingDefault :many
-- A customer's card subscriptions that follow their default card and still
-- use it: live ones, and canceled ones whose recurring agreement a resume
-- would charge under. Locked for the move, in id order.
SELECT s.* FROM billing.subscriptions s
WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid AND s.customer_id = sqlc.arg(customer_id)::uuid
  AND s.payment_method_id IS NULL AND s.price_id IS NOT NULL AND s.card_subscription
  AND s.deleted_at IS NULL
  AND (s.status IN ('active', 'past_due')
       OR EXISTS (SELECT 1 FROM billing.mandates m
                  WHERE m.merchant_id = s.merchant_id AND m.subscription_id = s.id
                    AND m.kind = 'recurring' AND m.status IN ('active', 'requires_reconsent')))
ORDER BY s.id
FOR NO KEY UPDATE OF s;

-- name: ListDefaultFollowerRoutes :many
-- The prices and rails of a customer's OpenRails-run subscriptions that
-- ListSubscriptionsFollowingDefault returns, unlocked: a default change reads
-- their routing before its transaction.
SELECT DISTINCT s.price_id::uuid AS price_id, s.rail
FROM billing.subscriptions s
WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid AND s.customer_id = sqlc.arg(customer_id)::uuid
  AND s.payment_method_id IS NULL AND s.price_id IS NOT NULL AND s.collection_policy = 'engine'
  AND s.deleted_at IS NULL
  AND (s.status IN ('active', 'past_due')
       OR EXISTS (SELECT 1 FROM billing.mandates m
                  WHERE m.merchant_id = s.merchant_id AND m.subscription_id = s.id
                    AND m.kind = 'recurring' AND m.status IN ('active', 'requires_reconsent')));

-- name: ListDueDunningMerchants :many
-- CROSS-MERCHANT: the merchants with due dunning work (ListDueDunningSubscriptions),
-- each branch on its own partial index: a dunning case's retry or a held
-- renewal's re-send due on its renewal invoice, an engine renewal due that
-- nothing schedules (no open renewal invoice yet, or one charged
-- automatically with neither a next attempt nor a wait: an attempt that
-- moved no money, released), and a dunning wait that has ended.
SELECT d.merchant_id
FROM (
    SELECT i.merchant_id
      FROM billing.invoices i
      JOIN billing.subscriptions s ON s.merchant_id = i.merchant_id AND s.id = i.subscription_id
     WHERE i.status = 'open' AND i.payment_status <> 'processing'
       AND i.next_collection_attempt_at <= sqlc.arg(now)::timestamptz
       AND i.origin = 'subscription' AND i.subscription_bill_kind = 'renewal' AND i.collection_owner = s.collection_policy
       AND i.period_starts_at = s.current_period_ends_at
       AND s.deleted_at IS NULL AND NOT s.cancel_at_period_end AND s.status IN ('active', 'past_due') AND s.rail = ANY(sqlc.arg(rails)::text[])
       AND (s.collection_policy = 'nmi_schedule' OR (sqlc.arg(include_engine)::boolean AND s.collection_policy = 'engine'))
       AND NOT EXISTS (
             SELECT 1 FROM billing.actions p
              WHERE p.merchant_id = s.merchant_id AND p.subscription_id = s.id
                AND p.intent_type IN ('subscription_collection', 'manual_rebill')
                AND p.status IN ('pending', 'in_flight', 'unknown_needs_verify', 'failed_retryable'))
       AND (s.collection_policy = 'engine'
            OR NOT EXISTS (SELECT 1 FROM billing.psp_sync_state f WHERE f.merchant_id = s.merchant_id AND f.psp_id = s.psp_id AND f.stale_since IS NOT NULL))
    UNION ALL
    SELECT s.merchant_id
      FROM billing.subscriptions s
     WHERE sqlc.arg(include_engine)::boolean
       AND s.collection_policy = 'engine' AND NOT s.consolidate_with_usage AND NOT s.cancel_at_period_end AND s.status IN ('active', 'past_due') AND s.deleted_at IS NULL
       AND s.current_period_ends_at <= sqlc.arg(now)::timestamptz
       AND s.rail = ANY(sqlc.arg(rails)::text[])
       AND NOT EXISTS (
             SELECT 1 FROM billing.invoices i
              WHERE i.merchant_id = s.merchant_id AND i.subscription_id = s.id AND i.origin = 'subscription'
                AND i.collection_owner = 'engine' AND i.subscription_bill_kind = 'renewal'
                AND i.period_starts_at = s.current_period_ends_at AND i.status = 'open'
                AND (i.next_collection_attempt_at IS NOT NULL OR i.dunning_wait IS NOT NULL OR i.collection_method <> 'charge_automatically'))
       AND NOT EXISTS (
             SELECT 1 FROM billing.actions p
              WHERE p.merchant_id = s.merchant_id AND p.subscription_id = s.id
                AND p.intent_type = 'subscription_collection'
                AND (p.status IN ('pending', 'in_flight', 'unknown_needs_verify', 'failed_retryable')
                     OR (p.origin = 'system' AND (p.status = 'discarded'
                         OR (p.status = 'failed_terminal' AND p.result_evidence->>'not_executed_code' = 'renewal_elapsed'))
                         AND (p.payload->>'previous_period_end')::timestamptz = s.current_period_ends_at)))
    UNION ALL
    SELECT i.merchant_id
      FROM billing.invoices i
      JOIN billing.subscriptions s ON s.merchant_id = i.merchant_id AND s.id = i.subscription_id
     WHERE i.status = 'open' AND i.dunning_ends_at <= sqlc.arg(now)::timestamptz
       AND i.origin = 'subscription' AND i.subscription_bill_kind = 'renewal' AND i.collection_owner = s.collection_policy
       AND i.period_starts_at = s.current_period_ends_at
       AND s.deleted_at IS NULL AND NOT s.cancel_at_period_end AND s.status = 'past_due' AND s.rail = ANY(sqlc.arg(rails)::text[])
       AND (s.collection_policy = 'nmi_schedule' OR (sqlc.arg(include_engine)::boolean AND s.collection_policy = 'engine'))
       AND (i.dunning_wait <> 'provider'
            OR NOT EXISTS (SELECT 1 FROM billing.psp_sync_state f WHERE f.merchant_id = s.merchant_id AND f.psp_id = s.psp_id AND f.stale_since IS NOT NULL))
) d
WHERE d.merchant_id > sqlc.arg(after_merchant_id)::uuid
GROUP BY d.merchant_id
ORDER BY d.merchant_id
LIMIT sqlc.arg(merchant_limit)::int;

-- name: ListDueDunningSubscriptions :many
-- One merchant's due dunning work (ListDueDunningMerchants's branches), with
-- each row's due instant: its case invoice's next attempt, the end of its
-- dunning wait, or for an engine renewal nothing schedules its period's end. A renewal awaiting a card with no invoice yet (a paid
-- enrollment whose card was not stored) is admitted at its period's end like
-- any other: the unusable card opens its invoice waiting for one. Most overdue
-- first, a page after the (due instant, id) cursor: a row the pass left due is
-- behind the cursor, so it never hides later due work.
WITH candidates AS MATERIALIZED (
    SELECT d.subscription_id
    FROM (
        SELECT i.subscription_id
          FROM billing.invoices i
         WHERE i.merchant_id = sqlc.arg(merchant_id)::uuid
           AND i.status = 'open' AND i.payment_status <> 'processing'
           AND i.next_collection_attempt_at <= sqlc.arg(now)::timestamptz
           AND i.origin = 'subscription' AND i.subscription_bill_kind = 'renewal'
           AND i.subscription_id IS NOT NULL
           AND (i.collection_owner = 'nmi_schedule' OR (sqlc.arg(include_engine)::boolean AND i.collection_owner = 'engine'))
        UNION ALL
        SELECT s.id AS subscription_id
          FROM billing.subscriptions s
         WHERE sqlc.arg(include_engine)::boolean
           AND s.merchant_id = sqlc.arg(merchant_id)::uuid
           AND s.collection_policy = 'engine' AND NOT s.consolidate_with_usage AND NOT s.cancel_at_period_end AND s.status IN ('active', 'past_due') AND s.deleted_at IS NULL
           AND s.current_period_ends_at <= sqlc.arg(now)::timestamptz
           AND s.rail = ANY(sqlc.arg(rails)::text[])
           AND NOT EXISTS (
                 SELECT 1 FROM billing.invoices i
                  WHERE i.merchant_id = s.merchant_id AND i.subscription_id = s.id AND i.origin = 'subscription'
                    AND i.collection_owner = 'engine' AND i.subscription_bill_kind = 'renewal'
                    AND i.period_starts_at = s.current_period_ends_at AND i.status = 'open'
                    AND (i.next_collection_attempt_at IS NOT NULL OR i.dunning_wait IS NOT NULL OR i.collection_method <> 'charge_automatically'))
        UNION ALL
        SELECT i.subscription_id
          FROM billing.invoices i
         WHERE i.merchant_id = sqlc.arg(merchant_id)::uuid
           AND i.status = 'open' AND i.dunning_ends_at <= sqlc.arg(now)::timestamptz
           AND i.origin = 'subscription' AND i.subscription_bill_kind = 'renewal'
           AND i.subscription_id IS NOT NULL
           AND (i.collection_owner = 'nmi_schedule' OR (sqlc.arg(include_engine)::boolean AND i.collection_owner = 'engine'))
    ) d
    GROUP BY d.subscription_id
)
SELECT sqlc.embed(sub), due.at::timestamptz AS due_at
FROM candidates cand
JOIN billing.subscriptions sub ON sub.merchant_id = sqlc.arg(merchant_id)::uuid AND sub.id = cand.subscription_id
LEFT JOIN LATERAL (
    SELECT i.next_collection_attempt_at, i.dunning_wait, i.dunning_ends_at, i.collection_method, i.payment_status
      FROM billing.invoices i
     WHERE i.merchant_id = sub.merchant_id AND i.subscription_id = sub.id AND i.origin = 'subscription'
       AND i.subscription_bill_kind = 'renewal' AND i.collection_owner = sub.collection_policy
       AND i.period_starts_at = sub.current_period_ends_at AND i.status = 'open'
     ORDER BY i.created_at, i.id
     LIMIT 1) c ON true
CROSS JOIN LATERAL (
    SELECT CASE WHEN c.dunning_wait IS NOT NULL THEN c.dunning_ends_at
                WHEN c.next_collection_attempt_at IS NOT NULL THEN c.next_collection_attempt_at
                ELSE sub.current_period_ends_at END AS at) due
WHERE sub.merchant_id = sqlc.arg(merchant_id)::uuid AND sub.deleted_at IS NULL AND NOT sub.cancel_at_period_end
  AND sub.rail = ANY(sqlc.arg(rails)::text[])
  AND (sub.collection_policy = 'nmi_schedule' OR (sqlc.arg(include_engine)::boolean AND sub.collection_policy = 'engine'))
  AND due.at <= sqlc.arg(now)::timestamptz
  AND (
        -- A case's retry or a held renewal's re-send.
        (c.next_collection_attempt_at IS NOT NULL AND c.payment_status <> 'processing' AND sub.status IN ('active', 'past_due')
         AND NOT EXISTS (SELECT 1 FROM billing.actions p WHERE p.merchant_id = sub.merchant_id AND p.subscription_id = sub.id
                           AND p.intent_type IN ('subscription_collection', 'manual_rebill')
                           AND p.status IN ('pending', 'in_flight', 'unknown_needs_verify', 'failed_retryable'))
         AND (sub.collection_policy = 'engine'
              OR NOT EXISTS (SELECT 1 FROM billing.psp_sync_state f WHERE f.merchant_id = sub.merchant_id AND f.psp_id = sub.psp_id AND f.stale_since IS NOT NULL)))
        -- An engine renewal due that nothing schedules: no open renewal
        -- invoice, or one charged automatically with no next attempt or wait.
     OR (c.dunning_wait IS NULL AND c.next_collection_attempt_at IS NULL AND COALESCE(c.collection_method, 'charge_automatically') = 'charge_automatically'
         AND sub.collection_policy = 'engine' AND NOT sub.consolidate_with_usage AND sub.status IN ('active', 'past_due')
         AND NOT EXISTS (SELECT 1 FROM billing.actions p WHERE p.merchant_id = sub.merchant_id AND p.subscription_id = sub.id
                           AND p.intent_type = 'subscription_collection'
                           AND (p.status IN ('pending', 'in_flight', 'unknown_needs_verify', 'failed_retryable')
                                OR (p.origin = 'system' AND (p.status = 'discarded'
                                    OR (p.status = 'failed_terminal' AND p.result_evidence->>'not_executed_code' = 'renewal_elapsed'))
                                    AND (p.payload->>'previous_period_end')::timestamptz = sub.current_period_ends_at))))
        -- A dunning wait that has ended.
     OR (c.dunning_wait IS NOT NULL AND sub.status = 'past_due'
         AND (c.dunning_wait <> 'provider'
              OR NOT EXISTS (SELECT 1 FROM billing.psp_sync_state f WHERE f.merchant_id = sub.merchant_id AND f.psp_id = sub.psp_id AND f.stale_since IS NOT NULL)))
  )
  AND (sqlc.narg(after_due_at)::timestamptz IS NULL
       OR (due.at, sub.id) > (sqlc.narg(after_due_at)::timestamptz, sqlc.arg(after_id)::uuid))
ORDER BY due.at, sub.id
LIMIT sqlc.arg(row_limit)::int;

-- name: CountPriceCohort :many
-- A preview of a price migration: the prices' subscribers still billing (or
-- still being dunned), grouped by what decides each one's move.
SELECT sub.price_id, sub.rail, sub.collection_policy, sub.psp_id, (sub.rail_subscription_id IS NOT NULL)::boolean AS has_rail_reference,
       EXISTS (
           SELECT 1 FROM billing.subscription_items si
           WHERE si.merchant_id = sub.merchant_id
             AND si.subscription_id = sub.id
             AND NOT si.is_primary
             AND si.removed_at IS NULL
             AND NOT si.pending_remove
       )::boolean AS has_live_addons,
       count(*) AS subscriptions
FROM billing.subscriptions sub
WHERE sub.merchant_id = sqlc.arg(merchant_id)::uuid AND sub.price_id = ANY(sqlc.arg(price_ids)::uuid[])
  AND sub.status IN ('active', 'past_due')
  AND (sub.collection_policy = 'engine' OR sub.provider_read_at IS NOT NULL OR sub.current_period_ends_at IS NOT NULL)
  AND NOT EXISTS (SELECT 1 FROM billing.psp_reads pr WHERE pr.merchant_id = sub.merchant_id AND pr.subscription_id = sub.id AND 'unverified' = ANY(pr.reasons))
  AND NOT sub.cancel_at_period_end
  AND sub.deleted_at IS NULL
GROUP BY 1, 2, 3, 4, 5, 6;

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
-- card set, on its case invoice), and those awaiting a card
-- (subscriptions.WakeForReplacedMethod).
SELECT s.id FROM billing.payment_methods pm
JOIN billing.subscriptions s ON s.merchant_id = pm.merchant_id AND s.customer_id = pm.customer_id
LEFT JOIN LATERAL (
    SELECT i.id, i.next_collection_attempt_at, i.dunning_advised_at, i.dunning_wait
      FROM billing.invoices i
     WHERE i.merchant_id = s.merchant_id AND i.subscription_id = s.id AND i.origin = 'subscription'
       AND i.subscription_bill_kind = 'renewal' AND i.collection_owner = s.collection_policy
       AND i.period_starts_at = s.current_period_ends_at AND i.status = 'open'
     ORDER BY i.created_at, i.id
     LIMIT 1) c ON true
LEFT JOIN billing.customers cu ON cu.merchant_id = s.merchant_id AND cu.id = s.customer_id AND s.payment_method_id IS NULL AND s.price_id IS NOT NULL AND s.card_subscription
WHERE pm.merchant_id = sqlc.arg(merchant_id)::uuid AND pm.id = sqlc.arg(payment_method_id)::uuid
  AND COALESCE(s.payment_method_id, cu.default_payment_method_id) = pm.id
  AND s.collection_policy IN ('engine', 'nmi_schedule')
  AND s.status = 'past_due' AND (c.dunning_wait = 'payment_method'
       OR (c.id IS NULL AND s.collection_policy = 'engine')
       OR c.next_collection_attempt_at IS NULL
       OR c.next_collection_attempt_at > sqlc.arg(now)::timestamptz
       OR c.dunning_advised_at IS NOT NULL)
  AND NOT s.cancel_at_period_end AND s.deleted_at IS NULL
ORDER BY s.id;

-- name: ListLiveSubscriptionsOnMethod :many
-- The memberships a stored card pays for, as their own card or as the default
-- they follow.
SELECT s.id FROM billing.payment_methods pm
JOIN billing.subscriptions s ON s.merchant_id = pm.merchant_id AND s.customer_id = pm.customer_id
LEFT JOIN billing.customers cu ON cu.merchant_id = s.merchant_id AND cu.id = s.customer_id AND s.payment_method_id IS NULL AND s.price_id IS NOT NULL AND s.card_subscription
WHERE pm.merchant_id = sqlc.arg(merchant_id)::uuid AND pm.id = sqlc.arg(payment_method_id)::uuid
  AND COALESCE(s.payment_method_id, cu.default_payment_method_id) = pm.id
  AND s.status IN ('active', 'past_due')
  AND NOT s.cancel_at_period_end
  AND s.deleted_at IS NULL
ORDER BY s.id;

-- name: LinkImportedSubscriptionPaymentMethod :many
UPDATE billing.subscriptions SET payment_method_id = sqlc.arg(payment_method_id)::uuid, row_version = row_version + 1
WHERE id = sqlc.arg(id)::uuid AND merchant_id = sqlc.arg(merchant_id)::uuid AND payment_method_id IS NULL
  AND deleted_at IS NULL
RETURNING *;

-- name: LinkHydratedSubscriptionPaymentMethod :many
-- Atomically links a hydrated vault payment method onto an unlinked live NMI
-- card subscription, re-checking status and card_subscription at write time.
UPDATE billing.subscriptions
SET payment_method_id = sqlc.arg(payment_method_id)::uuid, row_version = row_version + 1
WHERE id = sqlc.arg(id)::uuid
  AND merchant_id = sqlc.arg(merchant_id)::uuid
  AND psp_id = sqlc.arg(psp_id)::uuid
  AND customer_id = sqlc.arg(customer_id)::uuid
  AND rail = 'nmi'
  AND card_subscription = true
  AND status IN ('active', 'past_due')
  AND NOT EXISTS (
      SELECT 1 FROM billing.invoices i
      WHERE i.merchant_id = billing.subscriptions.merchant_id
        AND i.subscription_id = billing.subscriptions.id
        AND i.origin = 'subscription'
        AND i.subscription_bill_kind = 'renewal'
        AND i.collection_owner = billing.subscriptions.collection_policy
        AND i.period_starts_at = billing.subscriptions.current_period_ends_at
        AND i.status = 'open'
        AND i.dunning_wait = 'payment_method'
  )
  AND NOT (
      billing.subscriptions.collection_policy = 'engine'
      AND billing.subscriptions.status = 'past_due'
      AND NOT EXISTS (
          SELECT 1 FROM billing.invoices i
          WHERE i.merchant_id = billing.subscriptions.merchant_id
            AND i.subscription_id = billing.subscriptions.id
            AND i.origin = 'subscription'
            AND i.subscription_bill_kind = 'renewal'
            AND i.collection_owner = 'engine'
            AND i.period_starts_at = billing.subscriptions.current_period_ends_at
            AND i.status = 'open'
      )
  )
  AND payment_method_id IS NULL
  AND deleted_at IS NULL
  AND NOT EXISTS (
      SELECT 1 FROM billing.mandates m
      WHERE m.merchant_id = billing.subscriptions.merchant_id
        AND m.subscription_id = billing.subscriptions.id
        AND m.status = 'active'
  )
RETURNING *;

-- name: ListUnlinkedLivePSPSubscriptions :many
-- Live NMI card subscriptions on the PSP for the named customers that have no
-- payment_method_id linked yet and do not already hold an active mandate
-- (which includes subscriptions intentionally following the customer's default
-- payment method). Excludes pending, awaiting_method, canceled, and non-card
-- subscriptions.
SELECT id, customer_id
FROM billing.subscriptions
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND psp_id = sqlc.arg(psp_id)::uuid
  AND customer_id = ANY(sqlc.arg(customer_ids)::uuid[])
  AND rail = 'nmi'
  AND card_subscription = true
  AND status IN ('active', 'past_due')
  AND NOT EXISTS (
      SELECT 1 FROM billing.invoices i
      WHERE i.merchant_id = billing.subscriptions.merchant_id
        AND i.subscription_id = billing.subscriptions.id
        AND i.origin = 'subscription'
        AND i.subscription_bill_kind = 'renewal'
        AND i.collection_owner = billing.subscriptions.collection_policy
        AND i.period_starts_at = billing.subscriptions.current_period_ends_at
        AND i.status = 'open'
        AND i.dunning_wait = 'payment_method'
  )
  AND NOT (
      billing.subscriptions.collection_policy = 'engine'
      AND billing.subscriptions.status = 'past_due'
      AND NOT EXISTS (
          SELECT 1 FROM billing.invoices i
          WHERE i.merchant_id = billing.subscriptions.merchant_id
            AND i.subscription_id = billing.subscriptions.id
            AND i.origin = 'subscription'
            AND i.subscription_bill_kind = 'renewal'
            AND i.collection_owner = 'engine'
            AND i.period_starts_at = billing.subscriptions.current_period_ends_at
            AND i.status = 'open'
      )
  )
  AND payment_method_id IS NULL
  AND deleted_at IS NULL
  AND NOT EXISTS (
      SELECT 1 FROM billing.mandates m
      WHERE m.merchant_id = billing.subscriptions.merchant_id
        AND m.subscription_id = billing.subscriptions.id
        AND m.status = 'active'
  )
ORDER BY id;

-- name: EndCanceledSubscriptionAccess :many
-- Staff revoking remaining access on an already-canceled subscription ends it
-- immediately at `at` so derived access and merchant deletion checks close.
UPDATE billing.subscriptions
SET status = 'ended',
    end_reason = COALESCE(end_reason, 'merchant'),
    cancel_at_period_end = false,
    ended_at = LEAST(COALESCE(ended_at, sqlc.arg(at)::timestamptz), sqlc.arg(at)::timestamptz),
    row_version = row_version + 1,
    updated_at = sqlc.arg(now)::timestamptz
WHERE id = sqlc.arg(id)::uuid AND merchant_id = sqlc.arg(merchant_id)::uuid
  AND (canceled_at IS NOT NULL OR status = 'ended') AND deleted_at IS NULL
RETURNING *;

-- name: SetPendingChange :one
-- The subscription's pending change becomes this one (price_id NULL: none),
-- mirrored onto its primary item and recorded as a pending_change. It sets
-- one only while none is pending and clears one only while one is.
WITH s AS (
    UPDATE billing.subscriptions SET pending_from_price_id = CASE WHEN sqlc.narg(price_id)::uuid IS NOT NULL THEN price_id END,
        pending_price_id = sqlc.narg(price_id)::uuid, pending_quantity = sqlc.narg(quantity)::integer,
        pending_effective_at = sqlc.narg(effective_at)::timestamptz,
        pending_at = CASE WHEN sqlc.narg(price_id)::uuid IS NOT NULL THEN sqlc.arg(now)::timestamptz END
    WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(subscription_id)::uuid
      AND (pending_price_id IS NULL) = (sqlc.narg(price_id)::uuid IS NOT NULL)
    RETURNING merchant_id, id, price_id, pending_price_id, pending_quantity, pending_effective_at, pending_at
), si AS (
    UPDATE billing.subscription_items i
    SET pending_price_id = s.pending_price_id,
        pending_quantity = s.pending_quantity,
        pending_remove = false,
        pending_effective_at = s.pending_effective_at,
        pending_at = s.pending_at,
        updated_at = sqlc.arg(now)::timestamptz
    FROM s
    WHERE i.merchant_id = s.merchant_id AND i.subscription_id = s.id AND i.is_primary AND i.removed_at IS NULL
    RETURNING i.id
)
INSERT INTO billing.subscription_changes (merchant_id, subscription_id, subscription_item_id, kind, occurred_at, decision, origin, actor, executor, operation_id,
    from_price_id, to_price_id, to_quantity, to_due_at, reason)
SELECT s.merchant_id, s.id, (SELECT id FROM si LIMIT 1), 'pending_change', sqlc.arg(now)::timestamptz, sqlc.arg(decision)::text, sqlc.narg(origin)::text, sqlc.narg(actor)::text,
    sqlc.narg(executor)::text, sqlc.narg(operation_id)::uuid, s.price_id, s.pending_price_id, s.pending_quantity, s.pending_effective_at, sqlc.narg(reason)::text
FROM s
RETURNING id;

-- CROSS-MERCHANT: subscriptions whose scheduled period-end cancellation has
-- reached its period end, earliest first, after the (period_end, merchant, id)
-- cursor. Served by subscriptions_cancel_at_period_end_due_idx.
-- name: ListDuePeriodEndCancels :many
SELECT s.merchant_id, s.id, s.current_period_ends_at::timestamptz AS period_ends_at
FROM billing.subscriptions s
WHERE s.cancel_at_period_end AND s.status = 'active' AND s.deleted_at IS NULL
  AND s.current_period_ends_at <= sqlc.arg(now)::timestamptz
  AND (sqlc.narg(after_at)::timestamptz IS NULL
       OR (s.current_period_ends_at, s.merchant_id, s.id) > (sqlc.narg(after_at)::timestamptz, sqlc.narg(after_merchant_id)::uuid, sqlc.narg(after_id)::uuid))
ORDER BY s.current_period_ends_at, s.merchant_id, s.id
LIMIT sqlc.arg(row_limit)::int;

-- CROSS-MERCHANT: whether any scheduled period-end cancellation is due by at.
-- name: PeriodEndCancelDueBy :one
SELECT EXISTS (
    SELECT 1 FROM billing.subscriptions s
    WHERE s.cancel_at_period_end AND s.status = 'active' AND s.deleted_at IS NULL
      AND s.current_period_ends_at <= sqlc.arg(now)::timestamptz
)::boolean AS due;

-- name: GetPSPImportedMatchStats :one
-- Summarizes how many legacy book-imported subscriptions on a PSP matched
-- either a provider schedule read or any recorded payment/attempt/invoice,
-- plus live-row match counts, for the wrong-key / mismatched-account circuit
-- breaker before Phase 3 residual sweep executes.
WITH imported AS (
    SELECT s.id, s.status, s.provider_read_at,
        (
            s.provider_read_at IS NOT NULL
            OR EXISTS (SELECT 1 FROM billing.payments p WHERE p.merchant_id = s.merchant_id AND p.subscription_id = s.id AND p.deleted_at IS NULL)
            OR EXISTS (SELECT 1 FROM billing.payment_attempts pa WHERE pa.merchant_id = s.merchant_id AND pa.subscription_id = s.id)
            OR EXISTS (SELECT 1 FROM billing.invoices inv WHERE inv.merchant_id = s.merchant_id AND inv.subscription_id = s.id AND inv.origin = 'subscription')
        ) AS matched
    FROM billing.subscriptions s
    WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid
      AND s.psp_id = sqlc.arg(psp_id)::uuid
      AND s.rail = sqlc.arg(rail)::text
      AND s.deleted_at IS NULL
      AND s.checkout_session_id IS NULL
      AND EXISTS (
          SELECT 1
          FROM billing.import_records ir
          JOIN billing.imports imp
            ON imp.merchant_id = ir.merchant_id AND imp.id = ir.import_id
          WHERE ir.merchant_id = s.merchant_id
            AND ir.kind = 'subscription'
            AND ir.object_id = s.id
            AND imp.kind = 'book'
      )
)
SELECT
    count(*)::bigint AS total_imported,
    count(*) FILTER (WHERE matched)::bigint AS matched_imported,
    count(*) FILTER (WHERE status <> 'ended')::bigint AS total_live_imported,
    count(*) FILTER (WHERE status <> 'ended' AND NOT matched)::bigint AS unmatched_live_imported
FROM imported;

-- name: ListResidualSweepCandidates :many
-- Legacy book-imported canceled NMI subscriptions on psp_id that were never
-- read from NMI and carry zero recorded billing evidence after Phase 2b
-- history completes, paginated deterministically by subscription id.
SELECT s.id, s.rail_subscription_id::text AS rail_subscription_id
FROM billing.subscriptions s
WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid
  AND s.psp_id = sqlc.arg(psp_id)::uuid
  AND s.rail = 'nmi'
  AND s.status = 'ended'
  AND s.provider_read_at IS NULL
  AND s.deleted_at IS NULL
  AND s.checkout_session_id IS NULL
  AND s.rail_subscription_id IS NOT NULL
  AND (s.ended_at IS NULL OR s.ended_at <= sqlc.arg(now)::timestamptz)
  AND (s.current_period_ends_at IS NULL OR s.current_period_ends_at <= sqlc.arg(now)::timestamptz)
  AND s.id > sqlc.arg(after_id)::uuid
  AND EXISTS (
      SELECT 1
      FROM billing.import_records ir
      JOIN billing.imports imp
        ON imp.merchant_id = ir.merchant_id AND imp.id = ir.import_id
      WHERE ir.merchant_id = s.merchant_id
        AND ir.kind = 'subscription'
        AND ir.object_id = s.id
        AND imp.kind = 'book'
  )
  AND NOT EXISTS (SELECT 1 FROM billing.payments p WHERE p.merchant_id = s.merchant_id AND p.subscription_id = s.id)
  AND NOT EXISTS (SELECT 1 FROM billing.invoices inv WHERE inv.merchant_id = s.merchant_id AND inv.subscription_id = s.id AND inv.origin = 'subscription')
  AND NOT EXISTS (SELECT 1 FROM billing.invoice_lines il WHERE il.merchant_id = s.merchant_id AND il.subscription_id = s.id)
  AND NOT EXISTS (SELECT 1 FROM billing.payment_attempts pa WHERE pa.merchant_id = s.merchant_id AND pa.subscription_id = s.id)
ORDER BY s.id
LIMIT sqlc.arg(row_limit)::int;

-- name: LockSubscriptionForResidualSweep :one
-- Locks one subscription row FOR UPDATE inside MerchantTx before evaluating
-- the 6-point certainty guards for auto-soft-delete.
SELECT *
FROM billing.subscriptions
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND id = sqlc.arg(id)::uuid
FOR UPDATE;

-- name: InspectResidualSweepGuards :one
-- Atomically evaluates legacy-import provenance, zero billing/money evidence,
-- and zero active entitlements/obligations for a locked subscription inside
-- MerchantTx.
SELECT
    EXISTS (
        SELECT 1
        FROM billing.import_records ir
        JOIN billing.imports imp
          ON imp.merchant_id = ir.merchant_id AND imp.id = ir.import_id
        WHERE ir.merchant_id = sqlc.arg(merchant_id)::uuid
          AND ir.kind = 'subscription'
          AND ir.object_id = sqlc.arg(subscription_id)::uuid
          AND imp.kind = 'book'
    )::boolean AS from_legacy_import,
    (
        EXISTS (SELECT 1 FROM billing.payments p WHERE p.merchant_id = sqlc.arg(merchant_id)::uuid AND p.subscription_id = sqlc.arg(subscription_id)::uuid)
        OR EXISTS (SELECT 1 FROM billing.invoices inv WHERE inv.merchant_id = sqlc.arg(merchant_id)::uuid AND inv.subscription_id = sqlc.arg(subscription_id)::uuid AND inv.origin = 'subscription')
        OR EXISTS (SELECT 1 FROM billing.invoice_lines il WHERE il.merchant_id = sqlc.arg(merchant_id)::uuid AND il.subscription_id = sqlc.arg(subscription_id)::uuid)
        OR EXISTS (SELECT 1 FROM billing.payment_attempts pa WHERE pa.merchant_id = sqlc.arg(merchant_id)::uuid AND pa.subscription_id = sqlc.arg(subscription_id)::uuid)
        OR EXISTS (
            SELECT 1 FROM billing.credit_notes cn
            JOIN billing.invoices inv ON inv.merchant_id = cn.merchant_id AND inv.id = cn.invoice_id
            WHERE cn.merchant_id = sqlc.arg(merchant_id)::uuid
              AND inv.subscription_id = sqlc.arg(subscription_id)::uuid
              AND inv.origin = 'subscription'
        )
        OR EXISTS (
            SELECT 1 FROM billing.disputes d
            JOIN billing.payments p ON p.merchant_id = d.merchant_id AND p.id = d.payment_id
            WHERE d.merchant_id = sqlc.arg(merchant_id)::uuid AND p.subscription_id = sqlc.arg(subscription_id)::uuid
        )
        OR EXISTS (SELECT 1 FROM billing.actions a WHERE a.merchant_id = sqlc.arg(merchant_id)::uuid AND a.subscription_id = sqlc.arg(subscription_id)::uuid)
        OR EXISTS (
            SELECT 1 FROM billing.mandates m
            WHERE m.merchant_id = sqlc.arg(merchant_id)::uuid
              AND m.customer_id = sqlc.arg(customer_id)::uuid
              AND m.subscription_id = sqlc.arg(subscription_id)::uuid
        )
        OR EXISTS (SELECT 1 FROM billing.discount_redemptions dr WHERE dr.merchant_id = sqlc.arg(merchant_id)::uuid AND dr.subscription_id = sqlc.arg(subscription_id)::uuid)
    )::boolean AS has_billing_evidence,
    (
        EXISTS (
            SELECT 1 FROM billing.product_access pa
            WHERE pa.merchant_id = sqlc.arg(merchant_id)::uuid
              AND pa.source_type IN ('grant', 'purchase')
              AND pa.source_id = sqlc.arg(subscription_id)::uuid::text
              AND pa.deleted_at IS NULL
              AND pa.revoked_at IS NULL
              AND (pa.ends_at IS NULL OR pa.ends_at > sqlc.arg(now)::timestamptz)
        )
        OR EXISTS (
            SELECT 1 FROM billing.subscription_items si
            WHERE si.merchant_id = sqlc.arg(merchant_id)::uuid
              AND si.subscription_id = sqlc.arg(subscription_id)::uuid
              AND si.removed_at IS NULL
              AND (NOT si.is_primary OR si.pending_effective_at IS NOT NULL)
        )
        OR EXISTS (
            SELECT 1 FROM billing.subscription_discounts sd
            WHERE sd.merchant_id = sqlc.arg(merchant_id)::uuid
              AND sd.subscription_id = sqlc.arg(subscription_id)::uuid
        )
    )::boolean AS has_active_obligations;

-- name: SoftDeleteBogusImportedSubscription :many
-- Soft-deletes a provably bogus legacy-imported canceled NMI stub under lock,
-- returning the updated row for subscriptionlog.
UPDATE billing.subscriptions
SET deleted_at = sqlc.arg(now)::timestamptz,
    updated_at = GREATEST(updated_at, sqlc.arg(now)::timestamptz),
    row_version = row_version + 1
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND id = sqlc.arg(id)::uuid
  AND psp_id = sqlc.arg(psp_id)::uuid
  AND rail = 'nmi'
  AND status = 'ended'
  AND provider_read_at IS NULL
  AND deleted_at IS NULL
  AND checkout_session_id IS NULL
  AND (ended_at IS NULL OR ended_at <= sqlc.arg(now)::timestamptz)
  AND (current_period_ends_at IS NULL OR current_period_ends_at <= sqlc.arg(now)::timestamptz)
RETURNING *;

-- name: TakeoverSubscriptionToEngine :many
-- Transitions a live NMI provider-scheduled subscription to engine-owned billing
-- after its NMI recurring schedule has been verified deleted at the provider.
UPDATE billing.subscriptions
SET collection_policy = 'engine',
    rail_subscription_id = NULL,
    card_subscription = true,
    updated_at = GREATEST(updated_at, sqlc.arg(now)::timestamptz),
    row_version = row_version + 1
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND id = sqlc.arg(id)::uuid
  AND rail = 'nmi'
  AND collection_policy = 'nmi_schedule'
  AND status = 'active'
  AND NOT cancel_at_period_end
  AND deleted_at IS NULL
RETURNING *;

-- name: UpdateSubscriptionConsolidateWithUsage :many
-- Toggles consolidate_with_usage on an engine-owned subscription.
UPDATE billing.subscriptions
SET consolidate_with_usage = sqlc.arg(consolidate_with_usage)::boolean,
    updated_at = GREATEST(updated_at, sqlc.arg(now)::timestamptz),
    row_version = row_version + 1
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND id = sqlc.arg(id)::uuid
  AND collection_policy = 'engine'
  AND deleted_at IS NULL
RETURNING *;

-- name: ListDueConsolidatedSubscriptionsForCustomer :many
-- Locks active or past_due engine-owned consolidated subscriptions for one
-- customer whose renewal boundary is due by period_end.
SELECT * FROM billing.subscriptions
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND customer_id = sqlc.arg(customer_id)::uuid
  AND collection_policy = 'engine'
  AND consolidate_with_usage
  AND deleted_at IS NULL
  AND NOT cancel_at_period_end
  AND status IN ('active', 'past_due')
  AND current_period_ends_at IS NOT NULL
  AND current_period_ends_at <= sqlc.arg(period_end)::timestamptz
ORDER BY current_period_ends_at, id
FOR UPDATE;

-- name: ConsolidatedSubscriptionsDueBy :one
-- CROSS-MERCHANT: indexed due-work probe for consolidated engine subscriptions
-- so zero-usage billing cycles still wake up and issue hybrid usage invoices.
SELECT EXISTS (
    SELECT 1 FROM billing.subscriptions s
    WHERE s.consolidate_with_usage
      AND s.collection_policy = 'engine'
      AND s.deleted_at IS NULL
      AND NOT s.cancel_at_period_end
      AND s.status IN ('active', 'past_due')
      AND s.current_period_ends_at IS NOT NULL
      AND s.current_period_ends_at <= sqlc.arg(now)::timestamptz
)::boolean;

-- name: ListDueConsolidatedAccounts :many
-- CROSS-MERCHANT: customer accounts with a due consolidated engine subscription
-- so the usage invoice worker wakes them up even in zero-usage cycles.
SELECT DISTINCT s.merchant_id, s.customer_id, p.currency::text AS currency,
       MIN(s.current_period_ends_at)::timestamptz AS due_at
FROM billing.subscriptions s
JOIN billing.prices p ON p.merchant_id = s.merchant_id AND p.id = s.price_id
WHERE s.consolidate_with_usage
  AND s.collection_policy = 'engine'
  AND s.deleted_at IS NULL
  AND NOT s.cancel_at_period_end
  AND s.status IN ('active', 'past_due')
  AND s.current_period_ends_at IS NOT NULL
  AND s.current_period_ends_at <= sqlc.arg(now)::timestamptz
  AND p.currency IS NOT NULL
GROUP BY s.merchant_id, s.customer_id, p.currency
ORDER BY MIN(s.current_period_ends_at), s.merchant_id, s.customer_id, p.currency
LIMIT sqlc.arg(row_limit)::int;
