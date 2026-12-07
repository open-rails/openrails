-- Checkout session tax lines, immutable invoice tax lines,
-- external tax commit/reversal write-once pointers, and reversal tax sums.

-- name: CreateCheckoutSessionTaxLine :exec
INSERT INTO billing.checkout_session_tax_lines (
    merchant_id, checkout_session_id, "position", line_position,
    display_name, jurisdiction, tax_type, rate_ppm, inclusive,
    taxable_amount, tax_amount, taxability_reason, provider_ref
) VALUES (
    sqlc.arg(merchant_id)::uuid, sqlc.arg(checkout_session_id)::uuid, sqlc.arg(position)::int,
    sqlc.narg(line_position)::int,
    sqlc.arg(display_name)::text, sqlc.narg(jurisdiction)::text, sqlc.arg(tax_type)::text,
    sqlc.arg(rate_ppm)::int, sqlc.arg(inclusive)::boolean,
    sqlc.arg(taxable_amount)::bigint, sqlc.arg(tax_amount)::bigint,
    sqlc.arg(taxability_reason)::text, sqlc.narg(provider_ref)::text
);

-- name: ListCheckoutSessionTaxLines :many
SELECT * FROM billing.checkout_session_tax_lines
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND checkout_session_id = ANY(sqlc.arg(ids)::uuid[])
ORDER BY checkout_session_id, "position";

-- name: DeleteCheckoutSessionTaxLines :exec
DELETE FROM billing.checkout_session_tax_lines
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND checkout_session_id = sqlc.arg(checkout_session_id)::uuid;

-- name: CopyCheckoutInvoiceTaxLines :exec
INSERT INTO billing.invoice_tax_lines (
    merchant_id, invoice_id, "position", invoice_line_id,
    display_name, jurisdiction, tax_type, rate_ppm, inclusive,
    taxable_amount, tax_amount, taxability_reason, provider_ref, created_at
)
SELECT tl.merchant_id, sqlc.arg(invoice_id)::uuid, tl."position", il.id,
       tl.display_name, tl.jurisdiction, tl.tax_type, tl.rate_ppm, tl.inclusive,
       tl.taxable_amount, tl.tax_amount, tl.taxability_reason, tl.provider_ref, sqlc.arg(now)::timestamptz
FROM billing.checkout_session_tax_lines tl
LEFT JOIN billing.invoice_lines il
       ON il.merchant_id = tl.merchant_id
      AND il.invoice_id = sqlc.arg(invoice_id)::uuid
      AND tl.line_position IS NOT NULL
      AND il."position" = tl.line_position
WHERE tl.merchant_id = sqlc.arg(merchant_id)::uuid
  AND tl.checkout_session_id = sqlc.arg(checkout_session_id)::uuid
ORDER BY tl."position";

-- name: CreateInvoiceTaxLine :exec
INSERT INTO billing.invoice_tax_lines (
    merchant_id, id, invoice_id, "position", invoice_line_id,
    display_name, jurisdiction, tax_type, rate_ppm, inclusive,
    taxable_amount, tax_amount, taxability_reason, provider_ref, created_at
) VALUES (
    sqlc.arg(merchant_id)::uuid, sqlc.arg(id)::uuid, sqlc.arg(invoice_id)::uuid,
    sqlc.arg(position)::int, sqlc.narg(invoice_line_id)::uuid,
    sqlc.arg(display_name)::text, sqlc.narg(jurisdiction)::text, sqlc.arg(tax_type)::text,
    sqlc.arg(rate_ppm)::int, sqlc.arg(inclusive)::boolean,
    sqlc.arg(taxable_amount)::bigint, sqlc.arg(tax_amount)::bigint,
    sqlc.arg(taxability_reason)::text, sqlc.narg(provider_ref)::text, sqlc.arg(now)::timestamptz
);

-- name: ListInvoiceTaxLines :many
SELECT * FROM billing.invoice_tax_lines
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND invoice_id = ANY(sqlc.arg(invoice_ids)::uuid[])
ORDER BY invoice_id, "position";

-- name: SetInvoiceExternalTaxTransactionID :execrows
UPDATE billing.invoices
SET external_tax_transaction_id = sqlc.arg(external_tax_transaction_id)::text,
    updated_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND id = sqlc.arg(id)::uuid
  AND external_tax_transaction_id IS NULL;

