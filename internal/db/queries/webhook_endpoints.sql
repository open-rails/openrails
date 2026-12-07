-- name: CountActiveWebhookEndpoints :one
SELECT count(*)
FROM billing.webhook_endpoints
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND deleted_at IS NULL;

-- name: CreateWebhookEndpoint :one
INSERT INTO billing.webhook_endpoints (
    merchant_id,
    id,
    url,
    description,
    status,
    event_types,
    secret_hint,
    secret_version,
    cursor_position,
    created_at,
    updated_at
)
VALUES (
    sqlc.arg(merchant_id)::uuid,
    sqlc.arg(id)::uuid,
    sqlc.arg(url)::text,
    sqlc.narg(description)::text,
    sqlc.arg(status)::text,
    sqlc.arg(event_types)::text[],
    sqlc.arg(secret_hint)::text,
    1,
    sqlc.arg(cursor_position)::bigint,
    sqlc.arg(created_at)::timestamptz,
    sqlc.arg(updated_at)::timestamptz
)
RETURNING merchant_id, id, url, description, status, event_types, secret_hint, secret_version,
          secret_rotated_at, previous_secret_expires_at, cursor_position, consecutive_failures,
          last_delivery_at, last_failure_at, created_at, updated_at, deleted_at;

-- name: GetWebhookEndpoint :one
SELECT merchant_id, id, url, description, status, event_types, secret_hint, secret_version,
       secret_rotated_at, previous_secret_expires_at, cursor_position, consecutive_failures,
       last_delivery_at, last_failure_at, created_at, updated_at, deleted_at
FROM billing.webhook_endpoints
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND id = sqlc.arg(id)::uuid
  AND deleted_at IS NULL;

-- name: LockWebhookEndpoint :one
SELECT merchant_id, id, url, description, status, event_types, secret_hint, secret_version,
       secret_rotated_at, previous_secret_expires_at, cursor_position, consecutive_failures,
       last_delivery_at, last_failure_at, created_at, updated_at, deleted_at
FROM billing.webhook_endpoints
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND id = sqlc.arg(id)::uuid
  AND deleted_at IS NULL
FOR UPDATE;

-- name: ListWebhookEndpoints :many
SELECT merchant_id, id, url, description, status, event_types, secret_hint, secret_version,
       secret_rotated_at, previous_secret_expires_at, cursor_position, consecutive_failures,
       last_delivery_at, last_failure_at, created_at, updated_at, deleted_at
FROM billing.webhook_endpoints
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND deleted_at IS NULL
  AND (sqlc.narg(status)::text IS NULL OR status = sqlc.narg(status)::text)
  AND (sqlc.narg(after_at)::timestamptz IS NULL OR (created_at, id) < (sqlc.narg(after_at)::timestamptz, sqlc.narg(after_id)::uuid))
ORDER BY created_at DESC, id DESC
LIMIT sqlc.arg(row_limit)::int;

-- name: UpdateWebhookEndpoint :one
UPDATE billing.webhook_endpoints
SET url = sqlc.arg(url)::text,
    description = sqlc.narg(description)::text,
    status = sqlc.arg(status)::text,
    event_types = sqlc.arg(event_types)::text[],
    updated_at = sqlc.arg(updated_at)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND id = sqlc.arg(id)::uuid
  AND deleted_at IS NULL
RETURNING merchant_id, id, url, description, status, event_types, secret_hint, secret_version,
          secret_rotated_at, previous_secret_expires_at, cursor_position, consecutive_failures,
          last_delivery_at, last_failure_at, created_at, updated_at, deleted_at;

-- name: RotateWebhookEndpointSecret :one
UPDATE billing.webhook_endpoints
SET secret_hint = sqlc.arg(secret_hint)::text,
    secret_version = secret_version + 1,
    secret_rotated_at = sqlc.arg(rotated_at)::timestamptz,
    previous_secret_expires_at = sqlc.narg(previous_secret_expires_at)::timestamptz,
    updated_at = sqlc.arg(rotated_at)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND id = sqlc.arg(id)::uuid
  AND deleted_at IS NULL
RETURNING merchant_id, id, url, description, status, event_types, secret_hint, secret_version,
          secret_rotated_at, previous_secret_expires_at, cursor_position, consecutive_failures,
          last_delivery_at, last_failure_at, created_at, updated_at, deleted_at;

