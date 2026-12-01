-- name: ListCatalogLimits :many
SELECT l.key, l.product_id, p.key AS product_key, l.meter_key, l.capacity, l.unit, l.reset_kind, l.window_seconds, l.reset_anchor, l.overrun, l.revision, l.created_at, l.updated_at
FROM billing.catalog_product_limits l
JOIN billing.products p ON p.merchant_id = l.merchant_id AND p.id = l.product_id
WHERE l.merchant_id = sqlc.arg(merchant_id)::uuid
ORDER BY l.key;

-- name: PageCatalogLimits :many
SELECT l.key, l.product_id, p.key AS product_key, l.meter_key, l.capacity, l.unit, l.reset_kind, l.window_seconds, l.reset_anchor, l.overrun, l.revision, l.created_at, l.updated_at
FROM billing.catalog_product_limits l
JOIN billing.products p ON p.merchant_id = l.merchant_id AND p.id = l.product_id
WHERE l.merchant_id = sqlc.arg(merchant_id)::uuid
  AND (sqlc.narg(after_key)::text IS NULL OR l.key > sqlc.narg(after_key)::text)
ORDER BY l.key
LIMIT sqlc.arg(fetch_limit)::int;

-- name: GetCatalogLimit :one
SELECT l.key, l.product_id, p.key AS product_key, l.meter_key, l.capacity, l.unit, l.reset_kind, l.window_seconds, l.reset_anchor, l.overrun, l.revision, l.created_at, l.updated_at
FROM billing.catalog_product_limits l
JOIN billing.products p ON p.merchant_id = l.merchant_id AND p.id = l.product_id
WHERE l.merchant_id = sqlc.arg(merchant_id)::uuid AND l.key = sqlc.arg(limit_key)::text;

-- name: UpsertCatalogLimit :execrows
INSERT INTO billing.catalog_product_limits AS prior (merchant_id, key, product_id, meter_key, capacity, unit, reset_kind, window_seconds, reset_anchor, overrun)
VALUES (
    sqlc.arg(merchant_id)::uuid, sqlc.arg(limit_key)::text, sqlc.arg(product_id)::uuid, sqlc.narg(meter_key)::text, sqlc.arg(capacity)::bigint,
    sqlc.arg(unit)::text, sqlc.arg(reset_kind)::text, sqlc.narg(window_seconds)::int, sqlc.narg(reset_anchor)::text, sqlc.arg(overrun)::text
)
ON CONFLICT (merchant_id, key) DO UPDATE SET
    product_id = EXCLUDED.product_id, meter_key = EXCLUDED.meter_key, capacity = EXCLUDED.capacity, unit = EXCLUDED.unit,
    reset_kind = EXCLUDED.reset_kind, window_seconds = EXCLUDED.window_seconds, reset_anchor = EXCLUDED.reset_anchor,
    overrun = EXCLUDED.overrun, updated_at = now(), revision = prior.revision + 1
WHERE ROW(prior.product_id, prior.meter_key, prior.capacity, prior.unit, prior.reset_kind, prior.window_seconds, prior.reset_anchor, prior.overrun)
    IS DISTINCT FROM ROW(EXCLUDED.product_id, EXCLUDED.meter_key, EXCLUDED.capacity, EXCLUDED.unit, EXCLUDED.reset_kind, EXCLUDED.window_seconds, EXCLUDED.reset_anchor, EXCLUDED.overrun);

-- name: CatalogLimitHasWindows :one
SELECT EXISTS (
    SELECT 1 FROM billing.limit_windows
    WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND limit_key = sqlc.arg(limit_key)::text
);

-- name: ListCatalogLimitsUsingMeters :many
SELECT l.key FROM billing.catalog_product_limits l
WHERE l.merchant_id = sqlc.arg(merchant_id)::uuid AND l.meter_key = ANY(sqlc.arg(meter_keys)::text[])
ORDER BY l.key;

