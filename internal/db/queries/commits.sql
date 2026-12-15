-- First-class prepaid and postpaid commits (MARCs) and their installments.

-- name: CreateCommit :one
INSERT INTO billing.commits (
    merchant_id, id, customer_id, kind, status, currency, credit_currency,
    total_amount, credit_amount, grant_on, grant_priority, rollover_cap, rollover_duration_days,
    applicable_product_ids, applicable_meter_keys, applicable_origins,
    collection_method, net_terms_days, starts_at, ends_at, memo,
    idempotency_key, request_digest, created_at, updated_at
) VALUES (
    sqlc.arg(merchant_id)::uuid, sqlc.arg(id)::uuid, sqlc.arg(customer_id)::uuid,
    sqlc.arg(kind)::text, sqlc.arg(status)::text, sqlc.arg(currency)::text, sqlc.narg(credit_currency)::text,
    sqlc.arg(total_amount)::bigint, sqlc.narg(credit_amount)::bigint, sqlc.narg(grant_on)::text,
    sqlc.narg(grant_priority)::smallint, sqlc.narg(rollover_cap)::bigint, sqlc.narg(rollover_duration_days)::int,
    sqlc.narg(applicable_product_ids)::uuid[], sqlc.narg(applicable_meter_keys)::text[], sqlc.narg(applicable_origins)::text[],
    sqlc.arg(collection_method)::text, sqlc.arg(net_terms_days)::int,
    sqlc.arg(starts_at)::timestamptz, sqlc.arg(ends_at)::timestamptz, sqlc.narg(memo)::text,
    sqlc.narg(idempotency_key)::text, sqlc.narg(request_digest)::bytea,
    sqlc.arg(now)::timestamptz, sqlc.arg(now)::timestamptz
)
RETURNING *;

-- name: CreateCommitInstallment :one
INSERT INTO billing.commit_installments (
    merchant_id, id, commit_id, customer_id, sequence,
    period_starts_at, period_ends_at, due_at, invoice_amount, credit_amount,
    grant_expires_at, rollover_cap, rollover_duration_days, status,
    created_at, updated_at
) VALUES (
    sqlc.arg(merchant_id)::uuid, sqlc.arg(id)::uuid, sqlc.arg(commit_id)::uuid, sqlc.arg(customer_id)::uuid,
    sqlc.arg(sequence)::int, sqlc.arg(period_starts_at)::timestamptz, sqlc.arg(period_ends_at)::timestamptz,
    sqlc.arg(due_at)::timestamptz, sqlc.arg(invoice_amount)::bigint, sqlc.narg(credit_amount)::bigint,
    sqlc.narg(grant_expires_at)::timestamptz, sqlc.narg(rollover_cap)::bigint, sqlc.narg(rollover_duration_days)::int,
    sqlc.arg(status)::text, sqlc.arg(now)::timestamptz, sqlc.arg(now)::timestamptz
)
RETURNING *;

-- name: GetCommit :one
SELECT * FROM billing.commits
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid;

-- name: GetCommitForUpdate :one
SELECT * FROM billing.commits
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid
FOR UPDATE;

-- name: GetCommitByIdempotencyKey :one
SELECT * FROM billing.commits
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND idempotency_key = sqlc.arg(idempotency_key)::text;

-- name: ListCommits :many
SELECT * FROM billing.commits
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND (sqlc.narg(customer_id)::uuid IS NULL OR customer_id = sqlc.narg(customer_id)::uuid)
  AND (sqlc.narg(kind)::text IS NULL OR kind = sqlc.narg(kind)::text)
  AND (sqlc.narg(status)::text IS NULL OR status = sqlc.narg(status)::text)
  AND (sqlc.narg(after_at)::timestamptz IS NULL
       OR (created_at, id) < (sqlc.narg(after_at)::timestamptz, sqlc.narg(after_id)::uuid))
ORDER BY created_at DESC, id DESC
LIMIT sqlc.arg(row_limit)::int;

-- name: ListCommitInstallmentsByCommitIDs :many
SELECT * FROM billing.commit_installments
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND commit_id = ANY(sqlc.arg(commit_ids)::uuid[])
ORDER BY commit_id, sequence ASC;

-- name: ListCommitInstallmentsForUpdate :many
SELECT * FROM billing.commit_installments
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND commit_id = sqlc.arg(commit_id)::uuid
ORDER BY sequence ASC
FOR UPDATE;

-- name: GetCommitInstallmentForUpdate :one
SELECT * FROM billing.commit_installments
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND id = sqlc.arg(id)::uuid
FOR UPDATE;

-- name: GetCommitInstallmentByInvoiceIDForUpdate :one
SELECT * FROM billing.commit_installments
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND invoice_id = sqlc.arg(invoice_id)::uuid
FOR UPDATE;

-- name: ListCommitInstallmentsByInvoiceIDForUpdate :many
SELECT * FROM billing.commit_installments
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND invoice_id = sqlc.arg(invoice_id)::uuid
ORDER BY commit_id, sequence ASC
FOR UPDATE;

