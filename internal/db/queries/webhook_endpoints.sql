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
