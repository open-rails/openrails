-- name: CreateCheckoutSession :one
INSERT INTO billing.checkout_sessions (
    merchant_id, customer_id, origin, status, currency, total, idempotency_key,
    request_digest, lines_digest, expires_at, created_at, updated_at, payment_status,
    customer_type, purchase_number, ip_country, language,
    attribution_source, attribution_medium, attribution_campaign, attribution_term,
    attribution_content, attribution_referrer, attribution_affiliate
)
VALUES (
    sqlc.arg(merchant_id)::uuid, sqlc.arg(customer_id)::uuid, sqlc.arg(origin)::text,
    'open', sqlc.arg(currency)::text, sqlc.arg(total)::bigint,
    sqlc.narg(idempotency_key)::text, sqlc.narg(request_digest)::bytea,
    sqlc.narg(lines_digest)::bytea, sqlc.arg(expires_at)::timestamptz, sqlc.arg(now)::timestamptz,
    sqlc.arg(now)::timestamptz, 'requires_payment_method',
    sqlc.narg(customer_type)::text, sqlc.narg(purchase_number)::int,
    sqlc.narg(ip_country)::text, sqlc.narg(language)::text,
    sqlc.narg(attribution_source)::text, sqlc.narg(attribution_medium)::text,
    sqlc.narg(attribution_campaign)::text, sqlc.narg(attribution_term)::text,
    sqlc.narg(attribution_content)::text, sqlc.narg(attribution_referrer)::text, sqlc.narg(attribution_affiliate)::text
)
RETURNING *;

-- name: GetCheckoutSession :one
SELECT * FROM billing.checkout_sessions
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid;

-- name: LockCheckoutSession :one
SELECT * FROM billing.checkout_sessions
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid
FOR UPDATE;

-- name: GetCheckoutSessionByKey :one
SELECT * FROM billing.checkout_sessions
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND idempotency_key = sqlc.arg(idempotency_key)::text;

-- name: GetOpenCheckoutSessionByLines :one
SELECT * FROM billing.checkout_sessions
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = sqlc.arg(customer_id)::uuid
  AND lines_digest = sqlc.arg(lines_digest)::bytea AND status = 'open';

-- name: CreateCheckoutSessionLine :exec
INSERT INTO billing.checkout_session_lines (
    merchant_id, checkout_session_id, "position", price_id, product_id, description,
    quantity, unit_amount, amount, ownership, claim_key, billing_interval_hours,
    billing_interval_months, access_duration_hours, credit_grant, provider_access_default
)
VALUES (
    sqlc.arg(merchant_id)::uuid, sqlc.arg(checkout_session_id)::uuid, sqlc.arg(position)::integer,
    sqlc.arg(price_id)::uuid, sqlc.arg(product_id)::uuid, sqlc.arg(description)::text,
    sqlc.narg(quantity)::integer, sqlc.arg(unit_amount)::bigint, sqlc.arg(amount)::bigint,
    sqlc.arg(ownership)::text, sqlc.narg(claim_key)::text, sqlc.narg(billing_interval_hours)::integer,
    sqlc.narg(billing_interval_months)::integer, sqlc.narg(access_duration_hours)::integer, sqlc.narg(credit_grant)::jsonb,
    sqlc.arg(provider_access_default)::boolean
);

-- name: ListCheckoutSessionLines :many
SELECT * FROM billing.checkout_session_lines
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND checkout_session_id = sqlc.arg(checkout_session_id)::uuid
ORDER BY "position";

-- name: ClaimCheckoutOwnership :execrows
INSERT INTO billing.ownership_claims (
    merchant_id, customer_id, claim_key, checkout_session_id, holder_type, holder_id, created_at, updated_at
)
VALUES (
    sqlc.arg(merchant_id)::uuid, sqlc.arg(customer_id)::uuid, sqlc.arg(claim_key)::text,
    sqlc.arg(checkout_session_id)::uuid, 'checkout_session', sqlc.arg(checkout_session_id)::uuid,
    sqlc.arg(now)::timestamptz, sqlc.arg(now)::timestamptz
)
ON CONFLICT (merchant_id, customer_id, claim_key) DO NOTHING;

