-- Asynchronous raw usage rating watermarks, discovery, serialization, and dead-letter failures.

-- name: TryLockUsageRating :one
-- Transaction-scoped advisory lock serializing concurrent periodic and
-- on-demand raw usage rating passes for the same merchant (PgBouncer-safe).
SELECT pg_try_advisory_xact_lock(hashtextextended('openrails.usage_rating:' || sqlc.arg(merchant_id)::text, 0))::boolean AS locked;

-- name: ListMerchantsWithActiveUsageRating :many
-- CROSS-MERCHANT: live merchants that have at least one active metered price
-- or catalog allowance bound to a meter, paged by merchant_id.
SELECT m.id
FROM billing.merchants m
WHERE m.deleted_at IS NULL
  AND m.status = 'active'
  AND (sqlc.narg(after_merchant_id)::uuid IS NULL OR m.id > sqlc.narg(after_merchant_id)::uuid)
  AND (
    EXISTS (
      SELECT 1 FROM billing.prices p
      WHERE p.merchant_id = m.id AND p.kind = 'metered' AND NOT p.archived
    )
    OR EXISTS (
      SELECT 1 FROM billing.customer_price_overrides o
      WHERE o.merchant_id = m.id AND o.superseded_at IS NULL
    )
    OR EXISTS (
      SELECT 1 FROM billing.catalog_allowances a
      WHERE a.merchant_id = m.id AND a.meter_key IS NOT NULL
    )
  )
ORDER BY m.id
LIMIT sqlc.arg(page_limit)::int;

-- name: ListBillableUsageEventTypes :many
-- Distinct effective event_types bound to an active metered price or catalog
-- allowance on a meter for the merchant.
SELECT DISTINCT COALESCE(NULLIF(cm.event_type, ''), cm.key)::text AS event_type
FROM billing.catalog_meters cm
WHERE cm.merchant_id = sqlc.arg(merchant_id)::uuid
  AND (
    EXISTS (
      SELECT 1 FROM billing.prices p
      WHERE p.merchant_id = cm.merchant_id AND p.meter_key = cm.key
        AND p.kind = 'metered' AND NOT p.archived
    )
    OR EXISTS (
      SELECT 1 FROM billing.customer_price_overrides o
      WHERE o.merchant_id = cm.merchant_id AND o.meter_key = cm.key
        AND o.superseded_at IS NULL
    )
    OR EXISTS (
      SELECT 1 FROM billing.catalog_allowances a
      WHERE a.merchant_id = cm.merchant_id AND a.meter_key = cm.key
    )
  )
ORDER BY event_type;

-- name: ListAllowanceEventTypeCurrencies :many
-- Distinct currencies declared by meter-bound catalog allowances for each
-- event_type. A NULL currency denotes a pure unit/quantity allowance.
SELECT DISTINCT COALESCE(NULLIF(cm.event_type, ''), cm.key)::text AS event_type, a.currency
FROM billing.catalog_meters cm
JOIN billing.catalog_allowances a
  ON a.merchant_id = cm.merchant_id AND a.meter_key = cm.key
WHERE cm.merchant_id = sqlc.arg(merchant_id)::uuid
  AND COALESCE(NULLIF(cm.event_type, ''), cm.key) = ANY(sqlc.arg(event_types)::text[]);

-- name: ListUsageRatingWatermarks :many
SELECT merchant_id, event_type, rated_through_at, rechecked_through_at, updated_at
FROM billing.usage_rating_watermarks
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
ORDER BY event_type;

-- name: UpsertUsageRatingWatermark :one
-- Advances rated_through_at and rechecked_through_at monotonically per
-- (merchant_id, event_type) while preserving rechecked_through_at <= rated_through_at.
INSERT INTO billing.usage_rating_watermarks (
  merchant_id, event_type, rated_through_at, rechecked_through_at, updated_at
) VALUES (
  sqlc.arg(merchant_id)::uuid,
  sqlc.arg(event_type)::text,
  sqlc.arg(rated_through_at)::timestamptz,
  LEAST(sqlc.arg(rechecked_through_at)::timestamptz, sqlc.arg(rated_through_at)::timestamptz),
  sqlc.arg(now)::timestamptz
)
ON CONFLICT (merchant_id, event_type) DO UPDATE SET
  rated_through_at = GREATEST(billing.usage_rating_watermarks.rated_through_at, EXCLUDED.rated_through_at),
  rechecked_through_at = LEAST(
    GREATEST(billing.usage_rating_watermarks.rechecked_through_at, EXCLUDED.rechecked_through_at),
    GREATEST(billing.usage_rating_watermarks.rated_through_at, EXCLUDED.rated_through_at)
  ),
  updated_at = EXCLUDED.updated_at
