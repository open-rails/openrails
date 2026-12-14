-- name: CreateCheckoutSession :one
INSERT INTO billing.checkout_sessions (
    merchant_id, customer_id, origin, status, currency, subtotal, discount_amount,
    collect_shipping, shipping_address, billing_address, shipping_options, shipping_option,
    shipping_amount, shipping_provider, shipping_quote_id, shipping_quote_expires_at,
    tax_amount, tax_inclusive_amount, tax_provider, tax_provider_key, tax_behavior, tax_valuation, tax_calculation_id, tax_address, tax_exempt, customer_tax_id, total, credited_amount,
    discount_id, discount_code_id, idempotency_key,
    request_digest, lines_digest, expires_at, created_at, updated_at, payment_status,
    customer_type, purchase_number, ip_country, language,
    attribution_source, attribution_medium, attribution_campaign, attribution_term,
    attribution_content, attribution_referrer, attribution_affiliate
)
VALUES (
    sqlc.arg(merchant_id)::uuid, sqlc.narg(customer_id)::uuid, sqlc.arg(origin)::text,
    'open', sqlc.arg(currency)::text, sqlc.arg(subtotal)::bigint, sqlc.arg(discount_amount)::bigint,
    sqlc.arg(collect_shipping)::boolean, sqlc.narg(shipping_address)::jsonb, sqlc.narg(billing_address)::jsonb,
    sqlc.narg(shipping_options)::jsonb, sqlc.narg(shipping_option)::jsonb,
    sqlc.arg(shipping_amount)::bigint, sqlc.arg(shipping_provider)::text,
    sqlc.narg(shipping_quote_id)::text, sqlc.narg(shipping_quote_expires_at)::timestamptz,
    sqlc.arg(tax_amount)::bigint, sqlc.arg(tax_inclusive_amount)::bigint, sqlc.arg(tax_provider)::text,
    sqlc.narg(tax_provider_key)::text, sqlc.narg(tax_behavior)::text, sqlc.narg(tax_valuation)::jsonb,
    sqlc.narg(tax_calculation_id)::text, sqlc.narg(tax_address)::jsonb, sqlc.arg(tax_exempt)::text, sqlc.narg(customer_tax_id)::jsonb, sqlc.arg(total)::bigint, sqlc.arg(credited_amount)::bigint,
    sqlc.narg(discount_id)::uuid, sqlc.narg(discount_code_id)::uuid,
    sqlc.narg(idempotency_key)::text, sqlc.narg(request_digest)::bytea,
    sqlc.narg(lines_digest)::bytea, sqlc.arg(expires_at)::timestamptz, sqlc.arg(now)::timestamptz,
    sqlc.arg(now)::timestamptz, 'requires_payment_method',
    sqlc.narg(customer_type)::text, sqlc.narg(purchase_number)::int,
    sqlc.narg(ip_country)::text, sqlc.narg(language)::text,
    sqlc.narg(attribution_source)::text, sqlc.narg(attribution_medium)::text,
    sqlc.narg(attribution_campaign)::text, sqlc.narg(attribution_term)::text,
    sqlc.narg(attribution_content)::text, sqlc.narg(attribution_referrer)::text, sqlc.narg(attribution_affiliate)::text
)
-- A concurrent create of the same key or open lines inserts nothing.
ON CONFLICT DO NOTHING
RETURNING *;

-- name: SetCheckoutSessionCreditedAmount :one
UPDATE billing.checkout_sessions
SET credited_amount = sqlc.arg(credited_amount)::bigint,
    updated_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND id = sqlc.arg(id)::uuid
  AND status = 'open'
  AND total IS NOT NULL
  AND sqlc.arg(credited_amount)::bigint >= 0
  AND sqlc.arg(credited_amount)::bigint <= total
RETURNING *;

-- name: GetCheckoutSession :one
SELECT * FROM billing.checkout_sessions
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid;