-- name: SoftDeleteWebhookEndpoint :one
UPDATE billing.webhook_endpoints
SET deleted_at = sqlc.arg(deleted_at)::timestamptz,
    updated_at = sqlc.arg(deleted_at)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND id = sqlc.arg(id)::uuid
  AND deleted_at IS NULL
RETURNING merchant_id, id, url, description, status, event_types, secret_hint, secret_version,
          secret_rotated_at, previous_secret_expires_at, cursor_position, consecutive_failures,
          last_delivery_at, last_failure_at, created_at, updated_at, deleted_at;

-- name: GetWebhookEndpointAny :one
SELECT merchant_id, id, url, description, status, event_types, secret_hint, secret_version,
       secret_rotated_at, previous_secret_expires_at, cursor_position, consecutive_failures,
       last_delivery_at, last_failure_at, created_at, updated_at, deleted_at
FROM billing.webhook_endpoints
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND id = sqlc.arg(id)::uuid;

-- name: ListPendingWebhookDispatchEndpoints :many
SELECT id
FROM billing.webhook_endpoints
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND deleted_at IS NULL
  AND status = 'enabled'
  AND cursor_position < sqlc.arg(stream_position)::bigint
ORDER BY id ASC;

-- name: HasPendingWebhookDispatchEndpoints :one
SELECT EXISTS (
    SELECT 1
    FROM billing.webhook_endpoints
    WHERE merchant_id = sqlc.arg(merchant_id)::uuid
      AND deleted_at IS NULL
      AND status = 'enabled'
      AND cursor_position < sqlc.arg(stream_position)::bigint
) AS has_pending;

-- name: AdvanceWebhookEndpointCursor :exec
UPDATE billing.webhook_endpoints
SET cursor_position = sqlc.arg(cursor_position)::bigint
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND id = sqlc.arg(id)::uuid
  AND deleted_at IS NULL
  AND cursor_position < sqlc.arg(cursor_position)::bigint;

-- name: CreateWebhookDelivery :one
INSERT INTO billing.webhook_deliveries (
    merchant_id,
    id,
    endpoint_id,
    event_id,
    event_type,
    is_test,
    status,
    created_at
)
VALUES (
    sqlc.arg(merchant_id)::uuid,
    sqlc.arg(id)::uuid,
    sqlc.arg(endpoint_id)::uuid,
    sqlc.arg(event_id)::text,
    sqlc.arg(event_type)::text,
    sqlc.arg(is_test)::bool,
    'pending',
    sqlc.arg(created_at)::timestamptz
)
RETURNING merchant_id, id, endpoint_id, event_id, event_type, is_test, status, attempts,
          last_status_code, last_error_detail, last_response_excerpt, last_attempt_at,
          next_retry_at, delivered_at, created_at;

-- name: InsertWebhookDeliveryIfAbsent :one
INSERT INTO billing.webhook_deliveries (
    merchant_id,
    id,
    endpoint_id,
    event_id,
    event_type,
    is_test,
    status,
    created_at
)
SELECT
    sqlc.arg(merchant_id)::uuid,
    sqlc.arg(id)::uuid,
    sqlc.arg(endpoint_id)::uuid,
    sqlc.arg(event_id)::text,
    sqlc.arg(event_type)::text,
    false,
    'pending',
    sqlc.arg(created_at)::timestamptz
WHERE NOT EXISTS (
    SELECT 1
    FROM billing.webhook_deliveries d
    WHERE d.merchant_id = sqlc.arg(merchant_id)::uuid
      AND d.endpoint_id = sqlc.arg(endpoint_id)::uuid
      AND d.event_id = sqlc.arg(event_id)::text
      AND d.is_test = false
)
RETURNING merchant_id, id, endpoint_id, event_id, event_type, is_test, status, attempts,
          last_status_code, last_error_detail, last_response_excerpt, last_attempt_at,
          next_retry_at, delivered_at, created_at;

-- name: GetWebhookDelivery :one
SELECT merchant_id, id, endpoint_id, event_id, event_type, is_test, status, attempts,
       last_status_code, last_error_detail, last_response_excerpt, last_attempt_at,
       next_retry_at, delivered_at, created_at
FROM billing.webhook_deliveries
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND id = sqlc.arg(id)::uuid;