RETURNING merchant_id, event_type, rated_through_at, rechecked_through_at, updated_at;

-- name: UpsertUsageRatingFailure :one
-- Records or increments an unresolvable billable raw usage event. The
-- customer_id lookup ensures a nonexistent UUID never violates the composite
-- customer foreign key.
INSERT INTO billing.usage_rating_failures (
  merchant_id, event_id, event_type, customer_key, customer_id, occurred_at,
  code, reason, attempts, first_failed_at, last_failed_at, resolved_at
) VALUES (
  sqlc.arg(merchant_id)::uuid,
  sqlc.arg(event_id)::uuid,
  sqlc.arg(event_type)::text,
  sqlc.arg(customer_key)::text,
  (SELECT c.id FROM billing.customers c WHERE c.merchant_id = sqlc.arg(merchant_id)::uuid AND c.id = sqlc.narg(customer_id)::uuid),
  sqlc.arg(occurred_at)::timestamptz,
  sqlc.arg(code)::text,
  sqlc.arg(reason)::text,
  1,
  sqlc.arg(now)::timestamptz,
  sqlc.arg(now)::timestamptz,
  NULL
)
ON CONFLICT (merchant_id, event_id) DO UPDATE SET
  event_type = EXCLUDED.event_type,
  customer_key = EXCLUDED.customer_key,
  customer_id = EXCLUDED.customer_id,
  code = EXCLUDED.code,
  reason = EXCLUDED.reason,
  attempts = billing.usage_rating_failures.attempts + 1,
  last_failed_at = EXCLUDED.last_failed_at,
  resolved_at = NULL
RETURNING *;

-- name: ResolveUsageRatingFailures :many
-- Marks unresolved failures as resolved and returns only the rows actually
-- updated so incident clearing runs solely for resolved failures.
UPDATE billing.usage_rating_failures
SET resolved_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND event_id = ANY(sqlc.arg(event_ids)::uuid[])
  AND resolved_at IS NULL
RETURNING event_id, event_type;

-- name: ExpireUsageRatingFailures :many
-- Marks unresolved failures whose raw usage event is no longer available within
-- the rating dedup horizon (aged out or erased) and was never rated as expired
-- so they stop occupying the retry window, returning only rows actually updated
-- so incident clearing runs solely for newly closed failures.
UPDATE billing.usage_rating_failures
SET code = 'usage_expired',
    reason = 'raw usage event expired or erased before rating (prior failure: ' || code || ')',
    resolved_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND event_id = ANY(sqlc.arg(event_ids)::uuid[])
  AND resolved_at IS NULL
RETURNING event_id, event_type;

-- name: ListRetryableUsageRatingFailures :many
-- Lists unresolved dead-lettered events for active billable event_types
-- eligible for automatic re-rating, oldest-retried first.
SELECT event_id, event_type
FROM billing.usage_rating_failures
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND resolved_at IS NULL
  AND event_type = ANY(sqlc.arg(event_types)::text[])
  AND (sqlc.narg(retry_before)::timestamptz IS NULL OR last_failed_at <= sqlc.narg(retry_before)::timestamptz)
ORDER BY last_failed_at ASC, event_id ASC
LIMIT sqlc.arg(page_limit)::int;

-- name: ListUsageRatingFailures :many
SELECT *
FROM billing.usage_rating_failures
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND (sqlc.arg(include_resolved)::boolean OR resolved_at IS NULL)
  AND (sqlc.narg(event_type)::text IS NULL OR event_type = sqlc.narg(event_type)::text)
  AND (
    sqlc.narg(after_last_failed_at)::timestamptz IS NULL
    OR (last_failed_at, event_id) < (sqlc.narg(after_last_failed_at)::timestamptz, sqlc.narg(after_event_id)::uuid)
  )
ORDER BY last_failed_at DESC, event_id DESC
LIMIT sqlc.arg(page_limit)::int;

-- name: EraseCustomerUsageRatingFailures :exec
-- Scrubs customer_key on rating failures matching the erased customer by
-- customer_id or by the customer's previously held key.
UPDATE billing.usage_rating_failures
SET customer_key = ''
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND customer_key <> ''
  AND (
    customer_id = sqlc.arg(customer_id)::uuid
    OR (sqlc.arg(customer_key)::text <> '' AND customer_key = sqlc.arg(customer_key)::text)
  );