-- The customer's allowance per limit. A higher live tier replaces lower tiers in its group.
-- name: ListCustomerProductLimitCapacities :many
WITH active AS (
    SELECT p.id, p.tier_group, p.tier_rank
    FROM billing.products p
    WHERE p.merchant_id = sqlc.arg(merchant_id)::uuid
      AND EXISTS (
          SELECT 1 FROM billing.product_access pa
          WHERE pa.merchant_id = p.merchant_id AND pa.product_id = p.id AND pa.customer_id = sqlc.arg(customer_id)::uuid
            AND pa.revoked_at IS NULL AND pa.deleted_at IS NULL AND pa.starts_at <= sqlc.arg(at)::timestamptz
            AND (pa.ends_at IS NULL OR pa.ends_at > sqlc.arg(at)::timestamptz))
)
SELECT pl.key AS limit_key, pl.capacity
FROM billing.catalog_product_limits pl
JOIN active p ON p.id = pl.product_id
WHERE pl.merchant_id = sqlc.arg(merchant_id)::uuid
  AND NOT EXISTS (SELECT 1 FROM active higher WHERE higher.tier_group = p.tier_group AND higher.tier_rank > p.tier_rank)
ORDER BY pl.key;

-- name: ListCustomerLimitOverrides :many
SELECT customer_id, limit_key, capacity
FROM billing.customer_limit_overrides
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = ANY(sqlc.arg(customer_ids)::uuid[])
ORDER BY customer_id, limit_key;

-- name: UpsertCustomerLimitOverride :exec
INSERT INTO billing.customer_limit_overrides (merchant_id, customer_id, limit_key, capacity)
VALUES (sqlc.arg(merchant_id)::uuid, sqlc.arg(customer_id)::uuid, sqlc.arg(limit_key)::text, sqlc.arg(capacity)::bigint)
ON CONFLICT (merchant_id, customer_id, limit_key) DO UPDATE SET capacity = EXCLUDED.capacity, updated_at = now();

-- name: DeleteCustomerLimitOverride :exec
DELETE FROM billing.customer_limit_overrides
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = sqlc.arg(customer_id)::uuid
  AND limit_key = sqlc.arg(limit_key)::text;

-- The start of the customer's earliest live subscription to a product that
-- gives the limit capacity: what a subscription-anchored window tiles from.
-- One no read has dated anchors at its period's end, on its own cycle.
-- name: GetLimitSubscriptionAnchor :one
SELECT COALESCE(s.started_at, s.current_period_ends_at)::timestamptz AS anchor_at
FROM billing.subscriptions s
JOIN billing.catalog_product_limits pl
  ON pl.merchant_id = s.merchant_id AND pl.product_id = s.product_id AND pl.key = sqlc.arg(limit_key)::text
WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid AND s.customer_id = sqlc.arg(customer_id)::uuid
  AND s.ended_at IS NULL AND s.deleted_at IS NULL AND s.status <> 'pending'
ORDER BY anchor_at
LIMIT 1;

-- Each limit's newest window of the customer.
-- name: ListLatestLimitWindows :many
SELECT DISTINCT ON (limit_key) limit_key, window_starts_at, window_ends_at, adjusted, reached_at, updated_at
FROM billing.limit_windows
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = sqlc.arg(customer_id)::uuid
ORDER BY limit_key, window_starts_at DESC;

-- name: GetLimitWindow :one
SELECT limit_key, window_starts_at, window_ends_at, adjusted, reached_at, updated_at
FROM billing.limit_windows
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = sqlc.arg(customer_id)::uuid
  AND limit_key = sqlc.arg(limit_key)::text AND window_starts_at = sqlc.arg(window_starts_at)::timestamptz;

-- A rolling limit's adjusted or reached buckets from a start.
-- name: ListLimitWindowsFrom :many
SELECT limit_key, window_starts_at, window_ends_at, adjusted, reached_at, updated_at
FROM billing.limit_windows
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = sqlc.arg(customer_id)::uuid
  AND limit_key = sqlc.arg(limit_key)::text AND window_starts_at >= sqlc.arg(window_starts_at)::timestamptz
ORDER BY window_starts_at;