-- name: CheckoutCreditStillHeld :one
-- Sessions opened before credit moved to payment admission can still hold a draw.
SELECT (EXISTS (
    SELECT 1 FROM billing.credit_transactions
    WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = sqlc.arg(customer_id)::uuid
      AND currency = sqlc.arg(currency)::text AND operation = 'order' AND source = 'checkout_credit'
      AND source_id = 'checkout:' || sqlc.arg(id)::uuid::text AND type = 'spend'
) AND NOT EXISTS (
    SELECT 1 FROM billing.credit_grants
    WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = sqlc.arg(customer_id)::uuid
      AND source_id LIKE 'checkout_expire:' || sqlc.arg(id)::uuid::text || '/%'
))::boolean AS held;

-- name: ListCheckoutCreditToReconcile :many
SELECT s.merchant_id, s.id, s.customer_id
FROM billing.checkout_sessions s
WHERE s.status = 'open' AND s.payment_status = 'requires_payment_method'
  AND s.credited_amount > 0 AND s.customer_id IS NOT NULL
  AND EXISTS (
      SELECT 1 FROM billing.credit_transactions t
      WHERE t.merchant_id = s.merchant_id AND t.customer_id = s.customer_id AND t.currency = s.currency
        AND t.operation = 'order' AND t.source = 'checkout_credit' AND t.source_id = 'checkout:' || s.id::text AND t.type = 'spend'
  ) AND NOT EXISTS (
      SELECT 1 FROM billing.credit_grants g
      WHERE g.merchant_id = s.merchant_id AND g.customer_id = s.customer_id
        AND g.source_id LIKE 'checkout_expire:' || s.id::text || '/%'
  )
ORDER BY s.merchant_id, s.expires_at, s.id
LIMIT sqlc.arg(row_limit)::integer;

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
    quantity, unit_amount, amount, discount_amount, tax_amount, tax_inclusive_amount, ownership, claim_key, billing_interval_hours,
    billing_interval_months, access_duration_hours, credit_grant, provider_access_default
)
VALUES (
    sqlc.arg(merchant_id)::uuid, sqlc.arg(checkout_session_id)::uuid, sqlc.arg(position)::integer,
    sqlc.arg(price_id)::uuid, sqlc.arg(product_id)::uuid, sqlc.arg(description)::text,
    sqlc.narg(quantity)::integer, sqlc.arg(unit_amount)::bigint, sqlc.arg(amount)::bigint, sqlc.arg(discount_amount)::bigint,
    sqlc.arg(tax_amount)::bigint, sqlc.arg(tax_inclusive_amount)::bigint,
    sqlc.arg(ownership)::text, sqlc.narg(claim_key)::text, sqlc.narg(billing_interval_hours)::integer,
    sqlc.narg(billing_interval_months)::integer, sqlc.narg(access_duration_hours)::integer, sqlc.narg(credit_grant)::jsonb,
    sqlc.arg(provider_access_default)::boolean
);

-- name: ListCheckoutSessionLines :many
SELECT * FROM billing.checkout_session_lines
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND checkout_session_id = sqlc.arg(checkout_session_id)::uuid
ORDER BY "position";

-- name: StartCheckoutCollection :execrows
UPDATE billing.checkout_sessions
SET payment_status = 'processing', collection_id = sqlc.arg(operation_id)::uuid, collection_action_id = NULL,
    payment_method_id = sqlc.narg(payment_method_id)::uuid, psp_id = sqlc.arg(psp_id)::uuid,
    last_payment_error = NULL, updated_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid AND status = 'open'
  AND payment_status <> 'processing' AND expires_at > sqlc.arg(now)::timestamptz
  AND NOT EXISTS (
      SELECT 1 FROM billing.actions a
      WHERE a.merchant_id = billing.checkout_sessions.merchant_id
        AND a.checkout_session_id = billing.checkout_sessions.id
        AND a.collection_bound_at IS NOT NULL
        AND a.status IN ('pending', 'in_flight', 'unknown_needs_verify', 'failed_retryable')
  );

