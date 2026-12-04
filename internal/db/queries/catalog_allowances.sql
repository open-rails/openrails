-- name: ListCatalogAllowances :many
SELECT l.key, COALESCE(l.meter_key, CASE WHEN l.rated_spend THEN 'rated-spend' ELSE '' END)::text AS meter_key, l.currency, l.amount, l.levels,
       l.usage_period_interval, l.usage_period_anchor, l.usage_period_kind, l.overage, l.overrun,
       l.max_rollover_amount, l.min_rollover_amount, l.preserve_overage_at_reset, l.revision, l.created_at, l.updated_at
FROM billing.catalog_allowances l
WHERE l.merchant_id = sqlc.arg(merchant_id)::uuid
ORDER BY l.key;

-- name: PageCatalogAllowances :many
SELECT l.key, COALESCE(l.meter_key, CASE WHEN l.rated_spend THEN 'rated-spend' ELSE '' END)::text AS meter_key, l.currency, l.amount, l.levels,
       l.usage_period_interval, l.usage_period_anchor, l.usage_period_kind, l.overage, l.overrun,
       l.max_rollover_amount, l.min_rollover_amount, l.preserve_overage_at_reset, l.revision, l.created_at, l.updated_at
FROM billing.catalog_allowances l
WHERE l.merchant_id = sqlc.arg(merchant_id)::uuid
  AND (sqlc.narg(after_key)::text IS NULL OR l.key > sqlc.narg(after_key)::text)
ORDER BY l.key
LIMIT sqlc.arg(fetch_limit)::int;

-- name: GetCatalogAllowance :one
SELECT l.key, COALESCE(l.meter_key, CASE WHEN l.rated_spend THEN 'rated-spend' ELSE '' END)::text AS meter_key, l.currency, l.amount, l.levels,
       l.usage_period_interval, l.usage_period_anchor, l.usage_period_kind, l.overage, l.overrun,
       l.max_rollover_amount, l.min_rollover_amount, l.preserve_overage_at_reset, l.revision, l.created_at, l.updated_at
FROM billing.catalog_allowances l
WHERE l.merchant_id = sqlc.arg(merchant_id)::uuid AND l.key = sqlc.arg(allowance_key)::text;

-- name: UpsertCatalogAllowance :execrows
-- Writes an allowance and, when it changed, its revision's version, in
-- force from effective_from.
WITH up AS (
    INSERT INTO billing.catalog_allowances AS prior (merchant_id, key, meter_key, rated_spend, currency, amount, levels,
        usage_period_interval, usage_period_anchor, usage_period_kind, overage, overrun, max_rollover_amount, min_rollover_amount, preserve_overage_at_reset)
    VALUES (
        sqlc.arg(merchant_id)::uuid, sqlc.arg(allowance_key)::text, sqlc.narg(meter_key)::text, sqlc.arg(rated_spend)::boolean, sqlc.narg(currency)::text,
        sqlc.arg(amount)::bigint, sqlc.arg(levels)::jsonb, sqlc.narg(usage_period_interval)::text, sqlc.narg(usage_period_anchor)::text,
        sqlc.narg(usage_period_kind)::text, sqlc.arg(overage)::text, sqlc.arg(overrun)::text, sqlc.arg(max_rollover_amount)::bigint,
        sqlc.arg(min_rollover_amount)::bigint, sqlc.arg(preserve_overage_at_reset)::boolean
    )
    ON CONFLICT (merchant_id, key) DO UPDATE SET
        meter_key = EXCLUDED.meter_key, rated_spend = EXCLUDED.rated_spend, currency = EXCLUDED.currency, amount = EXCLUDED.amount, levels = EXCLUDED.levels,
        usage_period_interval = EXCLUDED.usage_period_interval, usage_period_anchor = EXCLUDED.usage_period_anchor, usage_period_kind = EXCLUDED.usage_period_kind,
        overage = EXCLUDED.overage, overrun = EXCLUDED.overrun, max_rollover_amount = EXCLUDED.max_rollover_amount,
        min_rollover_amount = EXCLUDED.min_rollover_amount, preserve_overage_at_reset = EXCLUDED.preserve_overage_at_reset,
        updated_at = now(), revision = prior.revision + 1
    WHERE ROW(prior.meter_key, prior.rated_spend, prior.currency, prior.amount, prior.levels, prior.usage_period_interval, prior.usage_period_anchor,
            prior.usage_period_kind, prior.overage, prior.overrun, prior.max_rollover_amount, prior.min_rollover_amount, prior.preserve_overage_at_reset)
        IS DISTINCT FROM ROW(EXCLUDED.meter_key, EXCLUDED.rated_spend, EXCLUDED.currency, EXCLUDED.amount, EXCLUDED.levels, EXCLUDED.usage_period_interval,
            EXCLUDED.usage_period_anchor, EXCLUDED.usage_period_kind, EXCLUDED.overage, EXCLUDED.overrun, EXCLUDED.max_rollover_amount,
            EXCLUDED.min_rollover_amount, EXCLUDED.preserve_overage_at_reset)
    RETURNING prior.merchant_id, prior.key, prior.revision, prior.amount, prior.levels
)
INSERT INTO billing.catalog_allowance_versions (merchant_id, allowance_key, revision, amount, levels, effective_from)
SELECT up.merchant_id, up.key, up.revision, up.amount, up.levels, sqlc.arg(effective_from)::timestamptz FROM up;

