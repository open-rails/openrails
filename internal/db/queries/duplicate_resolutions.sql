-- name: CreateDuplicateResolution :one
INSERT INTO billing.duplicate_resolutions (
    merchant_id, id, incident_id, customer_id,
    kept_subscription_id, duplicate_subscription_id, credit_grant_id,
    currency, credit_amount, refunded_amount, status,
    created_at, updated_at
)
VALUES (
    sqlc.arg(merchant_id)::uuid, sqlc.arg(id)::uuid, sqlc.narg(incident_id)::uuid, sqlc.arg(customer_id)::uuid,
    sqlc.arg(kept_subscription_id)::uuid, sqlc.arg(duplicate_subscription_id)::uuid, sqlc.arg(credit_grant_id)::uuid,
    sqlc.arg(currency)::text, sqlc.arg(credit_amount)::bigint, 0, 'credited',
    sqlc.arg(now)::timestamptz, sqlc.arg(now)::timestamptz
)
RETURNING *;

-- name: GetDuplicateResolution :one
SELECT * FROM billing.duplicate_resolutions
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND id = sqlc.arg(id)::uuid;

-- name: LockDuplicateResolution :one
SELECT * FROM billing.duplicate_resolutions
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND id = sqlc.arg(id)::uuid
FOR UPDATE;

-- name: GetDuplicateResolutionByDuplicateSub :one
SELECT * FROM billing.duplicate_resolutions
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND duplicate_subscription_id = sqlc.arg(duplicate_subscription_id)::uuid;

-- name: ListDuplicateResolutions :many
SELECT * FROM billing.duplicate_resolutions
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND (sqlc.narg(customer_id)::uuid IS NULL OR customer_id = sqlc.narg(customer_id)::uuid)
  AND (sqlc.narg(incident_id)::uuid IS NULL OR incident_id = sqlc.narg(incident_id)::uuid)
  AND (sqlc.narg(status)::text IS NULL OR status = sqlc.narg(status)::text)
  AND (sqlc.narg(after_created_at)::timestamptz IS NULL
       OR (created_at, id) < (sqlc.narg(after_created_at)::timestamptz, sqlc.narg(after_id)::uuid))
ORDER BY created_at DESC, id DESC
LIMIT sqlc.arg(row_limit)::int;

-- name: RecordDuplicateResolutionRefund :one
UPDATE billing.duplicate_resolutions
SET refunded_amount = refunded_amount + sqlc.arg(delta)::bigint,
    status = sqlc.arg(status)::text,
    refunded_at = COALESCE(refunded_at, sqlc.arg(now)::timestamptz),
    updated_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND id = sqlc.arg(id)::uuid
  AND refunded_amount + sqlc.arg(delta)::bigint <= credit_amount
RETURNING *;
