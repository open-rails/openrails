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

-- name: ListDuplicateResolutionGrants :many
-- A resolution's credit: its grant, then the conversion refunds given back
-- as grants of their own, oldest first.
SELECT g.* FROM billing.credit_grants g
WHERE g.merchant_id = sqlc.arg(merchant_id)::uuid AND g.customer_id = sqlc.arg(customer_id)::uuid
  AND g.currency = sqlc.arg(currency)::text
  AND g.remaining > 0 AND g.effective_at <= sqlc.arg(as_of)::timestamptz
  AND (g.expires_at IS NULL OR g.expires_at > sqlc.arg(as_of)::timestamptz)
  AND (g.id = sqlc.arg(grant_id)::uuid
       OR g.source = 'duplicate_refund_return' AND EXISTS (
           SELECT 1 FROM billing.payments r
           WHERE r.merchant_id = g.merchant_id
             AND r.id = CASE WHEN pg_input_is_valid(split_part(g.source_id, ':', 3), 'uuid')
                             THEN split_part(g.source_id, ':', 3)::uuid END
             AND r.reversal_kind = 'refund' AND r.status = 'failed' AND r.deleted_at IS NULL
             AND r.currency = g.currency
             AND r.metadata->>'duplicate_resolution_id' = sqlc.arg(resolution_id)::uuid::text
             AND g.source_id = 'dupr-return:' || sqlc.arg(resolution_id)::uuid::text || ':' || r.id::text
       ))
ORDER BY g.id = sqlc.arg(grant_id)::uuid DESC, g.created_at, g.id;

-- name: GetLastDuplicateConversionRefund :one
SELECT id FROM billing.payments
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND refunded_payment_id = sqlc.arg(payment_id)::uuid
  AND metadata->>'duplicate_resolution_id' = sqlc.arg(resolution_id)::uuid::text
  AND deleted_at IS NULL
ORDER BY created_at DESC, id DESC
LIMIT 1;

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

-- name: ReturnDuplicateResolutionRefund :one
-- A conversion refund the customer never got gave its credit back.
UPDATE billing.duplicate_resolutions
SET refunded_amount = refunded_amount - sqlc.arg(delta)::bigint,
    status = sqlc.arg(status)::text,
    refunded_at = sqlc.narg(refunded_at)::timestamptz,
    updated_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND id = sqlc.arg(id)::uuid
  AND refunded_amount >= sqlc.arg(delta)::bigint
RETURNING *;