-- The versions of allowances among keys, by key and revision.
-- name: ListCatalogAllowanceVersions :many
SELECT allowance_key, amount, levels, effective_from
FROM billing.catalog_allowance_versions
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND allowance_key = ANY(sqlc.arg(keys)::text[])
ORDER BY allowance_key, revision;

-- name: ListCatalogAllowancesUsingMeters :many
SELECT l.key FROM billing.catalog_allowances l
WHERE l.merchant_id = sqlc.arg(merchant_id)::uuid AND l.meter_key = ANY(sqlc.arg(meter_keys)::text[])
ORDER BY l.key;

-- The boolean entitlements the allowances' levels name that customers hold
-- at at, one row per customer and entitlement: every customer's
-- (default_entitlements), a trust tier's of the customer's
-- (tier_customer_ids, tiers), or a live window's product. Each customer
-- also has one row with an empty entitlement: since is when its record
-- began (the epoch without one).
-- name: ListCustomersLevelEntitlements :many
WITH c AS (
    SELECT DISTINCT x.id FROM unnest(sqlc.arg(customer_ids)::uuid[]) AS x(id)
), ct AS (
    SELECT x.customer_id, x.tier FROM unnest(sqlc.arg(tier_customer_ids)::uuid[], sqlc.arg(tiers)::text[]) AS x(customer_id, tier)
), named AS (
    SELECT DISTINCT lv->>'entitlement' AS key
    FROM billing.catalog_allowances l CROSS JOIN LATERAL jsonb_array_elements(l.levels) AS lv
    WHERE l.merchant_id = sqlc.arg(merchant_id)::uuid AND lv ? 'entitlement' AND jsonb_typeof(lv->'entitlement') = 'string'
), held AS (
    SELECT c.id AS customer_id, g.entitlements
    FROM c
    JOIN billing.catalog_grants g ON g.merchant_id = sqlc.arg(merchant_id)::uuid
        AND (g.tier = '' OR EXISTS (SELECT 1 FROM ct WHERE ct.customer_id = c.id AND ct.tier = g.tier))
    UNION ALL
    SELECT pa.customer_id, p.entitlements
    FROM billing.product_access pa
    JOIN billing.products p ON p.merchant_id = pa.merchant_id AND p.id = pa.product_id
    WHERE pa.merchant_id = sqlc.arg(merchant_id)::uuid AND pa.customer_id = ANY(sqlc.arg(customer_ids)::uuid[])
      AND pa.revoked_at IS NULL AND pa.deleted_at IS NULL AND pa.starts_at <= sqlc.arg(at)::timestamptz
      AND (pa.ends_at IS NULL OR pa.ends_at > sqlc.arg(at)::timestamptz)
)
SELECT DISTINCT h.customer_id::uuid AS customer_id, n.key::text AS entitlement, 'epoch'::timestamptz AS since
FROM held h JOIN named n ON h.entitlements @> ARRAY[n.key]::text[]
UNION ALL
SELECT c.id::uuid, ''::text, COALESCE(cu.created_at, 'epoch'::timestamptz)::timestamptz
FROM c LEFT JOIN billing.customers cu ON cu.merchant_id = sqlc.arg(merchant_id)::uuid AND cu.id = c.id
ORDER BY 1, 2;

