-- Manual per-merchant shipping zone rates.

-- name: CreateShippingRate :one
INSERT INTO billing.shipping_rates (
    merchant_id, id, code, display_name, description, shipping_profile,
    currency, country, state, postal_code_prefix,
    base_amount, per_extra_unit_amount, free_threshold_amount,
    handling_days_min, handling_days_max, transit_days_min, transit_days_max,
    active, created_at, updated_at
) VALUES (
    sqlc.arg(merchant_id)::uuid, sqlc.arg(id)::uuid, sqlc.arg(code)::text,
    sqlc.arg(display_name)::text, sqlc.narg(description)::text, sqlc.narg(shipping_profile)::text,
    sqlc.arg(currency)::text, sqlc.arg(country)::text, sqlc.narg(state)::text,
    sqlc.narg(postal_code_prefix)::text,
    sqlc.arg(base_amount)::bigint, sqlc.arg(per_extra_unit_amount)::bigint,
    sqlc.narg(free_threshold_amount)::bigint,
    sqlc.narg(handling_days_min)::int, sqlc.narg(handling_days_max)::int,
    sqlc.narg(transit_days_min)::int, sqlc.narg(transit_days_max)::int,
    sqlc.arg(active)::boolean, sqlc.arg(now)::timestamptz, sqlc.arg(now)::timestamptz
)
RETURNING *;

-- name: GetShippingRate :one
SELECT * FROM billing.shipping_rates
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid;

-- name: UpdateShippingRate :one
UPDATE billing.shipping_rates
SET display_name = COALESCE(sqlc.narg(display_name)::text, display_name),
    description = CASE WHEN sqlc.arg(set_description)::boolean THEN NULLIF(sqlc.narg(description)::text, '') ELSE description END,
    active = COALESCE(sqlc.narg(active)::boolean, active),
    updated_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid
RETURNING *;

-- name: ListShippingRatesPage :many
SELECT * FROM billing.shipping_rates
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND (sqlc.narg(country)::text IS NULL OR country = sqlc.narg(country)::text)
  AND (sqlc.narg(currency)::text IS NULL OR currency = sqlc.narg(currency)::text)
  AND (sqlc.narg(code)::text IS NULL OR code = sqlc.narg(code)::text)
  AND (sqlc.narg(shipping_profile)::text IS NULL OR shipping_profile = sqlc.narg(shipping_profile)::text)
  AND (sqlc.narg(active)::boolean IS NULL OR active = sqlc.narg(active)::boolean)
  AND (sqlc.narg(after_created_at)::timestamptz IS NULL
       OR (created_at, id) < (sqlc.narg(after_created_at)::timestamptz, sqlc.narg(after_id)::uuid))
ORDER BY created_at DESC, id DESC
LIMIT sqlc.arg(row_limit)::int;

-- name: ListActiveShippingRatesByCurrencyAndCountry :many
SELECT * FROM billing.shipping_rates
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND currency = sqlc.arg(currency)::text
  AND country IN (sqlc.arg(country)::text, '*')
  AND active = true
ORDER BY id;
