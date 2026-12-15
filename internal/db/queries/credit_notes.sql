-- Credit notes: per-merchant gapless document sequences, immutable credit notes,
-- credit note lines, and remaining-creditable / line-credit / refund queries.

-- name: NextDocumentSequenceNumber :one
-- Allocates the next gapless sequence number for (merchant_id, doc_kind) under
-- row lock inside the issuing transaction so rollbacks leave zero gaps.
INSERT INTO billing.merchant_document_sequences AS s (merchant_id, doc_kind, next_number)
VALUES (sqlc.arg(merchant_id)::uuid, sqlc.arg(doc_kind)::text, 2)
ON CONFLICT (merchant_id, doc_kind) DO UPDATE SET next_number = s.next_number + 1
RETURNING (s.next_number - 1)::bigint AS sequence_number;

-- name: CreateCreditNote :one
INSERT INTO billing.credit_notes (
    merchant_id, id, invoice_id, invoice_number, customer_id,
    sequence_number, number, currency,
    subtotal, tax_amount, tax_inclusive_amount, total,
    refund_amount, credit_amount, applied_to_invoice_amount, out_of_band_amount,
    refund_payment_id, refund_action_id, credit_grant_id,
    reason, memo, idempotency_key, request_digest, issued_at, created_at
) VALUES (
    sqlc.arg(merchant_id)::uuid, sqlc.arg(id)::uuid, sqlc.arg(invoice_id)::uuid, sqlc.arg(invoice_number)::bigint, sqlc.arg(customer_id)::uuid,
    sqlc.arg(sequence_number)::bigint, sqlc.arg(number)::text, sqlc.arg(currency)::text,
    sqlc.arg(subtotal)::bigint, sqlc.arg(tax_amount)::bigint, sqlc.arg(tax_inclusive_amount)::bigint, sqlc.arg(total)::bigint,
    sqlc.arg(refund_amount)::bigint, sqlc.arg(credit_amount)::bigint, sqlc.arg(applied_to_invoice_amount)::bigint, sqlc.arg(out_of_band_amount)::bigint,
    sqlc.narg(refund_payment_id)::uuid, sqlc.narg(refund_action_id)::uuid, sqlc.narg(credit_grant_id)::uuid,
    sqlc.arg(reason)::text, sqlc.narg(memo)::text, sqlc.arg(idempotency_key)::text, sqlc.arg(request_digest)::bytea,
    sqlc.arg(issued_at)::timestamptz, sqlc.arg(now)::timestamptz
)
RETURNING *;

-- name: CreateCreditNoteLine :one
INSERT INTO billing.credit_note_lines (
    merchant_id, id, credit_note_id, "position", type, invoice_line_id,
    description, quantity, unit_amount, amount, tax_amount, tax_inclusive_amount, created_at
) VALUES (
    sqlc.arg(merchant_id)::uuid, sqlc.arg(id)::uuid, sqlc.arg(credit_note_id)::uuid, sqlc.arg(position)::int, sqlc.arg(type)::text, sqlc.narg(invoice_line_id)::uuid,
    sqlc.arg(description)::text, sqlc.narg(quantity)::int, sqlc.arg(unit_amount)::bigint, sqlc.arg(amount)::bigint, sqlc.arg(tax_amount)::bigint, sqlc.arg(tax_inclusive_amount)::bigint, sqlc.arg(now)::timestamptz
)
RETURNING *;

-- name: GetCreditNote :one
SELECT * FROM billing.credit_notes
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid;

-- name: GetCreditNoteByIdempotencyKey :one
SELECT * FROM billing.credit_notes
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND idempotency_key = sqlc.arg(idempotency_key)::text;

-- name: ListCreditNotesPage :many
SELECT * FROM billing.credit_notes
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND (sqlc.narg(invoice_id)::uuid IS NULL OR invoice_id = sqlc.narg(invoice_id)::uuid)
  AND (sqlc.narg(customer_id)::uuid IS NULL OR customer_id = sqlc.narg(customer_id)::uuid)
  AND (sqlc.narg(after_created_at)::timestamptz IS NULL
       OR (created_at, id) < (sqlc.narg(after_created_at)::timestamptz, sqlc.narg(after_id)::uuid))
ORDER BY created_at DESC, id DESC
LIMIT sqlc.arg(row_limit)::int;

-- name: ListCreditNoteLines :many
SELECT * FROM billing.credit_note_lines
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND credit_note_id = ANY(sqlc.arg(credit_note_ids)::uuid[])
ORDER BY credit_note_id, "position";

-- name: SumCreditNotesByInvoice :one
SELECT COALESCE(SUM(total), 0)::bigint AS total_credited
FROM billing.credit_notes
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND invoice_id = sqlc.arg(invoice_id)::uuid;

