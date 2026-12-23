-- Merchant-admin usage-meter catalog reads and lifecycle guards.

-- name: LockUsageMeterKey :exec
SELECT pg_advisory_xact_lock(hashtextextended(sqlc.arg(lock_key)::text, 0));

-- name: UpsertUsageMeter :execrows
INSERT INTO billing.catalog_meters
    (merchant_id, key, event_type, value_property, aggregation, unit, dimensions)
VALUES (
    sqlc.arg(merchant_id), sqlc.arg(meter_key),
    NULLIF(sqlc.arg(event_type)::text, ''), NULLIF(sqlc.arg(value_property)::text, ''),
    NULLIF(sqlc.arg(aggregation)::text, ''), NULLIF(sqlc.arg(unit)::text, ''),
    sqlc.arg(dimensions)::jsonb
)
ON CONFLICT (merchant_id, key) DO UPDATE SET event_type = EXCLUDED.event_type,
    value_property = EXCLUDED.value_property, aggregation = EXCLUDED.aggregation,
    unit = EXCLUDED.unit, dimensions = EXCLUDED.dimensions, updated_at = now(),
    revision = CASE WHEN ROW(catalog_meters.event_type, catalog_meters.value_property, catalog_meters.aggregation, catalog_meters.unit, catalog_meters.dimensions)
        IS DISTINCT FROM ROW(EXCLUDED.event_type, EXCLUDED.value_property, EXCLUDED.aggregation, EXCLUDED.unit, EXCLUDED.dimensions)
        THEN catalog_meters.revision + 1 ELSE catalog_meters.revision END;

-- name: ListUsageMetersWithCatalog :many
SELECT meter.key,
       COALESCE(meter.event_type, '') AS event_type,
       COALESCE(NULLIF(meter.event_type, ''), meter.key) AS effective_event_type,
       COALESCE(meter.value_property, '') AS value_property,
       COALESCE(meter.aggregation, '') AS aggregation,
       COALESCE(meter.unit, '') AS unit,
       meter.dimensions,
       meter.revision,
       meter.created_at,
       meter.updated_at,
       COALESCE((SELECT p.public_id FROM billing.prices p
        JOIN billing.products product ON product.merchant_id = p.merchant_id AND product.id = p.product_id
        WHERE p.merchant_id = meter.merchant_id AND p.meter_key = meter.key
          AND p.kind = 'metered' AND NOT p.archived AND product.tier_group IS NULL
          AND (p.effective_from IS NULL OR p.effective_from <= now())
          AND (p.effective_until IS NULL OR p.effective_until > now())
        ORDER BY p.effective_from DESC NULLS LAST, p.revision DESC, p.id DESC
        LIMIT 1), '')::text AS price_id,
       ARRAY(SELECT plan.public_id FROM billing.prices plan
        JOIN billing.products product ON product.merchant_id = plan.merchant_id AND product.id = plan.product_id
        WHERE plan.merchant_id = meter.merchant_id AND plan.meter_key = meter.key
          AND plan.kind = 'metered' AND NOT plan.archived AND product.tier_group IS NOT NULL
          AND (plan.effective_from IS NULL OR plan.effective_from <= now())
          AND (plan.effective_until IS NULL OR plan.effective_until > now())
        ORDER BY product.tier_group COLLATE "C", product.tier_rank, product.key COLLATE "C")::text[] AS plan_price_ids
FROM billing.catalog_meters meter
WHERE meter.merchant_id = sqlc.arg(merchant_id)
  AND (sqlc.narg(after_key)::text IS NULL OR meter.key > sqlc.narg(after_key)::text)
ORDER BY meter.key
LIMIT sqlc.arg(fetch_limit)::int;

-- name: GetUsageMeterWithCatalog :one
SELECT meter.key,
       COALESCE(meter.event_type, '') AS event_type,
       COALESCE(NULLIF(meter.event_type, ''), meter.key) AS effective_event_type,
       COALESCE(meter.value_property, '') AS value_property,
       COALESCE(meter.aggregation, '') AS aggregation,
       COALESCE(meter.unit, '') AS unit,
       meter.dimensions,
       meter.revision,
       meter.created_at,
       meter.updated_at,
       COALESCE((SELECT p.public_id FROM billing.prices p
        JOIN billing.products product ON product.merchant_id = p.merchant_id AND product.id = p.product_id
        WHERE p.merchant_id = meter.merchant_id AND p.meter_key = meter.key
          AND p.kind = 'metered' AND NOT p.archived AND product.tier_group IS NULL
          AND (p.effective_from IS NULL OR p.effective_from <= now())
          AND (p.effective_until IS NULL OR p.effective_until > now())
        ORDER BY p.effective_from DESC NULLS LAST, p.revision DESC, p.id DESC
        LIMIT 1), '')::text AS price_id,
       ARRAY(SELECT plan.public_id FROM billing.prices plan
        JOIN billing.products product ON product.merchant_id = plan.merchant_id AND product.id = plan.product_id
        WHERE plan.merchant_id = meter.merchant_id AND plan.meter_key = meter.key
          AND plan.kind = 'metered' AND NOT plan.archived AND product.tier_group IS NOT NULL
          AND (plan.effective_from IS NULL OR plan.effective_from <= now())
          AND (plan.effective_until IS NULL OR plan.effective_until > now())
        ORDER BY product.tier_group COLLATE "C", product.tier_rank, product.key COLLATE "C")::text[] AS plan_price_ids
FROM billing.catalog_meters meter
WHERE meter.merchant_id = sqlc.arg(merchant_id)
  AND meter.key = sqlc.arg(meter_key);

-- name: GetUsageMeterForUpdate :one
SELECT key,
       COALESCE(event_type, '') AS event_type,
       COALESCE(value_property, '') AS value_property,
       COALESCE(aggregation, '') AS aggregation,
       COALESCE(unit, '') AS unit,
       dimensions
FROM billing.catalog_meters
WHERE merchant_id = sqlc.arg(merchant_id)
  AND key = sqlc.arg(meter_key)
FOR UPDATE;

-- name: HasMeteredPricingHistory :one
-- A meter may have read the event type under an earlier definition.
WITH pricing_scope AS (
    SELECT m.key
    FROM billing.catalog_meters m
    WHERE m.merchant_id = sqlc.arg(merchant_id)::uuid
      AND COALESCE(NULLIF(m.event_type, ''), m.key) = ANY(sqlc.arg(event_types)::text[])
    UNION
    SELECT c.object_id
    FROM billing.merchant_config_changes c
    WHERE c.merchant_id = sqlc.arg(merchant_id)::uuid AND c.object_type = 'meter'
      AND (c.changes #>> '{fields,event_type,before}' = ANY(sqlc.arg(event_types)::text[])
        OR c.changes #>> '{fields,event_type,after}' = ANY(sqlc.arg(event_types)::text[]))
)
SELECT EXISTS (
    SELECT 1 FROM billing.prices p
    WHERE p.merchant_id = sqlc.arg(merchant_id)::uuid AND p.kind = 'metered'
      AND ((p.product_id = sqlc.arg(product_id)::uuid AND p.key = sqlc.arg(price_key)::text)
           OR p.meter_key IN (SELECT key FROM pricing_scope))
    UNION ALL
    SELECT 1 FROM billing.customer_price_overrides o
    WHERE o.merchant_id = sqlc.arg(merchant_id)::uuid
      AND o.meter_key IN (SELECT key FROM pricing_scope)
) AS established;
