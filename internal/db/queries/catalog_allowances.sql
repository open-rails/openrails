-- name: ListCatalogAllowances :many
SELECT l.key, COALESCE(l.meter_key, 'rated-spend')::text AS meter_key, l.issue_after_reset_amount, l.unit,
       l.usage_period_kind, l.usage_period_window_seconds, l.usage_period_anchor, l.overrun, l.rollover, l.max_balance, l.revision, l.created_at, l.updated_at
FROM billing.catalog_allowances l
WHERE l.merchant_id = sqlc.arg(merchant_id)::uuid
ORDER BY l.key;

-- name: PageCatalogAllowances :many
SELECT l.key, COALESCE(l.meter_key, 'rated-spend')::text AS meter_key, l.issue_after_reset_amount, l.unit,
       l.usage_period_kind, l.usage_period_window_seconds, l.usage_period_anchor, l.overrun, l.rollover, l.max_balance, l.revision, l.created_at, l.updated_at
FROM billing.catalog_allowances l
WHERE l.merchant_id = sqlc.arg(merchant_id)::uuid
  AND (sqlc.narg(after_key)::text IS NULL OR l.key > sqlc.narg(after_key)::text)
ORDER BY l.key
LIMIT sqlc.arg(fetch_limit)::int;

-- name: GetCatalogAllowance :one
SELECT l.key, COALESCE(l.meter_key, 'rated-spend')::text AS meter_key, l.issue_after_reset_amount, l.unit,
       l.usage_period_kind, l.usage_period_window_seconds, l.usage_period_anchor, l.overrun, l.rollover, l.max_balance, l.revision, l.created_at, l.updated_at
FROM billing.catalog_allowances l
WHERE l.merchant_id = sqlc.arg(merchant_id)::uuid AND l.key = sqlc.arg(allowance_key)::text;

-- name: UpsertCatalogAllowance :execrows
INSERT INTO billing.catalog_allowances AS prior (merchant_id, key, meter_key, issue_after_reset_amount, unit, usage_period_kind, usage_period_window_seconds, usage_period_anchor, overrun, rollover, max_balance)
VALUES (
    sqlc.arg(merchant_id)::uuid, sqlc.arg(allowance_key)::text, sqlc.narg(meter_key)::text, sqlc.arg(issue_after_reset_amount)::bigint,
    sqlc.arg(unit)::text, sqlc.arg(usage_period_kind)::text, sqlc.narg(usage_period_window_seconds)::int, sqlc.narg(usage_period_anchor)::text, sqlc.arg(overrun)::text,
    sqlc.arg(rollover)::boolean, sqlc.narg(max_balance)::bigint
)
ON CONFLICT (merchant_id, key) DO UPDATE SET
    meter_key = EXCLUDED.meter_key, issue_after_reset_amount = EXCLUDED.issue_after_reset_amount, unit = EXCLUDED.unit,
    usage_period_kind = EXCLUDED.usage_period_kind, usage_period_window_seconds = EXCLUDED.usage_period_window_seconds, usage_period_anchor = EXCLUDED.usage_period_anchor,
    overrun = EXCLUDED.overrun, rollover = EXCLUDED.rollover, max_balance = EXCLUDED.max_balance, updated_at = now(), revision = prior.revision + 1
WHERE ROW(prior.meter_key, prior.issue_after_reset_amount, prior.unit, prior.usage_period_kind, prior.usage_period_window_seconds, prior.usage_period_anchor, prior.overrun, prior.rollover, prior.max_balance)
    IS DISTINCT FROM ROW(EXCLUDED.meter_key, EXCLUDED.issue_after_reset_amount, EXCLUDED.unit, EXCLUDED.usage_period_kind, EXCLUDED.usage_period_window_seconds, EXCLUDED.usage_period_anchor, EXCLUDED.overrun, EXCLUDED.rollover, EXCLUDED.max_balance);

-- name: ListCatalogAllowancesUsingMeters :many
SELECT l.key FROM billing.catalog_allowances l
WHERE l.merchant_id = sqlc.arg(merchant_id)::uuid AND l.meter_key = ANY(sqlc.arg(meter_keys)::text[])
ORDER BY l.key;

