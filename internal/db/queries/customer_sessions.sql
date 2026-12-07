-- Short-lived opaque browser customer sessions (csess_), stored only as their
-- SHA-256 digest.

-- name: CreateCustomerSession :one
INSERT INTO billing.customer_sessions (
    merchant_id, id, customer_id, secret_hash, scopes, created_by, expires_at, created_at
)
VALUES (
    sqlc.arg(merchant_id)::uuid,
    sqlc.arg(id)::uuid,
    sqlc.arg(customer_id)::uuid,
    sqlc.arg(secret_hash)::bytea,
    sqlc.arg(scopes)::text[],
    sqlc.arg(created_by)::text,
    sqlc.arg(expires_at)::timestamptz,
    sqlc.arg(created_at)::timestamptz
)
RETURNING *;

-- Credential lookup: resolves a presented csess_ SHA-256 digest across
-- merchants before binding the session's merchant and customer.
-- name: GetCustomerSessionBySecretHash :one
SELECT id, merchant_id, customer_id, scopes, created_by, expires_at, revoked_at, created_at
FROM billing.customer_sessions
WHERE secret_hash = sqlc.arg(secret_hash)::bytea;

-- name: RevokeCustomerSession :one
UPDATE billing.customer_sessions
SET revoked_at = sqlc.arg(revoked_at)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND id = sqlc.arg(id)::uuid
  AND revoked_at IS NULL
RETURNING id;

-- name: DeleteCustomerSessionsForCustomer :exec
DELETE FROM billing.customer_sessions
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND customer_id = sqlc.arg(customer_id)::uuid;

-- Retention: rows are deleted 24 hours after expires_at so recently expired
-- tokens still answer credential_expired before storage is reclaimed.
-- Bounded: row_limit caps one statement and the cleanup worker loops.
-- name: DeleteExpiredCustomerSessions :execrows
DELETE FROM billing.customer_sessions cs
USING (
    SELECT merchant_id, id FROM billing.customer_sessions
    WHERE expires_at < sqlc.arg(cutoff)::timestamptz
    ORDER BY expires_at
    LIMIT sqlc.arg(row_limit)::int
    FOR UPDATE SKIP LOCKED
) expired
WHERE cs.merchant_id = expired.merchant_id
  AND cs.id = expired.id
  AND cs.expires_at < sqlc.arg(cutoff)::timestamptz;