-- An adjustment adds to one window's capacity; the window opens if it has
-- no row yet.
-- name: AdjustLimitWindow :exec
INSERT INTO billing.limit_windows AS w (merchant_id, customer_id, limit_key, window_starts_at, window_ends_at, capacity, adjusted)
VALUES (
    sqlc.arg(merchant_id)::uuid, sqlc.arg(customer_id)::uuid, sqlc.arg(limit_key)::text,
    sqlc.arg(window_starts_at)::timestamptz, sqlc.narg(window_ends_at)::timestamptz, sqlc.arg(capacity)::bigint, sqlc.arg(amount)::bigint
)
ON CONFLICT (merchant_id, customer_id, limit_key, window_starts_at) DO UPDATE SET
    adjusted = w.adjusted + EXCLUDED.adjusted, capacity = EXCLUDED.capacity, updated_at = now();

-- name: EnsureLimitWindow :exec
INSERT INTO billing.limit_windows (merchant_id, customer_id, limit_key, window_starts_at, window_ends_at, capacity, adjusted, created_at, updated_at)
VALUES (
    sqlc.arg(merchant_id)::uuid, sqlc.arg(customer_id)::uuid, sqlc.arg(limit_key)::text,
    sqlc.arg(window_starts_at)::timestamptz, sqlc.narg(window_ends_at)::timestamptz, sqlc.arg(capacity)::bigint, 0,
    sqlc.arg(as_of)::timestamptz, sqlc.arg(as_of)::timestamptz
)
ON CONFLICT (merchant_id, customer_id, limit_key, window_starts_at) DO NOTHING;

-- The first time a read found a window's usage and holds at its capacity,
-- and the capacity then.
-- name: ReachLimitWindow :exec
UPDATE billing.limit_windows
SET capacity = sqlc.arg(capacity)::bigint, reached_at = sqlc.arg(reached_at)::timestamptz, updated_at = sqlc.arg(reached_at)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = sqlc.arg(customer_id)::uuid
  AND limit_key = sqlc.arg(limit_key)::text AND window_starts_at = sqlc.arg(window_starts_at)::timestamptz
  AND reached_at IS NULL;

-- name: GetLimitAdjustment :one
SELECT limit_key, kind, amount, window_starts_at, created_at
FROM billing.limit_adjustments
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = sqlc.arg(customer_id)::uuid
  AND source_id = sqlc.arg(source_id)::text AND created_at >= sqlc.arg(created_since)::timestamptz;

-- A source id past the replay horizon names a new adjustment.
-- name: RecordLimitAdjustment :exec
INSERT INTO billing.limit_adjustments (merchant_id, customer_id, source_id, limit_key, kind, amount, window_starts_at, created_at)
VALUES (
    sqlc.arg(merchant_id)::uuid, sqlc.arg(customer_id)::uuid, sqlc.arg(source_id)::text, sqlc.arg(limit_key)::text,
    sqlc.arg(kind)::text, sqlc.arg(amount)::bigint, sqlc.arg(window_starts_at)::timestamptz, sqlc.arg(created_at)::timestamptz
)
ON CONFLICT (merchant_id, customer_id, source_id) DO UPDATE SET limit_key = EXCLUDED.limit_key, kind = EXCLUDED.kind, amount = EXCLUDED.amount,
    window_starts_at = EXCLUDED.window_starts_at, created_at = EXCLUDED.created_at;

-- name: LatestCalendarLimitReset :one
SELECT window_starts_at FROM billing.limit_adjustments
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = sqlc.arg(customer_id)::uuid
  AND limit_key = sqlc.arg(limit_key)::text AND kind = 'reset'
  AND window_starts_at > sqlc.arg(calendar_start)::timestamptz AND window_starts_at <= sqlc.arg(at)::timestamptz
ORDER BY window_starts_at DESC
LIMIT 1;

-- name: ListCalendarLimitResets :many
SELECT customer_id, limit_key, window_starts_at FROM billing.limit_adjustments
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = ANY(sqlc.arg(customer_ids)::uuid[])
  AND kind = 'reset' AND window_starts_at >= sqlc.arg(since)::timestamptz
ORDER BY window_starts_at DESC;

-- A limit window's row; holds lock their windows in key order.
-- name: GetLimitWindowForUpdate :one
SELECT limit_key, window_starts_at, window_ends_at, capacity, adjusted, reached_at, updated_at
FROM billing.limit_windows
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = sqlc.arg(customer_id)::uuid
  AND limit_key = sqlc.arg(limit_key)::text AND window_starts_at = sqlc.arg(window_starts_at)::timestamptz
FOR UPDATE;
