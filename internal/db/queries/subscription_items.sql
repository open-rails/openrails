-- Subscription items: recurring line items (primary plan + add-ons) billed on
-- one subscription.

-- name: CreateSubscriptionItem :one
INSERT INTO billing.subscription_items (
    merchant_id, id, subscription_id, customer_id, "position", is_primary,
    product_id, price_id, tier_group, quantity,
    access_duration_hours_snapshot, provider_access_default_snapshot,
    rail_item_id, created_at, updated_at
) VALUES (
    sqlc.arg(merchant_id)::uuid, sqlc.arg(id)::uuid, sqlc.arg(subscription_id)::uuid, sqlc.arg(customer_id)::uuid,
    sqlc.arg(position)::int, sqlc.arg(is_primary)::boolean,
    sqlc.arg(product_id)::uuid, sqlc.narg(price_id)::uuid, sqlc.narg(tier_group)::text, sqlc.narg(quantity)::int,
    sqlc.narg(access_duration_hours_snapshot)::int, sqlc.arg(provider_access_default_snapshot)::boolean,
    sqlc.narg(rail_item_id)::text, sqlc.arg(created_at)::timestamptz, sqlc.arg(updated_at)::timestamptz
)
RETURNING *;

-- name: UpsertPrimarySubscriptionItem :one
-- Mirrors billing.subscriptions primary plan columns onto the subscription's
-- live primary item (position 0, is_primary = true), creating it if absent.
INSERT INTO billing.subscription_items (
    merchant_id, subscription_id, customer_id, "position", is_primary,
    product_id, price_id, tier_group, quantity,
    access_duration_hours_snapshot, provider_access_default_snapshot,
    pending_price_id, pending_quantity, pending_remove, pending_effective_at, pending_at,
    created_at, updated_at
) VALUES (
    sqlc.arg(merchant_id)::uuid, sqlc.arg(subscription_id)::uuid, sqlc.arg(customer_id)::uuid, 0, true,
    sqlc.arg(product_id)::uuid, sqlc.narg(price_id)::uuid, sqlc.narg(tier_group)::text, sqlc.narg(quantity)::int,
    sqlc.narg(access_duration_hours_snapshot)::int, sqlc.arg(provider_access_default_snapshot)::boolean,
    sqlc.narg(pending_price_id)::uuid, sqlc.narg(pending_quantity)::int, false, sqlc.narg(pending_effective_at)::timestamptz, sqlc.narg(pending_at)::timestamptz,
    sqlc.arg(created_at)::timestamptz, sqlc.arg(updated_at)::timestamptz
)
ON CONFLICT (merchant_id, subscription_id) WHERE is_primary AND removed_at IS NULL
DO UPDATE SET
    product_id = EXCLUDED.product_id,
    price_id = EXCLUDED.price_id,
    tier_group = EXCLUDED.tier_group,
    quantity = CASE
        WHEN billing.subscription_items.rail_item_id IS NOT NULL AND EXCLUDED.quantity IS NULL
            THEN billing.subscription_items.quantity
        ELSE EXCLUDED.quantity
    END,
    access_duration_hours_snapshot = EXCLUDED.access_duration_hours_snapshot,
    provider_access_default_snapshot = EXCLUDED.provider_access_default_snapshot,
    pending_price_id = EXCLUDED.pending_price_id,
    pending_quantity = EXCLUDED.pending_quantity,
    pending_remove = false,
    pending_effective_at = EXCLUDED.pending_effective_at,
    pending_at = EXCLUDED.pending_at,
    updated_at = EXCLUDED.updated_at
RETURNING *;

-- name: GetSubscriptionItem :one
SELECT * FROM billing.subscription_items
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND subscription_id = sqlc.arg(subscription_id)::uuid
  AND id = sqlc.arg(id)::uuid;

-- name: GetPrimarySubscriptionItem :one
SELECT * FROM billing.subscription_items
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND subscription_id = sqlc.arg(subscription_id)::uuid
  AND is_primary
  AND removed_at IS NULL;

-- name: ListLiveSubscriptionItems :many
SELECT * FROM billing.subscription_items
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND subscription_id = sqlc.arg(subscription_id)::uuid
  AND removed_at IS NULL
ORDER BY "position", id;

-- name: ListAllSubscriptionItems :many
SELECT * FROM billing.subscription_items
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND subscription_id = sqlc.arg(subscription_id)::uuid
ORDER BY (removed_at IS NOT NULL), "position", id;

-- name: ListLiveSubscriptionItemsBySubscriptions :many
SELECT * FROM billing.subscription_items
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND subscription_id = ANY(sqlc.arg(subscription_ids)::uuid[])
  AND removed_at IS NULL
ORDER BY subscription_id, "position", id;

