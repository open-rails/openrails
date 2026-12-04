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
       price.public_id AS price_id,
       ARRAY(SELECT plan.public_id FROM billing.prices plan
        JOIN billing.products product ON product.merchant_id = plan.merchant_id AND product.id = plan.product_id
        WHERE plan.merchant_id = meter.merchant_id AND plan.meter_key = meter.key
          AND plan.kind = 'metered' AND NOT plan.archived AND product.tier_group IS NOT NULL
        ORDER BY product.tier_group COLLATE "C", product.tier_rank, product.key COLLATE "C")::text[] AS plan_price_ids
FROM billing.catalog_meters meter
LEFT JOIN billing.prices price
  ON price.merchant_id = meter.merchant_id AND price.meter_key = meter.key
 AND price.kind = 'metered' AND NOT price.archived
 AND EXISTS (SELECT 1 FROM billing.products product
     WHERE product.merchant_id = price.merchant_id AND product.id = price.product_id AND product.tier_group IS NULL)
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
       price.public_id AS price_id,
       ARRAY(SELECT plan.public_id FROM billing.prices plan
        JOIN billing.products product ON product.merchant_id = plan.merchant_id AND product.id = plan.product_id
        WHERE plan.merchant_id = meter.merchant_id AND plan.meter_key = meter.key
          AND plan.kind = 'metered' AND NOT plan.archived AND product.tier_group IS NOT NULL
        ORDER BY product.tier_group COLLATE "C", product.tier_rank, product.key COLLATE "C")::text[] AS plan_price_ids
FROM billing.catalog_meters meter
LEFT JOIN billing.prices price
  ON price.merchant_id = meter.merchant_id AND price.meter_key = meter.key
 AND price.kind = 'metered' AND NOT price.archived
 AND EXISTS (SELECT 1 FROM billing.products product
     WHERE product.merchant_id = price.merchant_id AND product.id = price.product_id AND product.tier_group IS NULL)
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