-- name: StartCheckoutActionCollection :execrows
UPDATE billing.checkout_sessions
SET payment_status = 'processing', collection_id = NULL, collection_action_id = sqlc.arg(operation_id)::uuid,
    payment_method_id = sqlc.narg(payment_method_id)::uuid, psp_id = sqlc.arg(psp_id)::uuid,
    last_payment_error = NULL, updated_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid AND status = 'open'
  AND payment_status <> 'processing' AND expires_at > sqlc.arg(now)::timestamptz
  AND NOT EXISTS (
      SELECT 1 FROM billing.payment_collections pc
      WHERE pc.merchant_id = billing.checkout_sessions.merchant_id
        AND pc.checkout_session_id = billing.checkout_sessions.id
        AND pc.status = 'requires_action'
  );

-- name: SetCheckoutPaymentPending :execrows
UPDATE billing.checkout_sessions
SET payment_status = sqlc.arg(payment_status)::text, updated_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid
  AND status = 'open'
  AND payment_status IN ('requires_action', 'processing')
  AND sqlc.arg(payment_status)::text IN ('requires_action', 'processing')
  AND (
      (
          collection_id = sqlc.arg(operation_id)::uuid
          AND EXISTS (
              SELECT 1 FROM billing.payment_collections c
              WHERE c.merchant_id = billing.checkout_sessions.merchant_id
                AND c.id = billing.checkout_sessions.collection_id
                AND c.status = 'requires_action'
          )
      )
      OR (
          collection_action_id = sqlc.arg(operation_id)::uuid
          AND EXISTS (
              SELECT 1 FROM billing.actions a
              WHERE a.merchant_id = billing.checkout_sessions.merchant_id
                AND a.id = billing.checkout_sessions.collection_action_id
                AND a.collection_bound_at IS NOT NULL
                AND a.status IN ('pending', 'in_flight', 'unknown_needs_verify', 'failed_retryable')
          )
      )
  );

-- name: SetCheckoutPaymentFailed :execrows
UPDATE billing.checkout_sessions
SET payment_status = 'requires_payment_method', last_payment_error = sqlc.arg(last_payment_error)::jsonb,
    updated_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid
  AND status = 'open'
  AND (collection_id = sqlc.arg(operation_id)::uuid OR collection_action_id = sqlc.arg(operation_id)::uuid);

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

-- name: ExpirePaidCheckoutSession :execrows
-- A checkout closes when a confirmed payment cannot fulfill it.
UPDATE billing.checkout_sessions
SET status = 'expired', payment_status = 'requires_payment_method',
    expired_at = sqlc.arg(now)::timestamptz, updated_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid AND status = 'open';

-- name: ListDueCheckoutSessions :many
SELECT id FROM billing.checkout_sessions
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND status = 'open' AND payment_status <> 'processing'
  AND expires_at <= sqlc.arg(now)::timestamptz
ORDER BY expires_at, id
LIMIT sqlc.arg(row_limit)::integer;