-- name: UpdateSubscriptionItem :one
UPDATE billing.subscription_items
SET product_id = sqlc.arg(product_id)::uuid,
    price_id = sqlc.narg(price_id)::uuid,
    tier_group = sqlc.narg(tier_group)::text,
    quantity = sqlc.narg(quantity)::int,
    access_duration_hours_snapshot = sqlc.narg(access_duration_hours_snapshot)::int,
    provider_access_default_snapshot = sqlc.arg(provider_access_default_snapshot)::boolean,
    rail_item_id = sqlc.narg(rail_item_id)::text,
    updated_at = sqlc.arg(updated_at)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND subscription_id = sqlc.arg(subscription_id)::uuid
  AND id = sqlc.arg(id)::uuid
  AND removed_at IS NULL
RETURNING *;

-- name: SetSubscriptionItemPending :one
UPDATE billing.subscription_items
SET pending_price_id = sqlc.narg(pending_price_id)::uuid,
    pending_quantity = sqlc.narg(pending_quantity)::int,
    pending_remove = sqlc.arg(pending_remove)::boolean,
    pending_effective_at = sqlc.narg(pending_effective_at)::timestamptz,
    pending_at = sqlc.narg(pending_at)::timestamptz,
    updated_at = sqlc.arg(updated_at)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND subscription_id = sqlc.arg(subscription_id)::uuid
  AND id = sqlc.arg(id)::uuid
  AND removed_at IS NULL
RETURNING *;

-- name: ClearPendingSubscriptionItems :exec
UPDATE billing.subscription_items
SET pending_price_id = NULL,
    pending_quantity = NULL,
    pending_remove = false,
    pending_effective_at = NULL,
    pending_at = NULL,
    updated_at = sqlc.arg(updated_at)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND subscription_id = sqlc.arg(subscription_id)::uuid
  AND removed_at IS NULL
  AND (pending_effective_at IS NOT NULL OR pending_at IS NOT NULL OR pending_remove OR pending_price_id IS NOT NULL OR pending_quantity IS NOT NULL);

-- name: RemoveSubscriptionItem :one
UPDATE billing.subscription_items
SET removed_at = sqlc.arg(now)::timestamptz,
    pending_price_id = NULL,
    pending_quantity = NULL,
    pending_remove = false,
    pending_effective_at = NULL,
    pending_at = NULL,
    updated_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND subscription_id = sqlc.arg(subscription_id)::uuid
  AND id = sqlc.arg(id)::uuid
  AND NOT is_primary
  AND removed_at IS NULL
RETURNING *;

-- name: SetSubscriptionItemsTierGroup :exec
-- Live subscription items of a product take its new tier group.
UPDATE billing.subscription_items
SET tier_group = sqlc.narg(tier_group)::text,
    updated_at = now()
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND product_id = sqlc.arg(product_id)::uuid
  AND removed_at IS NULL
  AND tier_group IS DISTINCT FROM sqlc.narg(tier_group)::text;

-- name: InsertSubscriptionItemChange :exec
INSERT INTO billing.subscription_changes (
    merchant_id, subscription_id, subscription_item_id, kind, occurred_at,
    decision, origin, actor, executor, operation_id,
    from_price_id, to_price_id, from_quantity, to_quantity, to_due_at, reason
) VALUES (
    sqlc.arg(merchant_id)::uuid, sqlc.arg(subscription_id)::uuid, sqlc.arg(subscription_item_id)::uuid,
    sqlc.arg(kind)::text, sqlc.arg(occurred_at)::timestamptz,
    sqlc.narg(decision)::text, sqlc.narg(origin)::text, sqlc.narg(actor)::text,
    sqlc.narg(executor)::text, sqlc.narg(operation_id)::uuid,
    sqlc.narg(from_price_id)::uuid, sqlc.narg(to_price_id)::uuid,
    sqlc.narg(from_quantity)::int, sqlc.narg(to_quantity)::int, sqlc.narg(to_due_at)::timestamptz, sqlc.narg(reason)::text
);

-- name: HasLiveSubscriptionAddons :one
SELECT EXISTS (
    SELECT 1
    FROM billing.subscription_items
    WHERE merchant_id = sqlc.arg(merchant_id)::uuid
      AND subscription_id = sqlc.arg(subscription_id)::uuid
      AND NOT is_primary
      AND removed_at IS NULL
      AND NOT pending_remove
)::boolean;

-- name: HasCustomerLiveSubscriptionItemConflict :one
SELECT EXISTS (
    SELECT 1
    FROM billing.subscription_items i
    WHERE i.merchant_id = sqlc.arg(merchant_id)::uuid
      AND i.customer_id = sqlc.arg(customer_id)::uuid
      AND i.subscription_live_engine
      AND i.removed_at IS NULL
      AND (sqlc.narg(exclude_item_id)::uuid IS NULL OR i.id <> sqlc.narg(exclude_item_id)::uuid)
      AND (
          i.product_id = sqlc.arg(product_id)::uuid
          OR (sqlc.narg(tier_group)::text IS NOT NULL AND i.tier_group = sqlc.narg(tier_group)::text)
      )
)::boolean;