-- name: SumStandaloneRefundsByInvoice :one
-- Non-credit-note pending/succeeded refunds against the invoice, so credit note
-- ceilings never double-count refunds issued by earlier credit notes.
SELECT COALESCE(SUM(-p.amount), 0)::bigint AS total_refunded
FROM billing.payments p
WHERE p.merchant_id = sqlc.arg(merchant_id)::uuid
  AND p.invoice_id = sqlc.arg(invoice_id)::uuid
  AND p.reversal_kind = 'refund'
  AND p.status IN ('pending', 'succeeded')
  AND p.deleted_at IS NULL
  AND NOT EXISTS (
      SELECT 1 FROM billing.credit_notes cn
      WHERE cn.merchant_id = p.merchant_id AND cn.refund_payment_id = p.id
  );

-- name: SumCreditNoteLinesByInvoice :many
SELECT l.invoice_line_id::uuid AS invoice_line_id,
       COALESCE(SUM(l.amount), 0)::bigint AS credited_amount,
       COALESCE(SUM(l.tax_amount), 0)::bigint AS credited_tax_amount,
       COALESCE(SUM(l.tax_inclusive_amount), 0)::bigint AS credited_tax_inclusive_amount
FROM billing.credit_note_lines l
JOIN billing.credit_notes cn ON cn.merchant_id = l.merchant_id AND cn.id = l.credit_note_id
WHERE cn.merchant_id = sqlc.arg(merchant_id)::uuid
  AND cn.invoice_id = sqlc.arg(invoice_id)::uuid
  AND l.invoice_line_id IS NOT NULL
GROUP BY l.invoice_line_id;

-- name: SumFailedPrepaidCreditNoteRefunds :one
-- An unwind's wallet return stays booked while staff retry its failed cash leg.
SELECT COALESCE(SUM(cn.refund_amount), 0)::bigint AS failed_amount
FROM billing.credit_notes cn
JOIN billing.payments p ON p.merchant_id = cn.merchant_id AND p.id = cn.refund_payment_id
WHERE cn.merchant_id = sqlc.arg(merchant_id)::uuid AND cn.invoice_id = sqlc.arg(invoice_id)::uuid
  AND p.refunded_payment_id = sqlc.arg(payment_id)::uuid AND p.status = 'failed' AND EXISTS (
    SELECT 1 FROM billing.credit_transactions ct
    WHERE ct.merchant_id = cn.merchant_id AND ct.invoice_id = cn.invoice_id AND ct.grant_id = cn.credit_grant_id
      AND ct.type = 'deposit' AND ct.operation = 'credit_release' AND ct.source = 'prepaid_credit_return'
  );

-- name: ListInvoiceRefundablePayments :many
-- Positive rail charges with the principal unavailable for refund, including
-- unbooked claims. The invoice's own payment sorts first.
SELECT p.id, p.amount, p.currency, p.rail, p.psp_id,
       LEAST(p.amount, GREATEST(COALESCE((
           SELECT SUM(-r.amount)
           FROM billing.payments r
           WHERE r.merchant_id = p.merchant_id
             AND r.refunded_payment_id = p.id
             AND (r.status = 'succeeded' OR (r.reversal_kind = 'refund' AND r.status = 'pending'))
             AND r.deleted_at IS NULL
       ), 0) + COALESCE((
           SELECT SUM(COALESCE(d.amount, p.amount))
           FROM billing.disputes d
           WHERE d.merchant_id = p.merchant_id AND d.payment_id = p.id
             AND d.kind <> 'fraud_warning' AND d.reversal_payment_id IS NULL
             AND d.status IN ('open', 'lost', 'unreported')
       ), 0), 0))::bigint AS refunded_amount
FROM billing.payments p
JOIN billing.invoices i ON i.merchant_id = p.merchant_id AND i.id = p.invoice_id
WHERE p.merchant_id = sqlc.arg(merchant_id)::uuid
  AND p.invoice_id = sqlc.arg(invoice_id)::uuid
  AND p.reversal_kind IS NULL
  AND p.channel = 'rail'
  AND p.amount > 0
  AND p.deleted_at IS NULL
ORDER BY COALESCE(p.id = i.payment_id, false) DESC, p.occurred_at, p.id;

-- name: ListCreditNoteRefundStatuses :many
SELECT id, status FROM billing.payments
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND id = ANY(sqlc.arg(ids)::uuid[]);

-- name: HasInvoiceCreditNotes :one
SELECT EXISTS (
    SELECT 1 FROM billing.credit_notes
    WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND invoice_id = sqlc.arg(invoice_id)::uuid
)::boolean;
