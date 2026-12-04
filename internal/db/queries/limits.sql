-- name: ListCatalogLimits :many
SELECT l.key, COALESCE(l.meter_key, 'rated-spend')::text AS meter_key, l.capacity, l.unit,
       l.reset_kind, l.window_seconds, l.reset_anchor, l.overrun, l.rollover, l.max_balance, l.revision, l.created_at, l.updated_at
FROM billing.catalog_limits l
WHERE l.merchant_id = sqlc.arg(merchant_id)::uuid
ORDER BY l.key;

-- name: PageCatalogLimits :many
SELECT l.key, COALESCE(l.meter_key, 'rated-spend')::text AS meter_key, l.capacity, l.unit,
       l.reset_kind, l.window_seconds, l.reset_anchor, l.overrun, l.rollover, l.max_balance, l.revision, l.created_at, l.updated_at
FROM billing.catalog_limits l
WHERE l.merchant_id = sqlc.arg(merchant_id)::uuid
  AND (sqlc.narg(after_key)::text IS NULL OR l.key > sqlc.narg(after_key)::text)
ORDER BY l.key
LIMIT sqlc.arg(fetch_limit)::int;

-- name: GetCatalogLimit :one
SELECT l.key, COALESCE(l.meter_key, 'rated-spend')::text AS meter_key, l.capacity, l.unit,
       l.reset_kind, l.window_seconds, l.reset_anchor, l.overrun, l.rollover, l.max_balance, l.revision, l.created_at, l.updated_at
FROM billing.catalog_limits l
WHERE l.merchant_id = sqlc.arg(merchant_id)::uuid AND l.key = sqlc.arg(limit_key)::text;

-- name: UpsertCatalogLimit :execrows
INSERT INTO billing.catalog_limits AS prior (merchant_id, key, meter_key, capacity, unit, reset_kind, window_seconds, reset_anchor, overrun, rollover, max_balance)
VALUES (
    sqlc.arg(merchant_id)::uuid, sqlc.arg(limit_key)::text, sqlc.narg(meter_key)::text, sqlc.arg(capacity)::bigint,
    sqlc.arg(unit)::text, sqlc.arg(reset_kind)::text, sqlc.narg(window_seconds)::int, sqlc.narg(reset_anchor)::text, sqlc.arg(overrun)::text,
    sqlc.arg(rollover)::boolean, sqlc.narg(max_balance)::bigint
)
ON CONFLICT (merchant_id, key) DO UPDATE SET
    meter_key = EXCLUDED.meter_key, capacity = EXCLUDED.capacity, unit = EXCLUDED.unit,
    reset_kind = EXCLUDED.reset_kind, window_seconds = EXCLUDED.window_seconds, reset_anchor = EXCLUDED.reset_anchor,
    overrun = EXCLUDED.overrun, rollover = EXCLUDED.rollover, max_balance = EXCLUDED.max_balance, updated_at = now(), revision = prior.revision + 1
WHERE ROW(prior.meter_key, prior.capacity, prior.unit, prior.reset_kind, prior.window_seconds, prior.reset_anchor, prior.overrun, prior.rollover, prior.max_balance)
    IS DISTINCT FROM ROW(EXCLUDED.meter_key, EXCLUDED.capacity, EXCLUDED.unit, EXCLUDED.reset_kind, EXCLUDED.window_seconds, EXCLUDED.reset_anchor, EXCLUDED.overrun, EXCLUDED.rollover, EXCLUDED.max_balance);

-- name: ListCatalogLimitsUsingMeters :many
SELECT l.key FROM billing.catalog_limits l
WHERE l.merchant_id = sqlc.arg(merchant_id)::uuid AND l.meter_key = ANY(sqlc.arg(meter_keys)::text[])
ORDER BY l.key;

-- The declared limits the customer holds at at, one row per grant: every
-- customer's (tier ''), a live window's product (tier ''), or one of tiers.
-- name: ListCustomerHeldLimits :many
WITH grants AS (
    SELECT g.tier, g.entitlements FROM billing.catalog_grants g
    WHERE g.merchant_id = sqlc.arg(merchant_id)::uuid AND (g.tier = '' OR g.tier = ANY(sqlc.arg(tiers)::text[]))
    UNION ALL
    SELECT ''::text, p.entitlements FROM billing.product_access pa
    JOIN billing.products p ON p.merchant_id = pa.merchant_id AND p.id = pa.product_id
    WHERE pa.merchant_id = sqlc.arg(merchant_id)::uuid AND pa.customer_id = sqlc.arg(customer_id)::uuid
      AND pa.revoked_at IS NULL AND pa.deleted_at IS NULL AND pa.starts_at <= sqlc.arg(at)::timestamptz
      AND (pa.ends_at IS NULL OR pa.ends_at > sqlc.arg(at)::timestamptz)
)
SELECT DISTINCT l.key AS limit_key, g.tier::text AS tier
FROM billing.catalog_limits l
JOIN grants g ON g.entitlements @> ARRAY[l.key]::text[]
WHERE l.merchant_id = sqlc.arg(merchant_id)::uuid
ORDER BY l.key, tier;

-- The start of the customer's earliest live subscription to a product that
-- grants one of limit_keys: what a subscription-anchored window tiles from.
-- One no read has dated anchors at its period's end, on its own cycle.
-- name: GetLimitSubscriptionAnchor :one
SELECT COALESCE(s.started_at, s.current_period_ends_at)::timestamptz AS anchor_at
FROM billing.subscriptions s
JOIN billing.products p ON p.merchant_id = s.merchant_id AND p.id = s.product_id
WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid AND s.customer_id = sqlc.arg(customer_id)::uuid
  AND s.ended_at IS NULL AND s.deleted_at IS NULL AND s.status <> 'pending'
  AND p.entitlements && sqlc.arg(limit_keys)::text[]
ORDER BY anchor_at
LIMIT 1;

-- The keys some trust tier's grant names: limits whose holders depend on
-- the customer's tier.
-- name: ListTierGrantedKeys :many
SELECT DISTINCT k.key::text AS entitlement
FROM billing.catalog_grants g
CROSS JOIN LATERAL unnest(g.entitlements) AS k(key)
WHERE g.merchant_id = sqlc.arg(merchant_id)::uuid AND g.tier <> ''
ORDER BY 1;

-- name: ListCatalogGrants :many
SELECT tier, entitlements, revision, created_at, updated_at
FROM billing.catalog_grants
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
ORDER BY tier;

-- name: UpsertCatalogGrant :execrows
INSERT INTO billing.catalog_grants AS prior (merchant_id, tier, entitlements)
VALUES (sqlc.arg(merchant_id)::uuid, sqlc.arg(tier)::text, sqlc.arg(entitlements)::text[])
ON CONFLICT (merchant_id, tier) DO UPDATE SET
    entitlements = EXCLUDED.entitlements, updated_at = now(), revision = prior.revision + 1
WHERE prior.entitlements IS DISTINCT FROM EXCLUDED.entitlements;

-- name: MeterHasMeteredPrice :one
SELECT EXISTS (
    SELECT 1 FROM billing.prices
    WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND meter_key = sqlc.arg(meter_key)::text
      AND kind = 'metered' AND NOT archived AND deleted_at IS NULL
);

-- Whether a declared meter reads the event type.
-- name: EventTypeMetered :one
SELECT EXISTS (
    SELECT 1 FROM billing.catalog_meters
    WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND COALESCE(NULLIF(event_type, ''), key) = sqlc.arg(event_type)::text
);