-- name: GetCommitInstallmentByGrantID :one
SELECT * FROM billing.commit_installments
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND credit_grant_id = sqlc.arg(credit_grant_id)::uuid;

-- name: SetCommitInstallmentRolloverGrant :execrows
UPDATE billing.commit_installments
SET rollover_grant_id = sqlc.arg(rollover_grant_id)::uuid,
    updated_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND id = sqlc.arg(id)::uuid
  AND rollover_grant_id IS NULL;

-- name: UpdateCommitInstallmentProcessed :one
UPDATE billing.commit_installments
SET status = sqlc.arg(status)::text,
    invoice_id = COALESCE(sqlc.narg(invoice_id)::uuid, invoice_id),
    credit_grant_id = COALESCE(sqlc.narg(credit_grant_id)::uuid, credit_grant_id),
    qualified_spend = COALESCE(sqlc.narg(qualified_spend)::bigint, qualified_spend),
    shortfall_amount = COALESCE(sqlc.narg(shortfall_amount)::bigint, shortfall_amount),
    processed_at = COALESCE(processed_at, sqlc.arg(now)::timestamptz),
    updated_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND id = sqlc.arg(id)::uuid
RETURNING *;

-- name: SetCommitInstallmentSettled :one
UPDATE billing.commit_installments
SET status = sqlc.arg(status)::text,
    credit_grant_id = COALESCE(sqlc.narg(credit_grant_id)::uuid, credit_grant_id),
    updated_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND id = sqlc.arg(id)::uuid
RETURNING *;

-- name: CancelScheduledCommitInstallments :execrows
UPDATE billing.commit_installments
SET status = 'canceled',
    updated_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND commit_id = sqlc.arg(commit_id)::uuid
  AND status = 'scheduled';

-- name: UpdateCommitStatus :one
UPDATE billing.commits
SET status = sqlc.arg(status)::text,
    updated_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND id = sqlc.arg(id)::uuid
RETURNING *;

-- name: CancelCommitRow :one
UPDATE billing.commits
SET status = 'canceled',
    canceled_at = sqlc.arg(now)::timestamptz,
    cancel_reason = sqlc.narg(cancel_reason)::text,
    updated_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND id = sqlc.arg(id)::uuid
  AND status IN ('scheduled', 'active')
RETURNING *;

-- name: CreateCommitInvoiceLine :exec
INSERT INTO billing.invoice_lines (
    merchant_id, id, invoice_id, customer_id, "position", description,
    quantity, unit_amount, amount, discount_amount, tax_amount, tax_inclusive_amount,
    credit_grant, source, service_starts_at, service_ends_at, created_at
) VALUES (
    sqlc.arg(merchant_id)::uuid, sqlc.arg(id)::uuid, sqlc.arg(invoice_id)::uuid, sqlc.arg(customer_id)::uuid,
    sqlc.arg(position)::int, sqlc.arg(description)::text,
    1, sqlc.arg(amount)::bigint, sqlc.arg(amount)::bigint, 0, 0, 0,
    sqlc.narg(credit_grant)::jsonb, sqlc.arg(source)::text,
    sqlc.narg(service_starts_at)::timestamptz, sqlc.narg(service_ends_at)::timestamptz, sqlc.arg(now)::timestamptz
);

-- name: SumPostpaidQualifiedSpend :one
-- Evaluates a customer's qualifying usage spend over [period_starts_at, period_ends_at)
-- from finalized non-void usage invoices, optionally restricted to specific
-- meters and/or products, net of credit note lines on those lines, clamped >= 0.
SELECT GREATEST(
    COALESCE(SUM((l.amount - l.discount_amount - l.tax_inclusive_amount) - COALESCE(cn.credited, 0)), 0),
    0
)::bigint AS qualified_spend
FROM billing.invoices i
JOIN billing.invoice_lines l
    ON l.merchant_id = i.merchant_id AND l.invoice_id = i.id
LEFT JOIN billing.prices pr
    ON pr.merchant_id = l.merchant_id AND pr.id = l.price_id
LEFT JOIN LATERAL (
    SELECT COALESCE(SUM(cnl.amount - cnl.tax_inclusive_amount), 0)::bigint AS credited
    FROM billing.credit_note_lines cnl
    WHERE cnl.merchant_id = l.merchant_id AND cnl.invoice_line_id = l.id
) cn ON true
WHERE i.merchant_id = sqlc.arg(merchant_id)::uuid
  AND i.customer_id = sqlc.arg(customer_id)::uuid
  AND i.currency = sqlc.arg(currency)::text
  AND i.origin = 'usage'
  AND i.finalized_at IS NOT NULL
  AND i.status <> 'void'
  AND (l.source LIKE 'metered:%' OR l.source = 'usage_session' OR l.source = 'price_drop')
  AND COALESCE(l.period_starts_at, i.period_starts_at) >= sqlc.arg(period_starts_at)::timestamptz
  AND COALESCE(l.period_starts_at, i.period_starts_at) < sqlc.arg(period_ends_at)::timestamptz
  AND (sqlc.narg(applicable_meter_keys)::text[] IS NULL
       OR (l.source LIKE 'metered:%' AND substring(l.source FROM 9) = ANY(sqlc.narg(applicable_meter_keys)::text[])))
  AND (sqlc.narg(applicable_product_ids)::uuid[] IS NULL
       OR COALESCE(l.product_id, pr.product_id) = ANY(sqlc.narg(applicable_product_ids)::uuid[]));