-- name: CreateCheckoutInvoice :execrows
-- An invoice is issued only in the checkout's settlement transaction.
INSERT INTO billing.invoices (
    merchant_id, id, customer_id, origin, status, payment_status, currency,
    subtotal, discount_amount,
    shipping_address, billing_address, shipping_option, shipping_amount, shipping_provider,
    tax_amount, tax_inclusive_amount, tax_provider, tax_provider_key, tax_behavior, tax_valuation, tax_calculation_id,
    tax_address, tax_exempt, customer_tax_id, total, credited_amount, discount_id, discount_code_id, discount_snapshot,
    number, finalized_at, checkout_session_id, created_at, updated_at, collection_method
)
SELECT cs.merchant_id, sqlc.arg(invoice_id)::uuid, cs.customer_id, 'checkout',
    'open', 'requires_payment_method', cs.currency,
    cs.subtotal, cs.discount_amount,
    cs.shipping_address, cs.billing_address, cs.shipping_option, cs.shipping_amount, cs.shipping_provider,
    cs.tax_amount, cs.tax_inclusive_amount, cs.tax_provider, cs.tax_provider_key, cs.tax_behavior, cs.tax_valuation, cs.tax_calculation_id,
    cs.tax_address, cs.tax_exempt, cs.customer_tax_id,
    cs.total, cs.credited_amount, cs.discount_id, cs.discount_code_id, sqlc.narg(discount_snapshot)::jsonb,
    sqlc.arg(number)::bigint, sqlc.arg(now)::timestamptz, cs.id,
    sqlc.arg(now)::timestamptz, sqlc.arg(now)::timestamptz, 'charge_automatically'
FROM billing.checkout_sessions cs
WHERE cs.merchant_id = sqlc.arg(merchant_id)::uuid AND cs.id = sqlc.arg(checkout_session_id)::uuid
  AND cs.customer_id IS NOT NULL
  AND cs.status IN ('open', 'expired') AND cs.invoice_id IS NULL;

-- name: CopyCheckoutInvoiceLines :exec
INSERT INTO billing.invoice_lines (
    merchant_id, invoice_id, customer_id, "position", price_id, product_id, description,
    quantity, unit_amount, amount, discount_amount, tax_amount, tax_inclusive_amount, ownership, claim_key, billing_interval_hours,
    billing_interval_months, access_duration_hours, credit_grant, provider_access_default, created_at
)
SELECT line.merchant_id, sqlc.arg(invoice_id)::uuid, checkout.customer_id,
    line."position", line.price_id, line.product_id, line.description, line.quantity,
    line.unit_amount, line.amount, line.discount_amount, line.tax_amount, line.tax_inclusive_amount, line.ownership, line.claim_key, line.billing_interval_hours,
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
        SELECT upper(pm.billing_details->'address'->>'country')
        FROM billing.payment_methods pm
        WHERE pm.merchant_id = sqlc.arg(merchant_id)::uuid AND pm.id = sqlc.narg(payment_method_id)::uuid
          AND pm.customer_id = sqlc.arg(customer_id)::uuid AND upper(pm.billing_details->'address'->>'country') ~ '^[A-Z]{2}$'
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
      AND pending.payment_id IS NULL AND pending.collection_id IS NULL AND pending.collection_action_id IS NULL
      AND pending.expired_at < sqlc.arg(before)::timestamptz
      AND NOT EXISTS (
          SELECT 1 FROM billing.payment_collections ca
          WHERE ca.merchant_id = pending.merchant_id AND ca.checkout_session_id = pending.id
      )
      AND NOT EXISTS (
          SELECT 1 FROM billing.actions a
          WHERE a.merchant_id = pending.merchant_id AND a.checkout_session_id = pending.id
      )
      AND NOT EXISTS (
          SELECT 1 FROM billing.discount_redemptions dr
          WHERE dr.merchant_id = pending.merchant_id AND dr.checkout_session_id = pending.id
      )
      AND NOT EXISTS (
          SELECT 1 FROM billing.payment_attempts pa
          WHERE pa.merchant_id = pending.merchant_id AND pa.checkout_session_id = pending.id
      )
    ORDER BY pending.expired_at
    LIMIT sqlc.arg(row_limit)::int
);

-- name: GetCheckoutSessionMerchant :many
SELECT checkout.merchant_id
FROM billing.checkout_sessions checkout
JOIN billing.merchants m ON m.id = checkout.merchant_id
WHERE checkout.id = sqlc.arg(id)::uuid AND m.deleted_at IS NULL AND m.status = 'active'
LIMIT 2;

