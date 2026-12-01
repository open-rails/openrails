-- Declarative catalog definitions: the meter/rate-card sync behind catalog
-- applies. Rows follow the merchant's own declarations.

-- name: ListCatalogMeters :many
SELECT key,
       COALESCE(event_type, '')::text AS event_type,
       COALESCE(value_property, '')::text AS value_property,
       COALESCE(aggregation, '')::text AS aggregation,
       COALESCE(unit, '')::text AS unit,
       group_by
FROM billing.catalog_meters
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
ORDER BY key;

-- name: DeleteCatalogMeter :execrows
DELETE FROM billing.catalog_meters
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND key = sqlc.arg(meter_key)::text;
