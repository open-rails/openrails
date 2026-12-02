-- name: ListCatalogLimits :many
SELECT l.key, COALESCE(l.product_id, '00000000-0000-0000-0000-000000000000'::uuid)::uuid AS product_id,
       COALESCE(p.key, '')::text AS product_key, COALESCE(l.tier, '')::text AS tier,
       COALESCE(l.meter_key, 'rated-spend')::text AS meter_key, l.capacity, l.unit,
       l.reset_kind, l.window_seconds, l.reset_anchor, l.overrun, l.revision, l.created_at, l.updated_at
FROM billing.catalog_limits l
LEFT JOIN billing.products p ON p.merchant_id = l.merchant_id AND p.id = l.product_id
WHERE l.merchant_id = sqlc.arg(merchant_id)::uuid
ORDER BY l.key;

-- name: PageCatalogLimits :many
SELECT l.key, COALESCE(l.product_id, '00000000-0000-0000-0000-000000000000'::uuid)::uuid AS product_id,
       COALESCE(p.key, '')::text AS product_key, COALESCE(l.tier, '')::text AS tier,
       COALESCE(l.meter_key, 'rated-spend')::text AS meter_key, l.capacity, l.unit,
       l.reset_kind, l.window_seconds, l.reset_anchor, l.overrun, l.revision, l.created_at, l.updated_at
FROM billing.catalog_limits l
LEFT JOIN billing.products p ON p.merchant_id = l.merchant_id AND p.id = l.product_id
WHERE l.merchant_id = sqlc.arg(merchant_id)::uuid
  AND (sqlc.narg(after_key)::text IS NULL OR l.key > sqlc.narg(after_key)::text)
ORDER BY l.key
LIMIT sqlc.arg(fetch_limit)::int;

-- name: GetCatalogLimit :one
SELECT l.key, COALESCE(l.product_id, '00000000-0000-0000-0000-000000000000'::uuid)::uuid AS product_id,
       COALESCE(p.key, '')::text AS product_key, COALESCE(l.tier, '')::text AS tier,
       COALESCE(l.meter_key, 'rated-spend')::text AS meter_key, l.capacity, l.unit,
       l.reset_kind, l.window_seconds, l.reset_anchor, l.overrun, l.revision, l.created_at, l.updated_at
FROM billing.catalog_limits l
LEFT JOIN billing.products p ON p.merchant_id = l.merchant_id AND p.id = l.product_id
WHERE l.merchant_id = sqlc.arg(merchant_id)::uuid AND l.key = sqlc.arg(limit_key)::text;

-- name: UpsertCatalogLimit :execrows
INSERT INTO billing.catalog_limits AS prior (merchant_id, key, product_id, tier, meter_key, capacity, unit, reset_kind, window_seconds, reset_anchor, overrun)
VALUES (
    sqlc.arg(merchant_id)::uuid, sqlc.arg(limit_key)::text, sqlc.narg(product_id)::uuid, sqlc.narg(tier)::text, sqlc.narg(meter_key)::text, sqlc.arg(capacity)::bigint,
    sqlc.arg(unit)::text, sqlc.arg(reset_kind)::text, sqlc.narg(window_seconds)::int, sqlc.narg(reset_anchor)::text, sqlc.arg(overrun)::text
)
ON CONFLICT (merchant_id, key) DO UPDATE SET
    product_id = EXCLUDED.product_id, tier = EXCLUDED.tier, meter_key = EXCLUDED.meter_key, capacity = EXCLUDED.capacity, unit = EXCLUDED.unit,
    reset_kind = EXCLUDED.reset_kind, window_seconds = EXCLUDED.window_seconds, reset_anchor = EXCLUDED.reset_anchor,
    overrun = EXCLUDED.overrun, updated_at = now(), revision = prior.revision + 1
WHERE ROW(prior.product_id, prior.tier, prior.meter_key, prior.capacity, prior.unit, prior.reset_kind, prior.window_seconds, prior.reset_anchor, prior.overrun)
    IS DISTINCT FROM ROW(EXCLUDED.product_id, EXCLUDED.tier, EXCLUDED.meter_key, EXCLUDED.capacity, EXCLUDED.unit, EXCLUDED.reset_kind, EXCLUDED.window_seconds, EXCLUDED.reset_anchor, EXCLUDED.overrun);

-- name: CatalogLimitHasWindows :one
SELECT EXISTS (
    SELECT 1 FROM billing.limit_windows
    WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND limit_key = sqlc.arg(limit_key)::text
);

-- name: ListCatalogLimitsUsingMeters :many
SELECT l.key FROM billing.catalog_limits l
WHERE l.merchant_id = sqlc.arg(merchant_id)::uuid AND l.meter_key = ANY(sqlc.arg(meter_keys)::text[])
ORDER BY l.key;

-- The customer's limits from its live products and effective tiers. A higher product tier replaces lower tiers in its product group.
-- name: ListCustomerLimitCapacities :many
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
FROM billing.catalog_limits pl
LEFT JOIN active p ON p.id = pl.product_id
WHERE pl.merchant_id = sqlc.arg(merchant_id)::uuid
  AND (pl.tier = ANY(sqlc.arg(tiers)::text[]) OR
       (p.id IS NOT NULL AND NOT EXISTS (
           SELECT 1 FROM active higher WHERE higher.tier_group = p.tier_group AND higher.tier_rank > p.tier_rank)))