-- name: ListCheckoutSessions :many
SELECT s.*
FROM billing.checkout_sessions s
WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid AND s.status <> 'draft'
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
    attribution_term = NULL, attribution_content = NULL, attribution_referrer = NULL, attribution_affiliate = NULL,
    tax_address = NULL, customer_tax_id = NULL,
    shipping_address = NULL, billing_address = NULL
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = sqlc.arg(customer_id)::uuid
  AND num_nonnulls(attribution_source, attribution_medium, attribution_campaign, attribution_term,
      attribution_content, attribution_referrer, attribution_affiliate, tax_address, customer_tax_id,
      shipping_address, billing_address) > 0;


-- A draft is the customer's cart: one per customer, its lines priced on every
-- read, frozen into an open session when they start to pay.

-- name: GetCheckoutDraft :one
SELECT * FROM billing.checkout_sessions
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = sqlc.arg(customer_id)::uuid AND status = 'draft';

-- name: LockCheckoutDraft :one
SELECT * FROM billing.checkout_sessions
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = sqlc.arg(customer_id)::uuid AND status = 'draft'
FOR UPDATE;

-- LockOrCreateCheckoutDraft takes the customer's draft's row lock for one
-- change, creating an empty draft when there is none: the conflict update
-- locks the draft it finds, and one frozen or deleted meanwhile leaves room
-- for a new one.
-- name: LockOrCreateCheckoutDraft :one
INSERT INTO billing.checkout_sessions (
    merchant_id, customer_id, origin, status, draft_lines, payment_status, expires_at, created_at, updated_at
)
VALUES (
    sqlc.arg(merchant_id)::uuid, sqlc.arg(customer_id)::uuid, 'customer', 'draft', '[]'::jsonb,
    'requires_payment_method', sqlc.arg(expires_at)::timestamptz, sqlc.arg(now)::timestamptz, sqlc.arg(now)::timestamptz
)
ON CONFLICT (merchant_id, customer_id) WHERE status = 'draft'
DO UPDATE SET draft_lines = billing.checkout_sessions.draft_lines
RETURNING *;

-- name: SetCheckoutDraftLines :exec
UPDATE billing.checkout_sessions
SET draft_lines = sqlc.arg(draft_lines)::jsonb,
    shipping_options = NULL, shipping_quote_id = NULL, shipping_quote_expires_at = NULL,
    revision = revision + 1, expires_at = sqlc.arg(expires_at)::timestamptz,
    updated_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid AND status = 'draft';

-- name: SetCheckoutDraftDiscountCode :exec
UPDATE billing.checkout_sessions
SET draft_discount_code = sqlc.narg(draft_discount_code)::text,
    shipping_options = NULL, shipping_quote_id = NULL, shipping_quote_expires_at = NULL,
    revision = revision + 1, expires_at = sqlc.arg(expires_at)::timestamptz,
    updated_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid AND status = 'draft';

-- name: SetCheckoutDraftTaxAddress :exec
UPDATE billing.checkout_sessions
SET tax_address = sqlc.narg(tax_address)::jsonb, revision = revision + 1, expires_at = sqlc.arg(expires_at)::timestamptz,
    updated_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid AND status = 'draft';

-- name: SetCheckoutDraftShipping :exec
UPDATE billing.checkout_sessions
SET shipping_address = sqlc.narg(shipping_address)::jsonb,
    billing_address = sqlc.narg(billing_address)::jsonb,
    shipping_options = sqlc.narg(shipping_options)::jsonb,
    shipping_option = sqlc.narg(shipping_option)::jsonb,
    shipping_quote_id = sqlc.narg(shipping_quote_id)::text,
    shipping_quote_expires_at = sqlc.narg(shipping_quote_expires_at)::timestamptz,
    revision = revision + 1,
    expires_at = sqlc.arg(expires_at)::timestamptz,
    updated_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid AND status = 'draft';