-- name: CommitInstallmentsDueBy :one
-- CROSS-MERCHANT: an indexed due-work probe for scheduled commit installments.
SELECT EXISTS (
    SELECT 1 FROM billing.commit_installments
    WHERE status = 'scheduled'
      AND due_at <= sqlc.arg(now)::timestamptz
);

-- name: ListDueCommitInstallments :many
-- CROSS-MERCHANT: cursor over scheduled commit installments due by now.
SELECT merchant_id, id, commit_id, customer_id, due_at
FROM billing.commit_installments
WHERE status = 'scheduled'
  AND due_at <= sqlc.arg(now)::timestamptz
  AND (sqlc.narg(after_at)::timestamptz IS NULL
       OR (due_at, merchant_id, id) > (sqlc.narg(after_at)::timestamptz, sqlc.narg(after_merchant_id)::uuid, sqlc.narg(after_id)::uuid))
ORDER BY due_at, merchant_id, id
LIMIT sqlc.arg(row_limit)::int;

-- name: ListDuePostpaidInstallmentsForCustomer :many
-- Locks due scheduled postpaid commit installments for one customer and
-- currency whose period has ended by period_end, for direct consolidation onto
-- the customer's period usage invoice.
SELECT sqlc.embed(ci), sqlc.embed(c)
FROM billing.commit_installments ci
JOIN billing.commits c ON c.merchant_id = ci.merchant_id AND c.id = ci.commit_id
WHERE ci.merchant_id = sqlc.arg(merchant_id)::uuid
  AND ci.customer_id = sqlc.arg(customer_id)::uuid
  AND c.currency = sqlc.arg(currency)::text
  AND c.kind = 'postpaid'
  AND c.status IN ('scheduled', 'active')
  AND ci.status = 'scheduled'
  AND ci.period_ends_at <= sqlc.arg(period_end)::timestamptz
ORDER BY ci.period_ends_at, ci.commit_id, ci.sequence
FOR UPDATE OF ci, c;

-- name: SumPostpaidQualifiedSpendIncludingDraft :one
-- Evaluates a customer's qualifying usage spend over [period_starts_at, period_ends_at)
-- across both finalized non-void usage invoices and the specified draft usage
-- invoice being finalized right now.
SELECT GREATEST(
    COALESCE(SUM((l.amount - l.discount_amount - l.tax_inclusive_amount) - COALESCE(cn.credited, 0)), 0),
    0
)::bigint AS qualified_spend
FROM billing.invoices i
JOIN billing.invoice_lines l
    ON l.merchant_id = i.merchant_id AND l.invoice_id = i.id
LEFT JOIN billing.prices pr
    ON pr.merchant_id = l.merchant_id AND pr.id = l.price_id
LEFT JOIN LATERAL (
    SELECT COALESCE(SUM(cnl.amount - cnl.tax_inclusive_amount), 0)::bigint AS credited
    FROM billing.credit_note_lines cnl
    WHERE cnl.merchant_id = l.merchant_id AND cnl.invoice_line_id = l.id
) cn ON true
WHERE i.merchant_id = sqlc.arg(merchant_id)::uuid
  AND i.customer_id = sqlc.arg(customer_id)::uuid
  AND i.currency = sqlc.arg(currency)::text
  AND i.origin = 'usage'
  AND (i.finalized_at IS NOT NULL OR i.id = sqlc.arg(draft_invoice_id)::uuid)
  AND i.status <> 'void'
  AND (l.source LIKE 'metered:%' OR l.source = 'usage_session' OR l.source = 'price_drop')
  AND COALESCE(l.period_starts_at, i.period_starts_at) >= sqlc.arg(period_starts_at)::timestamptz
  AND COALESCE(l.period_starts_at, i.period_starts_at) < sqlc.arg(period_ends_at)::timestamptz
  AND (sqlc.narg(applicable_meter_keys)::text[] IS NULL
       OR (l.source LIKE 'metered:%' AND substring(l.source FROM 9) = ANY(sqlc.narg(applicable_meter_keys)::text[])))
  AND (sqlc.narg(applicable_product_ids)::uuid[] IS NULL
       OR COALESCE(l.product_id, pr.product_id) = ANY(sqlc.narg(applicable_product_ids)::uuid[]));