-- name: ReleaseCheckoutClaims :execrows
DELETE FROM billing.ownership_claims
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = sqlc.arg(customer_id)::uuid
  AND checkout_session_id = sqlc.arg(checkout_session_id)::uuid AND holder_type = 'checkout_session';

-- name: TransferCheckoutClaims :execrows
UPDATE billing.ownership_claims
SET invoice_id = sqlc.arg(invoice_id)::uuid, checkout_session_id = NULL, holder_type = 'invoice',
    holder_id = sqlc.arg(invoice_id)::uuid, updated_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = sqlc.arg(customer_id)::uuid
  AND checkout_session_id = sqlc.arg(checkout_session_id)::uuid AND holder_type = 'checkout_session';

-- name: StartCheckoutCollectionAttempt :execrows
UPDATE billing.checkout_sessions
SET payment_status = 'processing', attempt_id = sqlc.arg(attempt_id)::uuid,
    payment_method_id = sqlc.narg(payment_method_id)::uuid, psp_id = sqlc.arg(psp_id)::uuid,
    last_payment_error = NULL, updated_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid AND status = 'open'
  AND payment_status <> 'processing' AND expires_at > sqlc.arg(now)::timestamptz;

-- name: SetCheckoutPaymentPending :execrows
UPDATE billing.checkout_sessions
SET payment_status = sqlc.arg(payment_status)::text, updated_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid
  AND status = 'open' AND attempt_id = sqlc.arg(attempt_id)::uuid
  AND sqlc.arg(payment_status)::text IN ('requires_action', 'processing');

-- name: SetCheckoutPaymentFailed :execrows
UPDATE billing.checkout_sessions
SET payment_status = 'requires_payment_method', last_payment_error = sqlc.arg(last_payment_error)::jsonb,
    updated_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid
  AND status = 'open' AND attempt_id = sqlc.arg(attempt_id)::uuid;

-- name: CompleteCheckoutSession :execrows
UPDATE billing.checkout_sessions
SET status = 'complete', payment_status = 'succeeded', invoice_id = sqlc.arg(invoice_id)::uuid,
    payment_id = sqlc.narg(payment_id)::uuid, payment_method_id = sqlc.narg(payment_method_id)::uuid, last_payment_error = NULL,
    completed_at = sqlc.arg(now)::timestamptz, updated_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid
  AND status IN ('open', 'expired') AND invoice_id IS NULL;

-- name: ExpireCheckoutSession :execrows
UPDATE billing.checkout_sessions
SET status = 'expired', payment_status = 'requires_payment_method',
    expired_at = LEAST(expires_at, sqlc.arg(now)::timestamptz), updated_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid
  AND status = 'open' AND payment_status <> 'processing';

-- name: ListDueCheckoutSessions :many
SELECT id FROM billing.checkout_sessions
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND status = 'open' AND payment_status <> 'processing'
  AND expires_at <= sqlc.arg(now)::timestamptz
ORDER BY expires_at, id
LIMIT sqlc.arg(row_limit)::integer;

-- name: CreateCheckoutInvoice :execrows
-- An invoice is issued only in the checkout's settlement transaction.
INSERT INTO billing.invoices (
    merchant_id, id, customer_id, origin, status, payment_status, currency, total,
    checkout_session_id, created_at, updated_at
)
SELECT merchant_id, sqlc.arg(invoice_id)::uuid, customer_id, 'checkout',
    'open', 'requires_payment_method', currency, total, id,
    sqlc.arg(now)::timestamptz, sqlc.arg(now)::timestamptz
FROM billing.checkout_sessions
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(checkout_session_id)::uuid
  AND status IN ('open', 'expired') AND invoice_id IS NULL;

