-- billing.customer_price_overrides: bi-temporal per-customer negotiated metered rate overrides.

-- name: CreateCustomerPriceOverride :one
INSERT INTO billing.customer_price_overrides (
    id, merchant_id, customer_id, meter_key, currency, dimension_filter,
    pricing, effective_from, effective_until, reason, created_at, updated_at
) VALUES (
    sqlc.arg(id)::uuid,
    sqlc.arg(merchant_id)::uuid,
    sqlc.arg(customer_id)::uuid,
    sqlc.arg(meter_key)::text,
    sqlc.narg(currency)::text,
    sqlc.arg(dimension_filter)::jsonb,
    sqlc.arg(pricing)::jsonb,
    sqlc.arg(effective_from)::timestamptz,
    sqlc.narg(effective_until)::timestamptz,
    sqlc.narg(reason)::text,
    sqlc.arg(created_at)::timestamptz,
    sqlc.arg(updated_at)::timestamptz
)
RETURNING *;

-- name: GetCustomerPriceOverride :one
SELECT * FROM billing.customer_price_overrides
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND customer_id = sqlc.arg(customer_id)::uuid
  AND id = sqlc.arg(id)::uuid;

-- name: GetCustomerPriceOverrideForUpdate :one
SELECT * FROM billing.customer_price_overrides
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND customer_id = sqlc.arg(customer_id)::uuid
  AND id = sqlc.arg(id)::uuid
FOR UPDATE;

-- name: ListCustomerPriceOverrides :many
SELECT * FROM billing.customer_price_overrides
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND customer_id = sqlc.arg(customer_id)::uuid
  AND (sqlc.narg(meter_key)::text IS NULL OR meter_key = sqlc.narg(meter_key)::text)
  AND (
      (sqlc.narg(as_of)::timestamptz IS NOT NULL
          AND created_at <= sqlc.narg(as_of)::timestamptz
          AND (superseded_at IS NULL OR superseded_at > sqlc.narg(as_of)::timestamptz))
      OR (sqlc.narg(as_of)::timestamptz IS NULL
          AND (sqlc.arg(include_superseded)::boolean OR superseded_at IS NULL))
  )
  AND (sqlc.narg(effective_at)::timestamptz IS NULL
       OR (effective_from <= sqlc.narg(effective_at)::timestamptz
           AND (effective_until IS NULL OR effective_until > sqlc.narg(effective_at)::timestamptz)))
  AND (sqlc.narg(after_at)::timestamptz IS NULL
       OR (created_at, id) < (sqlc.narg(after_at)::timestamptz, sqlc.narg(after_id)::uuid))
ORDER BY created_at DESC, id DESC
LIMIT sqlc.arg(fetch_limit)::int;

-- name: SupersedeCustomerPriceOverride :one
UPDATE billing.customer_price_overrides
SET superseded_at = sqlc.arg(superseded_at)::timestamptz,
    superseded_by = sqlc.narg(superseded_by)::uuid,
    updated_at = sqlc.arg(superseded_at)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND customer_id = sqlc.arg(customer_id)::uuid
  AND id = sqlc.arg(id)::uuid
  AND superseded_at IS NULL
RETURNING *;

-- name: ListCustomerPriceOverridesForRating :many
SELECT COALESCE(NULLIF(cm.event_type, ''), cm.key)::text AS event_type,
       cm.key AS meter_key,
       COALESCE(cm.value_property, '')::text AS value_property,
       COALESCE(NULLIF(cm.aggregation, ''), 'sum')::text AS aggregation,
       cm.dimensions,
       ov.id,
       ov.customer_id,
       ov.currency,
       ov.dimension_filter,
       ov.pricing,
       ov.effective_from,
       ov.effective_until,
       ov.created_at
FROM billing.catalog_meters cm
JOIN billing.customer_price_overrides ov
  ON ov.merchant_id = cm.merchant_id
 AND ov.meter_key = cm.key
WHERE cm.merchant_id = sqlc.arg(merchant_id)::uuid
  AND COALESCE(NULLIF(cm.event_type, ''), cm.key) = ANY(sqlc.arg(event_types)::text[])
  AND ov.customer_id = ANY(sqlc.arg(customer_ids)::uuid[])
  AND (
      (sqlc.narg(as_of)::timestamptz IS NULL AND ov.superseded_at IS NULL)
      OR (sqlc.narg(as_of)::timestamptz IS NOT NULL
          AND ov.created_at <= sqlc.narg(as_of)::timestamptz
          AND (ov.superseded_at IS NULL OR ov.superseded_at > sqlc.narg(as_of)::timestamptz))
  )
  AND ov.effective_from <= sqlc.arg(until)::timestamptz
  AND (ov.effective_until IS NULL OR ov.effective_until > sqlc.arg(since)::timestamptz)
ORDER BY ov.customer_id, cm.key, ov.effective_from DESC, ov.created_at DESC, ov.id DESC;

-- name: ListUsageOverrideVersions :many
SELECT ov.id,
       ov.customer_id,
       ov.meter_key,
       ov.currency,
       ov.pricing,
       ov.effective_from,
       ov.created_at
FROM billing.customer_price_overrides ov
WHERE ov.merchant_id = sqlc.arg(merchant_id)::uuid
  AND ov.id = ANY(sqlc.arg(ids)::uuid[]);

-- name: ListActiveCustomerPriceOverridesByMeter :many
SELECT ov.id,
       ov.customer_id,
       ov.meter_key,
       ov.currency,
       ov.dimension_filter,
       ov.pricing
FROM billing.customer_price_overrides ov
WHERE ov.merchant_id = sqlc.arg(merchant_id)::uuid
  AND ov.meter_key = sqlc.arg(meter_key)::text
  AND ov.superseded_at IS NULL
ORDER BY ov.id;