-- name: ClearCheckoutDraftShippingCache :exec
UPDATE billing.checkout_sessions
SET shipping_options = NULL,
    shipping_option = NULL,
    shipping_quote_id = NULL,
    shipping_quote_expires_at = NULL,
    revision = revision + 1,
    updated_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND customer_id = sqlc.arg(customer_id)::uuid
  AND status = 'draft'
  AND (shipping_options IS NOT NULL OR shipping_option IS NOT NULL OR shipping_quote_id IS NOT NULL OR shipping_quote_expires_at IS NOT NULL);

-- name: UpdateOpenCheckoutSessionShipping :one
UPDATE billing.checkout_sessions
SET discount_id = sqlc.narg(discount_id)::uuid,
    discount_code_id = sqlc.narg(discount_code_id)::uuid,
    discount_amount = sqlc.arg(discount_amount)::bigint,
    shipping_address = sqlc.narg(shipping_address)::jsonb,
    billing_address = sqlc.narg(billing_address)::jsonb,
    shipping_options = sqlc.narg(shipping_options)::jsonb,
    shipping_option = sqlc.narg(shipping_option)::jsonb,
    shipping_amount = sqlc.arg(shipping_amount)::bigint,
    shipping_provider = sqlc.arg(shipping_provider)::text,
    shipping_quote_id = sqlc.narg(shipping_quote_id)::text,
    shipping_quote_expires_at = sqlc.narg(shipping_quote_expires_at)::timestamptz,
    tax_amount = sqlc.arg(tax_amount)::bigint,
    tax_inclusive_amount = sqlc.arg(tax_inclusive_amount)::bigint,
    tax_provider = sqlc.arg(tax_provider)::text,
    tax_provider_key = sqlc.narg(tax_provider_key)::text,
    tax_behavior = sqlc.narg(tax_behavior)::text,
    tax_valuation = sqlc.narg(tax_valuation)::jsonb,
    tax_calculation_id = sqlc.narg(tax_calculation_id)::text,
    tax_address = sqlc.narg(tax_address)::jsonb,
    tax_exempt = sqlc.arg(tax_exempt)::text,
    customer_tax_id = sqlc.narg(customer_tax_id)::jsonb,
    total = sqlc.arg(total)::bigint,
    credited_amount = sqlc.arg(credited_amount)::bigint,
    revision = revision + 1,
    updated_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid
  AND status = 'open' AND payment_status = 'requires_payment_method'
RETURNING *;

-- name: UpdateCheckoutSessionLineDiscount :exec
UPDATE billing.checkout_session_lines
SET discount_amount = sqlc.arg(discount_amount)::bigint
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND checkout_session_id = sqlc.arg(checkout_session_id)::uuid
  AND "position" = sqlc.arg(position)::integer;

-- name: UpdateCheckoutSessionLineTax :exec
UPDATE billing.checkout_session_lines
SET tax_amount = sqlc.arg(tax_amount)::bigint,
    tax_inclusive_amount = sqlc.arg(tax_inclusive_amount)::bigint
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND checkout_session_id = sqlc.arg(checkout_session_id)::uuid
  AND "position" = sqlc.arg(position)::integer;

-- name: BindCheckoutSessionCustomer :one
UPDATE billing.checkout_sessions
SET customer_id = sqlc.arg(customer_id)::uuid,
    customer_type = COALESCE(customer_type, sqlc.narg(customer_type)::text),
    purchase_number = COALESCE(purchase_number, sqlc.narg(purchase_number)::int),
    revision = revision + 1,
    updated_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid
  AND origin = 'merchant' AND status = 'open'
  AND payment_status = 'requires_payment_method'
  AND customer_id IS NULL
RETURNING *;

-- name: DeleteCheckoutDraft :exec
DELETE FROM billing.checkout_sessions
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = sqlc.arg(customer_id)::uuid AND status = 'draft';