-- name: CopyCheckoutInvoiceLines :exec
INSERT INTO billing.invoice_lines (
    merchant_id, invoice_id, customer_id, "position", price_id, product_id, description,
    quantity, unit_amount, amount, ownership, claim_key, billing_interval_hours,
    billing_interval_months, access_duration_hours, credit_grant, provider_access_default, created_at
)
SELECT line.merchant_id, sqlc.arg(invoice_id)::uuid, checkout.customer_id,
    line."position", line.price_id, line.product_id, line.description, line.quantity,
    line.unit_amount, line.amount, line.ownership, line.claim_key, line.billing_interval_hours,
    line.billing_interval_months, line.access_duration_hours, line.credit_grant, line.provider_access_default,
    sqlc.arg(now)::timestamptz
FROM billing.checkout_session_lines line
JOIN billing.checkout_sessions checkout ON checkout.merchant_id = line.merchant_id AND checkout.id = line.checkout_session_id
WHERE line.merchant_id = sqlc.arg(merchant_id)::uuid AND line.checkout_session_id = sqlc.arg(checkout_session_id)::uuid
ORDER BY line."position";

-- name: RecordCheckoutLatePayment :execrows
UPDATE billing.checkout_sessions
SET payment_id = sqlc.arg(payment_id)::uuid, payment_status = 'succeeded', updated_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid
  AND status = 'expired' AND payment_id IS NULL;

-- name: MarkCheckoutSessionSubmitted :exec
WITH evidence AS (
    SELECT COALESCE(sqlc.narg(billing_country)::text, (
        SELECT upper(pm.metadata->>'billing_country')
        FROM billing.payment_methods pm
        WHERE pm.merchant_id = sqlc.arg(merchant_id)::uuid AND pm.id = sqlc.narg(payment_method_id)::uuid
          AND pm.customer_id = sqlc.arg(customer_id)::uuid AND upper(pm.metadata->>'billing_country') ~ '^[A-Z]{2}$'
    )) AS country
)
UPDATE billing.checkout_sessions c
SET submitted_at = coalesce(c.submitted_at, sqlc.arg(now)::timestamptz),
    ip_country = coalesce(c.ip_country, sqlc.narg(ip_country)::text),
    language = coalesce(c.language, sqlc.narg(language)::text),
    billing_country = coalesce(evidence.country, c.billing_country)
FROM evidence
WHERE c.merchant_id = sqlc.arg(merchant_id)::uuid AND c.id = sqlc.arg(id)::uuid
  AND c.customer_id = sqlc.arg(customer_id)::uuid AND c.status = 'open'
  AND c.expires_at > sqlc.arg(now)::timestamptz
  AND (c.submitted_at IS NULL OR c.ip_country IS NULL AND sqlc.narg(ip_country)::text IS NOT NULL
       OR c.language IS NULL AND sqlc.narg(language)::text IS NOT NULL
       OR evidence.country IS NOT NULL AND evidence.country IS DISTINCT FROM c.billing_country);

-- name: DeleteExpiredUnattemptedCheckouts :execrows
DELETE FROM billing.checkout_sessions c
WHERE (c.merchant_id, c.id) IN (
    SELECT pending.merchant_id, pending.id
    FROM billing.checkout_sessions pending
    WHERE pending.merchant_id = sqlc.arg(merchant_id)::uuid AND pending.status = 'expired'
      AND pending.payment_id IS NULL AND pending.attempt_id IS NULL
      AND pending.expired_at < sqlc.arg(before)::timestamptz
      AND NOT EXISTS (
          SELECT 1 FROM billing.collection_attempts ca
          WHERE ca.merchant_id = pending.merchant_id AND ca.checkout_session_id = pending.id
      )
    ORDER BY pending.expired_at
    LIMIT sqlc.arg(row_limit)::int
);

-- name: SettleCheckoutCollectionAttempt :execrows
-- Once the provider proves that money moved, retain that receipt even for an
-- expired or declined attempt. Another sale never replaces its first receipt.
UPDATE billing.collection_attempts
SET status = 'succeeded', payment_id = sqlc.arg(payment_id)::uuid,
    transaction_id = sqlc.arg(transaction_id)::text, updated_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid
  AND checkout_session_id = sqlc.arg(checkout_session_id)::uuid
  AND status <> 'succeeded' AND deleted_at IS NULL;