-- The declared allowances customers hold at at, one row per customer,
-- allowance and grant: every customer's (tier ''), a live window's product (tier ''),
-- or one of the customer's tiers (tier_customer_ids, tiers). granted_at is
-- when it began: a product's earliest live window's start; a catalog
-- grant's, the later of the customer's record and the allowance's declaration;
-- the epoch when unknown (no customer record).
-- name: ListCustomersHeldAllowances :many
WITH c AS (
    SELECT DISTINCT x.id FROM unnest(sqlc.arg(customer_ids)::uuid[]) AS x(id)
), ct AS (
    SELECT x.customer_id, x.tier FROM unnest(sqlc.arg(tier_customer_ids)::uuid[], sqlc.arg(tiers)::text[]) AS x(customer_id, tier)
), grants AS (
    SELECT c.id AS customer_id, g.tier, g.entitlements, cu.created_at AS granted_at, true AS catalog
    FROM c
    JOIN billing.catalog_grants g ON g.merchant_id = sqlc.arg(merchant_id)::uuid
        AND (g.tier = '' OR EXISTS (SELECT 1 FROM ct WHERE ct.customer_id = c.id AND ct.tier = g.tier))
    LEFT JOIN billing.customers cu ON cu.merchant_id = sqlc.arg(merchant_id)::uuid AND cu.id = c.id
    UNION ALL
    SELECT pa.customer_id, ''::text, p.entitlements, pa.starts_at, false
    FROM billing.product_access pa
    JOIN billing.products p ON p.merchant_id = pa.merchant_id AND p.id = pa.product_id
    WHERE pa.merchant_id = sqlc.arg(merchant_id)::uuid AND pa.customer_id = ANY(sqlc.arg(customer_ids)::uuid[])
      AND pa.revoked_at IS NULL AND pa.deleted_at IS NULL AND pa.starts_at <= sqlc.arg(at)::timestamptz
      AND (pa.ends_at IS NULL OR pa.ends_at > sqlc.arg(at)::timestamptz)
)
SELECT g.customer_id::uuid AS customer_id, l.key AS allowance_key, g.tier::text AS tier,
       COALESCE(MIN(CASE WHEN g.granted_at IS NULL THEN NULL WHEN g.catalog THEN GREATEST(g.granted_at, l.created_at) ELSE g.granted_at END),
           'epoch'::timestamptz)::timestamptz AS granted_at
FROM billing.catalog_allowances l
JOIN grants g ON g.entitlements @> ARRAY[l.key]::text[]
WHERE l.merchant_id = sqlc.arg(merchant_id)::uuid
GROUP BY g.customer_id, l.key, g.tier
ORDER BY g.customer_id, l.key, tier;

-- When the customer's product access granting each allowance last ended, among
-- the access that started and ended by at.
-- name: ListAllowanceGrantEnds :many
SELECT l.key AS allowance_key, MAX(LEAST(pa.ends_at, pa.revoked_at))::timestamptz AS ended_at
FROM billing.product_access pa
JOIN billing.products p ON p.merchant_id = pa.merchant_id AND p.id = pa.product_id
JOIN billing.catalog_allowances l ON l.merchant_id = pa.merchant_id AND p.entitlements @> ARRAY[l.key]::text[]
WHERE pa.merchant_id = sqlc.arg(merchant_id)::uuid AND pa.customer_id = sqlc.arg(customer_id)::uuid
  AND pa.deleted_at IS NULL AND pa.starts_at <= sqlc.arg(at)::timestamptz
  AND LEAST(pa.ends_at, pa.revoked_at) <= sqlc.arg(at)::timestamptz
GROUP BY l.key;

-- Whether a metered entitlement has a customer's balance or log row.
-- name: AllowanceHasBalances :one
SELECT (EXISTS (
    SELECT 1 FROM billing.allowance_balances
    WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND allowance_key = sqlc.arg(allowance_key)::text
) OR EXISTS (
    SELECT 1 FROM billing.allowance_log
    WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND allowance_key = sqlc.arg(allowance_key)::text
))::boolean AS used;

-- The start of the customer's earliest live subscription to a product that
-- grants one of allowance_keys: what a subscription-anchored window tiles from.
-- One no read has dated anchors at its period's end, on its own cycle.
-- name: GetAllowanceSubscriptionAnchor :one
SELECT COALESCE(s.started_at, s.current_period_ends_at)::timestamptz AS anchor_at
FROM billing.subscriptions s
JOIN billing.products p ON p.merchant_id = s.merchant_id AND p.id = s.product_id
WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid AND s.customer_id = sqlc.arg(customer_id)::uuid
  AND s.ended_at IS NULL AND s.deleted_at IS NULL AND s.status <> 'pending'
  AND p.entitlements && sqlc.arg(allowance_keys)::text[]
ORDER BY anchor_at
LIMIT 1;

-- name: ListAllowanceSubscriptionAnchors :many
-- GetAllowanceSubscriptionAnchor for many customers at once: each live
-- subscription of theirs to a product granting one of allowance_keys, with what
-- its product grants.
SELECT s.customer_id, p.entitlements::text[] AS entitlements, COALESCE(s.started_at, s.current_period_ends_at)::timestamptz AS anchor_at
FROM billing.subscriptions s
JOIN billing.products p ON p.merchant_id = s.merchant_id AND p.id = s.product_id
WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid AND s.customer_id = ANY(sqlc.arg(customer_ids)::uuid[])
  AND s.ended_at IS NULL AND s.deleted_at IS NULL AND s.status <> 'pending'
  AND p.entitlements && sqlc.arg(allowance_keys)::text[]
  AND COALESCE(s.started_at, s.current_period_ends_at) IS NOT NULL
ORDER BY s.customer_id, anchor_at;

-- The keys some trust tier's grant names: allowances whose holders depend on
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