-- name: ListCustomersProductEntitlementIntervals :many
-- When customers' products gave them the boolean entitlements the
-- allowances' levels name, from held_from on: a product's access from its
-- start until it ended or was revoked (ends_at NULL: still).
WITH named AS (
    SELECT DISTINCT lv->>'entitlement' AS key
    FROM billing.catalog_allowances l CROSS JOIN LATERAL jsonb_array_elements(l.levels) AS lv
    WHERE l.merchant_id = sqlc.arg(merchant_id)::uuid AND lv ? 'entitlement' AND jsonb_typeof(lv->'entitlement') = 'string'
)
SELECT pa.customer_id::uuid AS customer_id, n.key::text AS entitlement, pa.starts_at::timestamptz AS starts_at, LEAST(pa.ends_at, pa.revoked_at) AS ends_at
FROM billing.product_access pa
JOIN billing.products p ON p.merchant_id = pa.merchant_id AND p.id = pa.product_id
JOIN named n ON p.entitlements @> ARRAY[n.key]::text[]
WHERE pa.merchant_id = sqlc.arg(merchant_id)::uuid AND pa.customer_id = ANY(sqlc.arg(customer_ids)::uuid[]) AND pa.deleted_at IS NULL
  AND (LEAST(pa.ends_at, pa.revoked_at) IS NULL OR LEAST(pa.ends_at, pa.revoked_at) > sqlc.arg(held_from)::timestamptz)
ORDER BY 1, 2, 3;

-- The catalog's grants as each revision gave them, by tier and revision.
-- name: ListCatalogGrantVersions :many
SELECT tier, entitlements::text[] AS entitlements, effective_from
FROM billing.catalog_grant_versions
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
ORDER BY tier, revision;

-- Customers' trust tier changes, by customer, currency and instant.
-- name: ListCustomersTierChanges :many
SELECT customer_id, currency, changed_at, assigned_tier, earned_tier
FROM billing.tier_changes
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = ANY(sqlc.arg(customer_ids)::uuid[])
ORDER BY customer_id, changed_at, currency;

-- Whether an allowance has a customer's grant or log row, and where the
-- fold job read ended windows through (the epoch before its first pass):
-- the event store's usage of windows that ended after it may not be folded
-- yet.
-- name: AllowanceUse :one
SELECT (EXISTS (
    SELECT 1 FROM billing.allowance_balances
    WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND allowance_key = sqlc.arg(allowance_key)::text
) OR EXISTS (
    SELECT 1 FROM billing.allowance_log
    WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND allowance_key = sqlc.arg(allowance_key)::text
))::boolean AS used,
    COALESCE((SELECT m.allowances_folded_through FROM billing.merchants m WHERE m.id = sqlc.arg(merchant_id)::uuid), 'epoch'::timestamptz)::timestamptz AS folded_through;