-- name: GetCheckoutSessionMerchant :many
SELECT checkout.merchant_id
FROM billing.checkout_sessions checkout
JOIN billing.merchants m ON m.id = checkout.merchant_id
WHERE checkout.id = sqlc.arg(id)::uuid AND m.deleted_at IS NULL AND m.status = 'active'
LIMIT 2;

-- name: ListCheckoutSessions :many
SELECT s.*
FROM billing.checkout_sessions s
WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid
  AND (sqlc.narg(customer_id)::uuid IS NULL OR s.customer_id = sqlc.narg(customer_id)::uuid)
  AND (sqlc.narg(status)::text IS NULL OR sqlc.narg(status)::text = CASE
       WHEN s.status = 'open' AND s.payment_status <> 'processing' AND s.expires_at <= sqlc.arg(now)::timestamptz THEN 'expired'
       ELSE s.status END)
  AND (sqlc.narg(origin)::text IS NULL OR s.origin = sqlc.narg(origin)::text)
  AND (sqlc.narg(after_created_at)::timestamptz IS NULL
       OR (s.created_at, s.id) < (sqlc.narg(after_created_at)::timestamptz, sqlc.narg(after_id)::uuid))
ORDER BY s.created_at DESC, s.id DESC
LIMIT sqlc.arg(row_limit)::int;

-- name: ListCheckoutSessionLinesByIDs :many
SELECT *
FROM billing.checkout_session_lines
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND checkout_session_id = ANY(sqlc.arg(ids)::uuid[])
ORDER BY checkout_session_id, "position";

-- name: MarkCheckoutSessionOpened :exec
UPDATE billing.checkout_sessions
SET opened_at = sqlc.arg(now)::timestamptz,
    ip_country = coalesce(ip_country, sqlc.narg(ip_country)::text),
    language = coalesce(language, sqlc.narg(language)::text)
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid
  AND customer_id = sqlc.arg(customer_id)::uuid AND status = 'open'
  AND payment_status <> 'processing' AND expires_at > sqlc.arg(now)::timestamptz AND opened_at IS NULL;

-- name: EraseCustomerCheckoutAttribution :exec
UPDATE billing.checkout_sessions
SET attribution_source = NULL, attribution_medium = NULL, attribution_campaign = NULL,
    attribution_term = NULL, attribution_content = NULL, attribution_referrer = NULL, attribution_affiliate = NULL
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = sqlc.arg(customer_id)::uuid
  AND num_nonnulls(attribution_source, attribution_medium, attribution_campaign, attribution_term,
      attribution_content, attribution_referrer, attribution_affiliate) > 0;

-- name: ListLapsedCheckoutHolders :many
SELECT id FROM billing.checkout_sessions
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = ANY(sqlc.arg(ids)::uuid[])
  AND (status = 'expired' OR status = 'open' AND payment_status <> 'processing' AND expires_at <= sqlc.arg(now)::timestamptz);

-- name: ReleaseLapsedPurchaseClaims :exec
-- The caller holds the customer row before replacing any claim. The expiry
-- pass still records the expired document and abandons its attempt.
DELETE FROM billing.ownership_claims c
WHERE c.merchant_id = sqlc.arg(merchant_id)::uuid AND c.customer_id = sqlc.arg(customer_id)::uuid
  AND c.claim_key = ANY(sqlc.arg(claim_keys)::text[])
  AND (
    c.holder_type = 'checkout_session' AND EXISTS (
        SELECT 1 FROM billing.checkout_sessions s
        WHERE s.merchant_id = c.merchant_id AND s.id = c.checkout_session_id
          AND (s.status = 'expired' OR s.status = 'open' AND s.payment_status <> 'processing' AND s.expires_at <= sqlc.arg(now)::timestamptz)
    )
    OR sqlc.arg(include_legacy)::boolean AND c.holder_type = 'invoice' AND EXISTS (
        SELECT 1 FROM billing.invoices i
        WHERE i.merchant_id = c.merchant_id AND i.id = c.invoice_id AND i.origin = 'customer'
          AND (i.status = 'expired' OR i.status = 'open' AND i.payment_status <> 'processing' AND i.expires_at <= sqlc.arg(now)::timestamptz)
    )
);
