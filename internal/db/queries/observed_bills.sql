-- name: LockProviderBillIdentity :exec
-- Serializes the first recording of one provider bill.
SELECT pg_advisory_xact_lock(hashtextextended(sqlc.arg(merchant_id)::text || ':' || sqlc.arg(psp_id)::text || ':' || sqlc.arg(source_kind)::text || ':' || sqlc.arg(source_key)::text, 0));

-- name: GetInvoiceBySource :one
-- The invoice a provider bill recorded.
SELECT * FROM billing.invoices
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND psp_id = sqlc.arg(psp_id)::uuid
  AND source_kind = sqlc.arg(source_kind)::text AND source_key = sqlc.arg(source_key)::text
FOR NO KEY UPDATE;

-- name: LatestPaidRenewalStart :one
-- When the subscription's latest paid renewal began: its next cycle is unpaid.
SELECT period_starts_at::timestamptz FROM billing.invoices
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND origin = 'subscription' AND subscription_id = sqlc.arg(subscription_id)::uuid
  AND subscription_bill_kind = 'renewal' AND status = 'paid'
ORDER BY period_starts_at DESC LIMIT 1;

-- name: CreateObservedInvoice :one
-- The invoice of a provider bill, keyed by its source. A subscription's bill
-- names the checkout that bought it.
INSERT INTO billing.invoices (merchant_id, id, customer_id, origin, status, payment_status, currency, subtotal, discount_amount,
    tax_amount, tax_inclusive_amount, tax_provider, tax_provider_key, tax_behavior, tax_valuation, tax_calculation_id, tax_address, tax_exempt, customer_tax_id,
    total, credited_amount, number, finalized_at,
    psp_id, collection_owner, subscription_bill_kind, subscription_id, period_starts_at, period_ends_at, due_at, created_at, updated_at,
    source_kind, source_key, checkout_session_id, dunning_declines, dunning_transient_declines, collection_method)
VALUES (sqlc.arg(merchant_id)::uuid, sqlc.arg(id)::uuid, sqlc.arg(customer_id)::uuid, sqlc.arg(origin)::text,
    'open', 'requires_payment_method', sqlc.arg(currency)::text, sqlc.arg(subtotal)::bigint, sqlc.arg(discount_amount)::bigint,
    sqlc.arg(tax_amount)::bigint, sqlc.arg(tax_inclusive_amount)::bigint, sqlc.arg(tax_provider)::text, sqlc.narg(tax_provider_key)::text, sqlc.narg(tax_behavior)::text, sqlc.narg(tax_valuation)::jsonb, sqlc.narg(tax_calculation_id)::text,
    sqlc.narg(tax_address)::jsonb, sqlc.arg(tax_exempt)::text, sqlc.narg(customer_tax_id)::jsonb,
    sqlc.arg(total)::bigint, sqlc.arg(credited_amount)::bigint, sqlc.arg(number)::bigint, sqlc.arg(now)::timestamptz, sqlc.arg(psp_id)::uuid,
    sqlc.arg(collection_owner)::text, sqlc.narg(subscription_bill_kind)::text, sqlc.narg(subscription_id)::uuid,
    sqlc.narg(period_starts_at)::timestamptz, sqlc.narg(period_ends_at)::timestamptz, sqlc.narg(due_at)::timestamptz,
    sqlc.arg(now)::timestamptz, sqlc.arg(now)::timestamptz, sqlc.arg(source_kind)::text, sqlc.arg(source_key)::text,
    (SELECT s.checkout_session_id FROM billing.subscriptions s
     WHERE sqlc.arg(origin)::text = 'subscription' AND s.merchant_id = sqlc.arg(merchant_id)::uuid AND s.id = sqlc.narg(subscription_id)::uuid),
    -- A renewal OpenRails duns carries a dunning case.
    CASE WHEN sqlc.arg(origin)::text = 'subscription' AND sqlc.narg(subscription_bill_kind)::text = 'renewal' AND sqlc.arg(collection_owner)::text IN ('engine', 'nmi_schedule') THEN 0 END,
    CASE WHEN sqlc.arg(origin)::text = 'subscription' AND sqlc.narg(subscription_bill_kind)::text = 'renewal' AND sqlc.arg(collection_owner)::text IN ('engine', 'nmi_schedule') THEN 0 END,
    -- A provider's or a schedule's bill is charged automatically.
    'charge_automatically')
