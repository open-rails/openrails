-- Declarative catalog definitions: the meter/rate-card sync behind catalog
-- applies. Rows follow the merchant's own declarations.

-- name: ListCatalogMeters :many
SELECT key,
       COALESCE(event_type, '')::text AS event_type,
       COALESCE(value_property, '')::text AS value_property,
       COALESCE(aggregation, '')::text AS aggregation,
       COALESCE(unit, '')::text AS unit,
       dimensions
FROM billing.catalog_meters
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
ORDER BY key;

-- name: GetCatalogMeter :one
SELECT key,
       COALESCE(event_type, '')::text AS event_type,
       COALESCE(value_property, '')::text AS value_property,
       COALESCE(aggregation, '')::text AS aggregation,
       COALESCE(unit, '')::text AS unit,
       dimensions
FROM billing.catalog_meters
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND key = sqlc.arg(key)::text;