-- The start of the customer's earliest live subscription, to a product
-- granting one of entitlements when any is named: what a
-- subscription-anchored window tiles from. One no read has dated anchors at
-- its period's end, on its own cycle.
-- name: GetAllowanceSubscriptionAnchor :one
SELECT COALESCE(s.started_at, s.current_period_ends_at)::timestamptz AS anchor_at
FROM billing.subscriptions s
JOIN billing.products p ON p.merchant_id = s.merchant_id AND p.id = s.product_id
WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid AND s.customer_id = sqlc.arg(customer_id)::uuid
  AND s.ended_at IS NULL AND s.deleted_at IS NULL AND s.status <> 'pending'
  AND (cardinality(sqlc.arg(entitlements)::text[]) = 0 OR p.entitlements && sqlc.arg(entitlements)::text[])
  AND COALESCE(s.started_at, s.current_period_ends_at) IS NOT NULL
ORDER BY anchor_at
LIMIT 1;

-- name: ListAllowanceSubscriptionAnchors :many
-- GetAllowanceSubscriptionAnchor for many customers at once: each live
-- subscription of theirs, with what its product grants.
SELECT s.customer_id, p.entitlements::text[] AS entitlements, COALESCE(s.started_at, s.current_period_ends_at)::timestamptz AS anchor_at
FROM billing.subscriptions s
JOIN billing.products p ON p.merchant_id = s.merchant_id AND p.id = s.product_id
WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid AND s.customer_id = ANY(sqlc.arg(customer_ids)::uuid[])
  AND s.ended_at IS NULL AND s.deleted_at IS NULL AND s.status <> 'pending'
  AND COALESCE(s.started_at, s.current_period_ends_at) IS NOT NULL
ORDER BY s.customer_id, anchor_at;

-- Allowance keys among keys: what an entitlement list or a product may not
-- grant.
-- name: ListAllowanceKeysAmong :many
SELECT l.key FROM billing.catalog_allowances l
WHERE l.merchant_id = sqlc.arg(merchant_id)::uuid AND l.key = ANY(sqlc.arg(keys)::text[])
ORDER BY l.key;

-- Whether a product or an entitlement list grants key: an allowance's key,
-- which none may.
-- name: EntitlementKeyGranted :one
SELECT (EXISTS (
    SELECT 1 FROM billing.products p
    WHERE p.merchant_id = sqlc.arg(merchant_id)::uuid AND p.entitlements @> ARRAY[sqlc.arg(key)::text]
) OR EXISTS (
    SELECT 1 FROM billing.catalog_grants g
    WHERE g.merchant_id = sqlc.arg(merchant_id)::uuid AND g.entitlements @> ARRAY[sqlc.arg(key)::text]
))::boolean AS granted;

-- The trust tiers allowances' levels name, by allowance: what the
-- merchant's settings may not stop declaring.
-- name: ListAllowanceLevelTiers :many
SELECT DISTINCT l.key AS allowance_key, (lv->>'tier')::text AS tier
FROM billing.catalog_allowances l CROSS JOIN LATERAL jsonb_array_elements(l.levels) AS lv
WHERE l.merchant_id = sqlc.arg(merchant_id)::uuid AND lv ? 'tier'
ORDER BY 1, 2;

-- The keys some trust tier's grant names: entitlements whose holders depend
-- on the customer's tier.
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
-- Writes a grant and, when it changed, its revision's version, in force
-- from effective_from.
WITH up AS (
    INSERT INTO billing.catalog_grants AS prior (merchant_id, tier, entitlements)
    VALUES (sqlc.arg(merchant_id)::uuid, sqlc.arg(tier)::text, sqlc.arg(entitlements)::text[])
    ON CONFLICT (merchant_id, tier) DO UPDATE SET
        entitlements = EXCLUDED.entitlements, updated_at = now(), revision = prior.revision + 1
    WHERE prior.entitlements IS DISTINCT FROM EXCLUDED.entitlements
    RETURNING prior.merchant_id, prior.tier, prior.revision, prior.entitlements
)
INSERT INTO billing.catalog_grant_versions (merchant_id, tier, revision, entitlements, effective_from)
SELECT up.merchant_id, up.tier, up.revision, up.entitlements, sqlc.arg(effective_from)::timestamptz FROM up;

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