RETURNING *;

-- name: BindObservedInvoiceOwner :execrows
UPDATE billing.invoices o SET collection_owner = sqlc.arg(collection_owner)::text, psp_id = sqlc.arg(psp_id)::uuid
WHERE o.merchant_id = sqlc.arg(merchant_id)::uuid AND o.id = sqlc.arg(invoice_id)::uuid
  AND ((o.collection_owner = sqlc.arg(collection_owner)::text AND (o.psp_id IS NULL OR o.psp_id = sqlc.arg(psp_id)::uuid)) OR
      -- A checkout no provider bill bound yet is the provider's whose charge paid it, whichever PSP its last attempt used.
      (o.origin IN ('checkout', 'merchant') AND o.collection_owner = 'engine'));

-- name: CreateObservedInvoiceLine :exec
INSERT INTO billing.invoice_lines (merchant_id, id, invoice_id, customer_id, "position", price_id, product_id, description,
    quantity, unit_amount, amount, discount_amount, tax_amount, tax_inclusive_amount, ownership, claim_key, billing_interval_hours, billing_interval_months, access_duration_hours, provider_access_default, subscription_id, subscription_item_id, source, provider_amount, created_at)
VALUES (sqlc.arg(merchant_id)::uuid, sqlc.arg(id)::uuid, sqlc.arg(invoice_id)::uuid, sqlc.arg(customer_id)::uuid, sqlc.arg(position)::int,
    sqlc.narg(price_id)::uuid, sqlc.narg(product_id)::uuid, sqlc.arg(description)::text, sqlc.narg(quantity)::int,
    sqlc.arg(unit_amount)::bigint, sqlc.arg(amount)::bigint, sqlc.arg(discount_amount)::bigint, sqlc.arg(tax_amount)::bigint, sqlc.arg(tax_inclusive_amount)::bigint,
    sqlc.narg(ownership)::text, sqlc.narg(claim_key)::text,
    sqlc.narg(billing_interval_hours)::int, sqlc.narg(billing_interval_months)::int, sqlc.narg(access_duration_hours)::int, sqlc.arg(provider_access_default)::boolean, sqlc.narg(subscription_id)::uuid,
    COALESCE(sqlc.narg(subscription_item_id)::uuid, CASE WHEN sqlc.narg(subscription_id)::uuid IS NOT NULL THEN (
        SELECT i.id FROM billing.subscription_items i
        WHERE i.merchant_id = sqlc.arg(merchant_id)::uuid
          AND i.subscription_id = sqlc.narg(subscription_id)::uuid
          AND i.is_primary AND i.removed_at IS NULL
    ) END),
    sqlc.narg(source)::text, true, sqlc.arg(now)::timestamptz);

-- name: ObservedInvoiceCaptured :one
SELECT COALESCE(sum(amount), 0)::bigint FROM billing.payments
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND invoice_id = sqlc.arg(invoice_id)::uuid
  AND reversal_kind IS NULL AND channel = 'rail' AND amount > 0 AND deleted_at IS NULL;

-- name: LinkAcceptedRenewalPaymentInvoice :execrows
UPDATE billing.payments p SET invoice_id = sqlc.arg(invoice_id)::uuid
WHERE p.merchant_id = sqlc.arg(merchant_id)::uuid AND p.id = sqlc.arg(payment_id)::uuid AND p.deleted_at IS NULL
  AND (p.invoice_id IS NULL OR p.invoice_id = sqlc.arg(invoice_id)::uuid)
  AND EXISTS (SELECT 1 FROM billing.invoices o WHERE o.merchant_id = p.merchant_id AND o.id = sqlc.arg(invoice_id)::uuid
    AND o.customer_id = p.customer_id AND o.currency = p.currency AND o.subscription_id = p.subscription_id
    AND o.collection_owner = 'engine');

-- name: PaymentMatchesInvoicePrice :one
SELECT EXISTS (SELECT 1 FROM billing.payments p JOIN billing.invoice_lines l ON l.merchant_id = p.merchant_id AND l.invoice_id = p.invoice_id
 WHERE p.merchant_id = sqlc.arg(merchant_id)::uuid AND p.id = sqlc.arg(payment_id)::uuid AND l.price_id = sqlc.arg(price_id)::uuid AND p.deleted_at IS NULL)::boolean;