ORDER BY pl.key;

-- The start of the customer's earliest live subscription to a product that
-- gives the limit capacity: what a subscription-anchored window tiles from.
-- One no read has dated anchors at its period's end, on its own cycle.
-- name: GetLimitSubscriptionAnchor :one
SELECT COALESCE(s.started_at, s.current_period_ends_at)::timestamptz AS anchor_at
FROM billing.subscriptions s
JOIN billing.catalog_limits pl
  ON pl.merchant_id = s.merchant_id AND pl.product_id = s.product_id AND pl.key = sqlc.arg(limit_key)::text
WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid AND s.customer_id = sqlc.arg(customer_id)::uuid
  AND s.ended_at IS NULL AND s.deleted_at IS NULL AND s.status <> 'pending'
ORDER BY anchor_at
LIMIT 1;

-- Each limit's newest window start of the customer: a first-use window's,
-- or a staff reset's.
-- name: ListLatestLimitWindows :many
SELECT DISTINCT ON (limit_key) limit_key, window_starts_at, window_ends_at
FROM billing.limit_windows
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = sqlc.arg(customer_id)::uuid
ORDER BY limit_key, window_starts_at DESC;

-- name: GetLimitWindow :one
SELECT limit_key, window_starts_at, window_ends_at
FROM billing.limit_windows
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = sqlc.arg(customer_id)::uuid
  AND limit_key = sqlc.arg(limit_key)::text AND window_starts_at = sqlc.arg(window_starts_at)::timestamptz;

-- The start of a first-use window usage opens.
-- name: EnsureLimitWindow :exec
INSERT INTO billing.limit_windows (merchant_id, customer_id, limit_key, window_starts_at, window_ends_at, created_at)
VALUES (
    sqlc.arg(merchant_id)::uuid, sqlc.arg(customer_id)::uuid, sqlc.arg(limit_key)::text,
    sqlc.arg(window_starts_at)::timestamptz, sqlc.arg(window_ends_at)::timestamptz, sqlc.arg(as_of)::timestamptz
)
ON CONFLICT (merchant_id, customer_id, limit_key, window_starts_at) DO NOTHING;

-- The customer's latest window start of a limit in (after, at]: a staff
-- reset inside a calendar window.
-- name: LatestLimitWindowStart :one
SELECT window_starts_at FROM billing.limit_windows
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = sqlc.arg(customer_id)::uuid
  AND limit_key = sqlc.arg(limit_key)::text
  AND window_starts_at > sqlc.arg(after)::timestamptz AND window_starts_at <= sqlc.arg(at)::timestamptz
ORDER BY window_starts_at DESC
LIMIT 1;

-- name: GetLimitReset :one
SELECT limit_key FROM billing.limit_windows
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = sqlc.arg(customer_id)::uuid
  AND source_id = sqlc.arg(source_id)::text;

-- A staff reset: the customer's calendar window restarts at window_starts_at.
-- name: RecordLimitReset :exec
INSERT INTO billing.limit_windows (merchant_id, customer_id, limit_key, window_starts_at, window_ends_at, source_id, created_at)
VALUES (sqlc.arg(merchant_id)::uuid, sqlc.arg(customer_id)::uuid, sqlc.arg(limit_key)::text,
    sqlc.arg(window_starts_at)::timestamptz, sqlc.arg(window_ends_at)::timestamptz, sqlc.arg(source_id)::text,
    sqlc.arg(window_starts_at)::timestamptz)
ON CONFLICT (merchant_id, customer_id, limit_key, window_starts_at) DO NOTHING;

-- name: ListLimitResets :many
SELECT customer_id, limit_key, window_starts_at FROM billing.limit_windows
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = ANY(sqlc.arg(customer_ids)::uuid[])
  AND source_id IS NOT NULL AND window_starts_at >= sqlc.arg(since)::timestamptz
ORDER BY window_starts_at DESC;

-- For each product limit, how long the customer held its product, among
-- access that started by at: a lapsed grant's limits count usage in the
-- windows it reached. Indefinite: access with no end, not revoked (its row
-- reads its start in held_until).
-- name: ListLimitGrantEnds :many
SELECT l.key AS limit_key,
       bool_or(pa.ends_at IS NULL AND pa.revoked_at IS NULL)::boolean AS indefinite,
       MAX(COALESCE(LEAST(pa.ends_at, pa.revoked_at), pa.starts_at))::timestamptz AS held_until
FROM billing.product_access pa
JOIN billing.catalog_limits l ON l.merchant_id = pa.merchant_id AND l.product_id = pa.product_id
WHERE pa.merchant_id = sqlc.arg(merchant_id)::uuid AND pa.customer_id = sqlc.arg(customer_id)::uuid
  AND pa.deleted_at IS NULL AND pa.starts_at <= sqlc.arg(at)::timestamptz
GROUP BY l.key;