-- FreezeCheckoutDraft turns a draft into an open session with the terms its
-- lines were just priced at; CreateCheckoutSessionLine stores the lines.
-- name: FreezeCheckoutDraft :one
UPDATE billing.checkout_sessions
SET status = 'open', draft_lines = NULL, draft_discount_code = NULL, currency = sqlc.arg(currency)::text,
    subtotal = sqlc.arg(subtotal)::bigint, discount_amount = sqlc.arg(discount_amount)::bigint,
    collect_shipping = sqlc.arg(collect_shipping)::boolean,
    shipping_address = sqlc.narg(shipping_address)::jsonb,
    billing_address = sqlc.narg(billing_address)::jsonb,
    shipping_options = sqlc.narg(shipping_options)::jsonb,
    shipping_option = sqlc.narg(shipping_option)::jsonb,
    shipping_amount = sqlc.arg(shipping_amount)::bigint,
    shipping_provider = sqlc.arg(shipping_provider)::text,
    shipping_quote_id = sqlc.narg(shipping_quote_id)::text,
    shipping_quote_expires_at = sqlc.narg(shipping_quote_expires_at)::timestamptz,
    tax_amount = sqlc.arg(tax_amount)::bigint, tax_inclusive_amount = sqlc.arg(tax_inclusive_amount)::bigint,
    tax_provider = sqlc.arg(tax_provider)::text, tax_provider_key = sqlc.narg(tax_provider_key)::text,
    tax_behavior = sqlc.narg(tax_behavior)::text, tax_valuation = sqlc.narg(tax_valuation)::jsonb,
    tax_calculation_id = sqlc.narg(tax_calculation_id)::text,
    tax_address = sqlc.narg(tax_address)::jsonb, tax_exempt = sqlc.arg(tax_exempt)::text,
    customer_tax_id = sqlc.narg(customer_tax_id)::jsonb, total = sqlc.arg(total)::bigint,
    credited_amount = sqlc.arg(credited_amount)::bigint,
    discount_id = sqlc.narg(discount_id)::uuid, discount_code_id = sqlc.narg(discount_code_id)::uuid,
    idempotency_key = sqlc.narg(idempotency_key)::text, request_digest = sqlc.narg(request_digest)::bytea,
    expires_at = sqlc.arg(expires_at)::timestamptz, created_at = sqlc.arg(now)::timestamptz, updated_at = sqlc.arg(now)::timestamptz,
    customer_type = sqlc.narg(customer_type)::text, purchase_number = sqlc.narg(purchase_number)::int,
    ip_country = sqlc.narg(ip_country)::text, language = sqlc.narg(language)::text,
    attribution_source = sqlc.narg(attribution_source)::text, attribution_medium = sqlc.narg(attribution_medium)::text,
    attribution_campaign = sqlc.narg(attribution_campaign)::text, attribution_term = sqlc.narg(attribution_term)::text,
    attribution_content = sqlc.narg(attribution_content)::text, attribution_referrer = sqlc.narg(attribution_referrer)::text,
    attribution_affiliate = sqlc.narg(attribution_affiliate)::text
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid AND status = 'draft'
RETURNING *;

-- Retention: a draft goes 30 days after its last change, across merchants.
-- Bounded: row_limit caps one statement and the cleanup worker loops; SKIP
-- LOCKED leaves a draft being changed to its change.
-- name: DeleteExpiredCheckoutDrafts :execrows
DELETE FROM billing.checkout_sessions c
USING (
    SELECT merchant_id, id FROM billing.checkout_sessions
    WHERE status = 'draft' AND expires_at <= sqlc.arg(now)::timestamptz
    ORDER BY expires_at
    LIMIT sqlc.arg(row_limit)::int
    FOR UPDATE SKIP LOCKED
) lapsed
WHERE c.merchant_id = lapsed.merchant_id AND c.id = lapsed.id
  AND c.status = 'draft' AND c.expires_at <= sqlc.arg(now)::timestamptz;