-- name: SetInvoiceExternalTaxVoidReversalID :execrows
UPDATE billing.invoices
SET external_tax_void_reversal_id = sqlc.arg(external_tax_void_reversal_id)::text,
    updated_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND id = sqlc.arg(id)::uuid
  AND external_tax_void_reversal_id IS NULL;

-- name: GetSubscriptionLastInvoiceTaxAddress :one
SELECT i.tax_address
FROM billing.invoices i
JOIN billing.invoice_lines l ON l.merchant_id = i.merchant_id AND l.invoice_id = i.id
WHERE i.merchant_id = sqlc.arg(merchant_id)::uuid
  AND l.subscription_id = sqlc.arg(subscription_id)::uuid
  AND i.tax_address IS NOT NULL
ORDER BY i.created_at DESC, i.id DESC
LIMIT 1;

-- name: SetCreditNoteExternalTaxReversalID :execrows
UPDATE billing.credit_notes
SET external_tax_reversal_id = sqlc.arg(external_tax_reversal_id)::text
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND id = sqlc.arg(id)::uuid
  AND external_tax_reversal_id IS NULL;

-- name: SetPaymentExternalTaxReversalID :execrows
UPDATE billing.payments
SET external_tax_reversal_id = sqlc.arg(external_tax_reversal_id)::text
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND id = sqlc.arg(id)::uuid
  AND reversal_kind = 'refund'
  AND external_tax_reversal_id IS NULL;

-- name: IsRefundLinkedToCreditNote :one
SELECT EXISTS (
    SELECT 1 FROM billing.credit_notes
    WHERE merchant_id = sqlc.arg(merchant_id)::uuid
      AND refund_payment_id = sqlc.arg(payment_id)::uuid
)::boolean;

-- name: SumInvoiceTaxReversed :one
-- Total tax already reversed on an invoice across all credit notes (both
-- exclusive tax_amount and inclusive tax_inclusive_amount) and standalone
-- (non-credit-note) pending/succeeded refund payments.
SELECT
    COALESCE((
        SELECT SUM(cn.tax_amount)
        FROM billing.credit_notes cn
        WHERE cn.merchant_id = sqlc.arg(merchant_id)::uuid
          AND cn.invoice_id = sqlc.arg(invoice_id)::uuid
    ), 0)::bigint AS cn_tax_reversed,
    COALESCE((
        SELECT SUM(cn.tax_inclusive_amount)
        FROM billing.credit_notes cn
        WHERE cn.merchant_id = sqlc.arg(merchant_id)::uuid
          AND cn.invoice_id = sqlc.arg(invoice_id)::uuid
    ), 0)::bigint AS cn_tax_inclusive_reversed,
    COALESCE((
        SELECT SUM(COALESCE(p.tax_reversed_amount, 0))
        FROM billing.payments p
        WHERE p.merchant_id = sqlc.arg(merchant_id)::uuid
          AND p.invoice_id = sqlc.arg(invoice_id)::uuid
          AND p.reversal_kind = 'refund'
          AND p.status IN ('pending', 'succeeded')
          AND p.deleted_at IS NULL
          AND NOT EXISTS (
              SELECT 1 FROM billing.credit_notes cn
              WHERE cn.merchant_id = p.merchant_id AND cn.refund_payment_id = p.id
          )
    ), 0)::bigint AS standalone_refund_tax_reversed,
    COALESCE((
        SELECT SUM(-p.amount)
        FROM billing.payments p
        WHERE p.merchant_id = sqlc.arg(merchant_id)::uuid
          AND p.invoice_id = sqlc.arg(invoice_id)::uuid
          AND p.reversal_kind = 'refund'
          AND p.status IN ('pending', 'succeeded')
          AND p.deleted_at IS NULL
          AND NOT EXISTS (
              SELECT 1 FROM billing.credit_notes cn
              WHERE cn.merchant_id = p.merchant_id AND cn.refund_payment_id = p.id
          )
    ), 0)::bigint AS standalone_refund_gross,
    COALESCE((
        SELECT SUM(cn.total)
        FROM billing.credit_notes cn
        WHERE cn.merchant_id = sqlc.arg(merchant_id)::uuid
          AND cn.invoice_id = sqlc.arg(invoice_id)::uuid
    ), 0)::bigint AS cn_gross_reversed;