-- name: GetWebhookDeliveryForEndpoint :one
SELECT merchant_id, id, endpoint_id, event_id, event_type, is_test, status, attempts,
       last_status_code, last_error_detail, last_response_excerpt, last_attempt_at,
       next_retry_at, delivered_at, created_at
FROM billing.webhook_deliveries
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND endpoint_id = sqlc.arg(endpoint_id)::uuid
  AND id = sqlc.arg(id)::uuid;

-- name: ListWebhookDeliveries :many
SELECT merchant_id, id, endpoint_id, event_id, event_type, is_test, status, attempts,
       last_status_code, last_error_detail, last_response_excerpt, last_attempt_at,
       next_retry_at, delivered_at, created_at
FROM billing.webhook_deliveries
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND endpoint_id = sqlc.arg(endpoint_id)::uuid
  AND (sqlc.narg(status)::text IS NULL OR status = sqlc.narg(status)::text)
  AND (sqlc.narg(event_type)::text IS NULL OR event_type = sqlc.narg(event_type)::text)
  AND (sqlc.narg(after_at)::timestamptz IS NULL OR (created_at, id) < (sqlc.narg(after_at)::timestamptz, sqlc.narg(after_id)::uuid))
ORDER BY created_at DESC, id DESC
LIMIT sqlc.arg(row_limit)::int;

-- name: MarkWebhookDeliverySucceeded :execrows
UPDATE billing.webhook_deliveries
SET status = 'succeeded',
    attempts = attempts + 1,
    last_status_code = sqlc.arg(last_status_code)::int,
    last_response_excerpt = sqlc.narg(last_response_excerpt)::text,
    last_attempt_at = sqlc.arg(attempted_at)::timestamptz,
    delivered_at = sqlc.arg(attempted_at)::timestamptz,
    next_retry_at = NULL,
    last_error_detail = NULL
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND id = sqlc.arg(id)::uuid
  AND status = 'pending';

-- name: RecordWebhookDeliveryFailure :execrows
UPDATE billing.webhook_deliveries
SET status = sqlc.arg(status)::text,
    attempts = attempts + 1,
    last_status_code = sqlc.narg(last_status_code)::int,
    last_error_detail = sqlc.narg(last_error_detail)::text,
    last_response_excerpt = sqlc.narg(last_response_excerpt)::text,
    last_attempt_at = sqlc.arg(attempted_at)::timestamptz,
    next_retry_at = sqlc.narg(next_retry_at)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND id = sqlc.arg(id)::uuid
  AND status = 'pending';

-- name: MarkWebhookDeliverySkipped :exec
UPDATE billing.webhook_deliveries
SET status = 'failed',
    last_error_detail = sqlc.arg(last_error_detail)::text,
    next_retry_at = NULL
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND id = sqlc.arg(id)::uuid
  AND status = 'pending';

-- name: MarkWebhookDeliveryDiscarded :execrows
UPDATE billing.webhook_deliveries
SET status = 'failed',
    last_error_detail = sqlc.arg(last_error_detail)::text,
    next_retry_at = NULL
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND id = sqlc.arg(id)::uuid
  AND status = 'pending';

-- name: ListPendingWebhookDeliveries :many
SELECT d.merchant_id, d.id, d.endpoint_id, d.event_id, d.event_type, d.is_test, d.status, d.attempts,
       d.last_error_detail, d.next_retry_at, d.created_at, e.url AS endpoint_url
FROM billing.webhook_deliveries d
JOIN billing.webhook_endpoints e ON e.merchant_id = d.merchant_id AND e.id = d.endpoint_id
WHERE d.merchant_id = sqlc.arg(merchant_id)::uuid
  AND d.status = 'pending'
  AND e.deleted_at IS NULL
  AND e.status = 'enabled'
  AND d.id > sqlc.arg(after_id)::uuid
ORDER BY d.id
LIMIT sqlc.arg(row_limit)::int;

-- name: RecordWebhookEndpointDeliverySuccess :exec
UPDATE billing.webhook_endpoints
SET consecutive_failures = 0,
    last_delivery_at = sqlc.arg(delivered_at)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND id = sqlc.arg(id)::uuid
  AND deleted_at IS NULL;

-- name: RecordWebhookEndpointDeliveryFailure :exec
UPDATE billing.webhook_endpoints
SET consecutive_failures = consecutive_failures + 1,
    last_failure_at = sqlc.arg(failed_at)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND id = sqlc.arg(id)::uuid
  AND deleted_at IS NULL;
