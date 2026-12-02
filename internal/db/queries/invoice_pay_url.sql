-- name: SetInvoicePayURL :execrows
-- A merchant invoice takes its one pay URL while open.
UPDATE billing.invoices
SET pay_url_secret_hash = sqlc.arg(secret_hash)::bytea,
    pay_url_expires_at = sqlc.arg(expires_at)::timestamptz,
    success_url = sqlc.arg(success_url)::text,
    cancel_url = sqlc.narg(cancel_url)::text,
    saved_payment_methods = sqlc.arg(saved_payment_methods)::boolean,
    embedded = sqlc.arg(embedded)::boolean,
    updated_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid
  AND origin = 'merchant' AND status = 'open' AND payment_status <> 'processing' AND pay_url_secret_hash IS NULL;

-- name: GetInvoicePayURL :one
SELECT id, customer_id, pay_url_expires_at, success_url, cancel_url, saved_payment_methods, embedded
FROM billing.invoices
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND pay_url_secret_hash = sqlc.arg(secret_hash)::bytea;

-- name: CountInvoiceDeclines :one
-- Card attempts on an invoice the provider declined.
SELECT count(*) FROM billing.collection_attempts
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND invoice_id = sqlc.arg(invoice_id)::uuid AND status = 'failed'
  AND deleted_at IS NULL;

-- Credential directory: the merchant whose embedded pay URL an invoice
-- id names, to frame it by that merchant's origins. The id is not a
-- credential; two rows reveal ambiguity, never a choice.
-- name: ResolveEmbeddedPayURLMerchant :many
SELECT o.merchant_id
FROM billing.invoices o
JOIN billing.merchants m ON m.id = o.merchant_id
WHERE o.id = sqlc.arg(id)::uuid AND o.embedded
  AND m.deleted_at IS NULL AND m.status = 'active'
LIMIT 2;

-- Merchant directory: the live merchant an invoice id names, read before any
-- merchant connection is pinned: a wallet's Solana Pay request carries
-- nothing else. The id is not a credential; two rows reveal ambiguity, never
-- a choice.
-- name: GetInvoiceMerchant :many
SELECT o.merchant_id
FROM billing.invoices o
JOIN billing.merchants m ON m.id = o.merchant_id
WHERE o.id = sqlc.arg(id)::uuid
  AND m.deleted_at IS NULL AND m.status = 'active'
LIMIT 2;

-- name: SaveInvoicePayURLReceipt :exec
-- The creation retry recovers only this capability, never a cached invoice.
-- It commits with the invoice and its hash, and lives no longer than the pay URL.
INSERT INTO billing.idempotency_keys
    (merchant_id, operation, idempotency_key, status, token, result, lease_expires_at, expires_at)
VALUES (sqlc.arg(merchant_id)::uuid, 'pay_url_creation', sqlc.arg(invoice_id)::uuid::text,
    'succeeded', sqlc.arg(invoice_id)::uuid, jsonb_build_object('secret', sqlc.arg(secret)::text),
    sqlc.arg(now)::timestamptz, sqlc.arg(expires_at)::timestamptz);

-- name: SetMyInvoicePayURL :execrows
-- A customer's own open invoice takes its embedded pay URL, in place of the
-- one it had: the last secret stops working. It lasts as long as the invoice
-- and returns nowhere.
UPDATE billing.invoices
SET pay_url_secret_hash = sqlc.arg(secret_hash)::bytea,
    pay_url_expires_at = expires_at,
    success_url = NULL,
    cancel_url = NULL,
    saved_payment_methods = true,
    embedded = true,
    updated_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid AND customer_id = sqlc.arg(customer_id)::uuid
  AND origin = 'customer' AND status = 'open' AND payment_status <> 'processing' AND collection_owner = 'engine'
  AND expires_at > sqlc.arg(now)::timestamptz;

-- name: ResolvePayURLMerchant :many
-- Resolve exactly one live document across both capability families before
-- binding its merchant. A duplicate match is ambiguous.
SELECT payable.merchant_id, payable.kind
FROM (
    SELECT merchant_id, 'invoice'::text AS kind
    FROM billing.invoices
    WHERE pay_url_secret_hash = sqlc.arg(secret_hash)::bytea
    UNION ALL
    SELECT merchant_id, 'checkout_session'::text AS kind
    FROM billing.checkout_sessions
    WHERE pay_url_secret_hash = sqlc.arg(secret_hash)::bytea
) payable
JOIN billing.merchants m ON m.id = payable.merchant_id
WHERE m.deleted_at IS NULL AND m.status = 'active'
LIMIT 2;

-- name: SetCheckoutPayURL :execrows
UPDATE billing.checkout_sessions
SET pay_url_secret_hash = sqlc.arg(secret_hash)::bytea,
    success_url = sqlc.narg(success_url)::text,
    cancel_url = sqlc.narg(cancel_url)::text,
    saved_payment_methods = sqlc.arg(saved_payment_methods)::boolean,
    embedded = sqlc.arg(embedded)::boolean,
    updated_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid
  AND customer_id = sqlc.arg(customer_id)::uuid AND status = 'open'
  AND payment_status <> 'processing' AND expires_at > sqlc.arg(now)::timestamptz
  AND (origin = 'customer' OR pay_url_secret_hash IS NULL);

-- name: GetCheckoutPayURL :one
SELECT id, customer_id, expires_at, success_url, cancel_url, saved_payment_methods, embedded
FROM billing.checkout_sessions
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND pay_url_secret_hash = sqlc.arg(secret_hash)::bytea;

-- name: ResolveEmbeddedCheckoutPayURLMerchant :many
SELECT c.merchant_id
FROM billing.checkout_sessions c
JOIN billing.merchants m ON m.id = c.merchant_id
WHERE c.id = sqlc.arg(id)::uuid AND c.embedded
  AND m.deleted_at IS NULL AND m.status = 'active'
LIMIT 2;

-- name: SaveCheckoutPayURLReceipt :exec
INSERT INTO billing.idempotency_keys
    (merchant_id, operation, idempotency_key, status, token, result, lease_expires_at, expires_at)
VALUES (sqlc.arg(merchant_id)::uuid, 'checkout_pay_url_creation', sqlc.arg(checkout_session_id)::uuid::text,
    'succeeded', sqlc.arg(checkout_session_id)::uuid, jsonb_build_object('secret', sqlc.arg(secret)::text),
    sqlc.arg(now)::timestamptz, sqlc.arg(expires_at)::timestamptz);

-- name: CountCheckoutDeclines :one
SELECT count(*) FROM billing.collection_attempts
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND checkout_session_id = sqlc.arg(checkout_session_id)::uuid
  AND status = 'failed' AND deleted_at IS NULL;
