-- Usage invoices (invoices.origin = 'usage'): a period's usage and running
-- charges, one invoice per customer, currency and period. A draft fills as
-- postings take usage and is issued at its period's end (or early: a
-- threshold, a chargeback, an agreement's end, a close); the balance
-- movements of each posting name it.

-- name: GetUsageInvoiceOfWindow :one
-- The usage invoice a close of the window [window_starts_at, period_ends_at)
-- issued: it ends with the window and starts no later.
SELECT * FROM billing.invoices
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = sqlc.arg(customer_id)::uuid AND origin = 'usage'
  AND currency = sqlc.arg(currency)::text AND status <> 'draft'
  AND period_ends_at = sqlc.arg(period_ends_at)::timestamptz AND period_starts_at <= sqlc.arg(window_starts_at)::timestamptz
ORDER BY period_starts_at DESC
LIMIT 1;

-- name: LockUsageDraft :one
-- The customer's draft usage invoice in the currency, locked.
SELECT * FROM billing.invoices
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = sqlc.arg(customer_id)::uuid AND currency = sqlc.arg(currency)::text
  AND origin = 'usage' AND status = 'draft' AND reopens_payment_id IS NULL
FOR UPDATE;

-- name: LatestIssuedUsageInvoiceEnd :one
-- Where the customer's issued usage invoices in the currency end: the next
-- draft starts no earlier, and owed is never dated before it. No row with
-- none issued.
SELECT period_ends_at::timestamptz AS period_end FROM billing.invoices
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = sqlc.arg(customer_id)::uuid AND currency = sqlc.arg(currency)::text
  AND origin = 'usage' AND status <> 'draft' AND reopens_payment_id IS NULL
ORDER BY period_ends_at DESC
LIMIT 1;

-- name: CreateUsageDraft :exec
-- A period's usage invoice, a draft until it is issued: nothing due, nothing
-- collected. due_at is its period's end until then. A chargeback's reopened
-- debt is one of its own (reopens_payment_id), issued at once.
INSERT INTO billing.invoices (
    merchant_id, id, customer_id, origin, status, payment_status, currency, subtotal, discount_amount, total, amount_paid,
    period_starts_at, period_ends_at, due_at, collection_method, tax, billing_contacts,
    dunning_declines, dunning_transient_declines, reopens_payment_id, created_at, updated_at
) VALUES (
    sqlc.arg(merchant_id)::uuid, sqlc.arg(id)::uuid, sqlc.arg(customer_id)::uuid, 'usage', 'draft', 'requires_payment_method',
    sqlc.arg(currency)::text, 0, 0, 0, 0, sqlc.arg(period_starts_at)::timestamptz, sqlc.arg(period_ends_at)::timestamptz,
    sqlc.arg(period_ends_at)::timestamptz, sqlc.arg(collection_method)::text, '{}'::jsonb, '[]'::jsonb,
    0, 0, sqlc.narg(reopens_payment_id)::uuid, sqlc.arg(now)::timestamptz, sqlc.arg(now)::timestamptz
);

-- name: AddUsageMeteredLine :exec
-- What a posting took of one meter cell under one price version or customer
-- price override in a pricing period, and what credit paid of it (gave back of
-- a fall), added to the draft's line for it.
WITH line AS (
  INSERT INTO billing.invoice_lines AS l (merchant_id, id, invoice_id, customer_id, "position", description, unit_amount, amount, source,
      price_id, customer_price_override_id, cell, period_starts_at, period_ends_at, metered_quantity, credit, created_at)
  VALUES (sqlc.arg(merchant_id)::uuid, sqlc.arg(id)::uuid, sqlc.arg(invoice_id)::uuid, sqlc.arg(customer_id)::uuid,
      (SELECT COALESCE(max(x."position") + 1, 0) FROM billing.invoice_lines x WHERE x.merchant_id = sqlc.arg(merchant_id)::uuid AND x.invoice_id = sqlc.arg(invoice_id)::uuid),
      sqlc.arg(source)::text, sqlc.arg(amount)::bigint, sqlc.arg(amount)::bigint, sqlc.arg(source)::text,
      sqlc.narg(price_id)::uuid, sqlc.narg(customer_price_override_id)::uuid, sqlc.narg(cell)::text, sqlc.arg(period_starts_at)::timestamptz, sqlc.arg(period_ends_at)::timestamptz,
      sqlc.arg(quantity)::bigint, sqlc.arg(credit)::bigint, sqlc.arg(now)::timestamptz)
  ON CONFLICT (merchant_id, invoice_id, period_starts_at, price_id, customer_price_override_id, cell) WHERE metered_quantity IS NOT NULL DO UPDATE SET
      unit_amount = l.amount + EXCLUDED.amount, amount = l.amount + EXCLUDED.amount,
      metered_quantity = l.metered_quantity + EXCLUDED.metered_quantity, credit = l.credit + EXCLUDED.credit
  RETURNING l.id
)
INSERT INTO billing.usage_line_postings (merchant_id, line_id, amount, posted_at)
SELECT sqlc.arg(merchant_id)::uuid, line.id, sqlc.arg(amount)::bigint, sqlc.arg(now)::timestamptz FROM line;

-- name: AddUsageChargeLine :exec
-- What a posting took of one running charge, and what credit paid of it,
-- added to the draft's line for it (described by the charge's reference),
-- which then runs through ends_at.
WITH line AS (
  INSERT INTO billing.invoice_lines AS l (merchant_id, id, invoice_id, customer_id, "position", description, unit_amount, amount, source,
      usage_session_id, period_starts_at, period_ends_at, credit, created_at)
  VALUES (sqlc.arg(merchant_id)::uuid, sqlc.arg(id)::uuid, sqlc.arg(invoice_id)::uuid, sqlc.arg(customer_id)::uuid,
      (SELECT COALESCE(max(x."position") + 1, 0) FROM billing.invoice_lines x WHERE x.merchant_id = sqlc.arg(merchant_id)::uuid AND x.invoice_id = sqlc.arg(invoice_id)::uuid),
      sqlc.arg(description)::text, sqlc.arg(amount)::bigint, sqlc.arg(amount)::bigint, 'usage_session',
      sqlc.arg(usage_session_id)::uuid, sqlc.arg(starts_at)::timestamptz, sqlc.arg(ends_at)::timestamptz, sqlc.arg(credit)::bigint, sqlc.arg(now)::timestamptz)
  ON CONFLICT (merchant_id, invoice_id, usage_session_id) WHERE usage_session_id IS NOT NULL DO UPDATE SET
      unit_amount = l.amount + EXCLUDED.amount, amount = l.amount + EXCLUDED.amount, credit = l.credit + EXCLUDED.credit,
      period_ends_at = GREATEST(l.period_ends_at, EXCLUDED.period_ends_at)
  RETURNING l.id
)
INSERT INTO billing.usage_line_postings (merchant_id, line_id, amount, posted_at)
SELECT sqlc.arg(merchant_id)::uuid, line.id, sqlc.arg(amount)::bigint, sqlc.arg(now)::timestamptz FROM line;

-- name: AddUsageChargebackLine :exec
-- Owed a chargeback reopened, added to the draft's chargeback line.
WITH line AS (
  INSERT INTO billing.invoice_lines AS l (merchant_id, id, invoice_id, customer_id, "position", description, unit_amount, amount, source, created_at)
  VALUES (sqlc.arg(merchant_id)::uuid, sqlc.arg(id)::uuid, sqlc.arg(invoice_id)::uuid, sqlc.arg(customer_id)::uuid,
      (SELECT COALESCE(max(x."position") + 1, 0) FROM billing.invoice_lines x WHERE x.merchant_id = sqlc.arg(merchant_id)::uuid AND x.invoice_id = sqlc.arg(invoice_id)::uuid),
      'chargeback', sqlc.arg(amount)::bigint, sqlc.arg(amount)::bigint, 'chargeback', sqlc.arg(now)::timestamptz)
  ON CONFLICT (merchant_id, invoice_id) WHERE source = 'chargeback' DO UPDATE SET
      unit_amount = l.amount + EXCLUDED.amount, amount = l.amount + EXCLUDED.amount
  RETURNING l.id
)
INSERT INTO billing.usage_line_postings (merchant_id, line_id, amount, posted_at)
SELECT sqlc.arg(merchant_id)::uuid, line.id, sqlc.arg(amount)::bigint, sqlc.arg(now)::timestamptz FROM line;

-- name: AddUsagePriceDropLine :exec
-- A price fall's line: positive on the draft it moves off, negative on each
-- issued invoice it comes off.
WITH line AS (
  INSERT INTO billing.invoice_lines AS l (merchant_id, id, invoice_id, customer_id, "position", description, unit_amount, amount, source, created_at)
  VALUES (sqlc.arg(merchant_id)::uuid, sqlc.arg(id)::uuid, sqlc.arg(invoice_id)::uuid, sqlc.arg(customer_id)::uuid,
      (SELECT COALESCE(max(x."position") + 1, 0) FROM billing.invoice_lines x WHERE x.merchant_id = sqlc.arg(merchant_id)::uuid AND x.invoice_id = sqlc.arg(invoice_id)::uuid),
      sqlc.arg(description)::text, sqlc.arg(amount)::bigint, sqlc.arg(amount)::bigint, sqlc.arg(source)::text, sqlc.arg(now)::timestamptz)
  RETURNING l.id
)
INSERT INTO billing.usage_line_postings (merchant_id, line_id, amount, posted_at)
SELECT sqlc.arg(merchant_id)::uuid, line.id, sqlc.arg(amount)::bigint, sqlc.arg(now)::timestamptz FROM line;

-- name: AddUsageDraftAmounts :one
-- A posting's change to the draft: its total moves by what the posting took
-- net, and what it still has due by the owed the posting accrued less what
-- a fall took back. Tax its lines carry is part of the total, not of the
-- subtotal.
UPDATE billing.invoices
SET subtotal = subtotal + sqlc.arg(total)::bigint - sqlc.arg(tax_amount)::bigint,
    tax_amount = tax_amount + sqlc.arg(tax_amount)::bigint,
    tax_inclusive_amount = tax_inclusive_amount + sqlc.arg(tax_inclusive_amount)::bigint,
    total = total + sqlc.arg(total)::bigint,
    amount_paid = amount_paid + sqlc.arg(total)::bigint - sqlc.arg(due)::bigint,
    updated_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid AND origin = 'usage' AND status = 'draft'
RETURNING *;

-- name: ExtendUsageDraft :exec
-- Move the draft's end on an anchor change or when it carries forward.
UPDATE billing.invoices
SET period_ends_at = sqlc.arg(period_ends_at)::timestamptz, due_at = sqlc.arg(period_ends_at)::timestamptz, updated_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid AND origin = 'usage' AND status = 'draft';

-- name: MoveUsageDraftServiceEnd :exec
-- Move metered lines of the rescheduled period. Running charges keep their
-- own service dates and late usage keeps its original period.
WITH lines AS (
    UPDATE billing.invoice_lines
    SET period_ends_at = sqlc.arg(new_end)::timestamptz
    WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND invoice_id = sqlc.arg(invoice_id)::uuid
      AND metered_quantity IS NOT NULL AND period_ends_at = sqlc.arg(old_end)::timestamptz
)
UPDATE billing.usage_totals
SET period_ends_at = sqlc.arg(new_end)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = sqlc.arg(customer_id)::uuid
  AND currency = sqlc.arg(currency)::text AND period_ends_at = sqlc.arg(old_end)::timestamptz;

-- name: IssueUsageInvoice :one
-- Issues a draft at the end of its period (period_ends_at): numbered and open
-- with what it has due, first charged at its due date when collected
-- automatically; or numbered and paid when the balance paid it all.
UPDATE billing.invoices
SET status = CASE WHEN sqlc.arg(paid)::boolean THEN 'paid' ELSE 'open' END,
    payment_status = CASE WHEN sqlc.arg(paid)::boolean THEN 'succeeded' ELSE 'requires_payment_method' END,
    number = sqlc.arg(number)::bigint,
    finalized_at = sqlc.arg(now)::timestamptz,
    completed_at = CASE WHEN sqlc.arg(paid)::boolean THEN sqlc.arg(now)::timestamptz ELSE NULL END,
    period_ends_at = sqlc.arg(period_ends_at)::timestamptz, due_at = sqlc.arg(due_at)::timestamptz,
    collection_method = sqlc.arg(collection_method)::text, po_number = sqlc.narg(po_number)::text, memo = sqlc.narg(memo)::text,
    tax = sqlc.arg(tax)::jsonb, billing_contacts = sqlc.arg(billing_contacts)::jsonb,
    next_collection_attempt_at = CASE WHEN NOT sqlc.arg(paid)::boolean AND sqlc.arg(collection_method)::text = 'charge_automatically'
        THEN sqlc.arg(due_at)::timestamptz END,
    updated_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid AND origin = 'usage' AND status = 'draft'
RETURNING *;

-- name: ListDueUsageCollections :many
-- CROSS-MERCHANT: open usage and merchant invoices collected automatically
-- whose next charge is due, in due order, excluding invoices that already have
-- a live or operator-discarded scheduled collection action. An idle pass reads
-- no row.
SELECT merchant_id, id, customer_id, origin, next_collection_attempt_at::timestamptz AS next_collection_attempt_at
FROM billing.invoices
WHERE origin IN ('usage', 'merchant') AND collection_owner = 'engine' AND status = 'open' AND payment_status NOT IN ('processing', 'requires_action') AND collection_method = 'charge_automatically'
  AND next_collection_attempt_at <= sqlc.arg(now)::timestamptz
  AND (sqlc.narg(merchant_id)::uuid IS NULL OR merchant_id = sqlc.narg(merchant_id)::uuid)
  AND NOT EXISTS (
      SELECT 1 FROM billing.actions a
      WHERE a.merchant_id = invoices.merchant_id
        AND a.invoice_id = invoices.id
        AND a.intent_type = 'invoice_collection'
        AND a.origin = 'system'
        AND a.status IN ('pending', 'in_flight', 'unknown_needs_verify', 'failed_retryable', 'discarded')
  )
  AND (sqlc.narg(after_at)::timestamptz IS NULL
       OR (next_collection_attempt_at, merchant_id, id) > (sqlc.narg(after_at)::timestamptz, sqlc.narg(after_merchant_id)::uuid, sqlc.narg(after_id)::uuid))
ORDER BY next_collection_attempt_at, merchant_id, id
LIMIT sqlc.arg(row_limit)::int;

-- name: ParkUsageCollection :execrows
-- The customer has no card that can pay the usage or merchant invoice:
-- charging waits until it designates one.
UPDATE billing.invoices SET next_collection_attempt_at = NULL, dunning_wait = 'payment_method', dunning_retry_reason = NULL, dunning_scheduled_window = NULL, updated_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid AND origin IN ('usage', 'merchant') AND status = 'open' AND payment_status <> 'processing';

-- name: LockUsageInvoice :one
SELECT * FROM billing.invoices
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = sqlc.arg(customer_id)::uuid AND id = sqlc.arg(id)::uuid AND origin = 'usage'
FOR UPDATE;

-- name: LockCollectedInvoice :one
-- A usage or merchant invoice, locked for its scheduled collection.
SELECT * FROM billing.invoices
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = sqlc.arg(customer_id)::uuid AND id = sqlc.arg(id)::uuid AND origin IN ('usage', 'merchant')
FOR UPDATE;

-- name: StartUsageCollection :execrows
-- Points the usage or merchant invoice at its one live direct collection
-- action. Collecting an uncollectible invoice reopens it.
UPDATE billing.invoices
SET status = 'open', payment_status = 'processing', collection_id = NULL, collection_action_id = sqlc.arg(operation_id)::uuid,
    payment_method_id = sqlc.arg(payment_method_id)::uuid, psp_id = sqlc.arg(psp_id)::uuid,
    next_collection_attempt_at = NULL, dunning_wait = NULL, dunning_retry_reason = NULL, dunning_scheduled_window = NULL, uncollectible_at = NULL, updated_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid AND origin IN ('usage', 'merchant')
  AND status IN ('open', 'uncollectible') AND payment_status <> 'processing' AND COALESCE(amount_paid, 0) + credited_amount < total
  AND NOT EXISTS (
      SELECT 1 FROM billing.payment_collections pc
      WHERE pc.merchant_id = billing.invoices.merchant_id
        AND pc.invoice_id = billing.invoices.id
        AND pc.status = 'requires_action'
  );

-- name: EndUsageCollection :execrows
-- A collection that moved no money, settled, or was not executed: the invoice
-- takes payment again, its next scheduled try at next_attempt_at (NULL: none
-- scheduled).
UPDATE billing.invoices
SET status = 'open', payment_status = 'requires_payment_method',
    next_collection_attempt_at = sqlc.narg(next_attempt_at)::timestamptz,
    dunning_retry_reason = NULL, dunning_scheduled_window = NULL, updated_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid AND origin IN ('usage', 'merchant')
  AND status = 'open' AND payment_status IN ('processing', 'requires_action') AND collection_action_id = sqlc.arg(operation_id)::uuid;

-- name: RecordUsageCollectionFailure :execrows
-- A declined collection with the dunning case it leaves (collection.Decline):
-- terminal, a wait for a card (no next attempt), or a next attempt. A
-- terminal usage invoice is uncollectible; a merchant invoice stays open,
-- charged no more, for the customer to pay. Being overdue is a reading of the
-- clock, the delinquency axis; only a terminal outcome closes collection.
UPDATE billing.invoices
SET status = CASE WHEN sqlc.arg(terminal)::boolean AND origin = 'usage' THEN 'uncollectible' ELSE 'open' END,
    payment_status = 'requires_payment_method',
    dunning_declines = sqlc.arg(declines)::int,
    dunning_transient_declines = sqlc.arg(transient_declines)::int,
    dunning_declined_at = sqlc.narg(declined_at)::timestamptz,
    dunning_advised_at = sqlc.narg(advised_at)::timestamptz,
    dunning_wait = sqlc.narg(wait)::text,
    dunning_retry_reason = sqlc.narg(retry_reason)::text,
    dunning_scheduled_window = sqlc.narg(scheduled_window)::text,
    next_collection_attempt_at = sqlc.narg(next_attempt_at)::timestamptz,
    last_payment_error = sqlc.arg(last_payment_error)::jsonb,
    uncollectible_at = CASE WHEN sqlc.arg(terminal)::boolean AND origin = 'usage' THEN sqlc.arg(now)::timestamptz END,
    updated_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid AND origin IN ('usage', 'merchant')
  AND status = 'open' AND payment_status IN ('processing', 'requires_action') AND collection_action_id = sqlc.arg(operation_id)::uuid;

-- name: StopUsageCollection :execrows
-- The collection card carries no customer agreement for a merchant-initiated
-- charge: charging waits for a card the customer agrees to, as a fix-your-card
-- decline waits. No decline is charged.
UPDATE billing.invoices
SET dunning_wait = 'payment_method',
    next_collection_attempt_at = NULL,
    dunning_retry_reason = NULL,
    dunning_scheduled_window = NULL,
    last_payment_error = sqlc.arg(last_payment_error)::jsonb,
    updated_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid AND origin IN ('usage', 'merchant') AND status = 'open' AND payment_status <> 'processing';

-- name: ResumeStoppedUsageCollection :execrows
-- A customer designating a collection card did what a stopped or parked
-- collection waited for: its usage and merchant invoices charged
-- automatically, in every currency, are due again at once. Uncollectible ones
-- need the merchant, and live collections belong to their verifier.
UPDATE billing.invoices
SET next_collection_attempt_at = GREATEST(sqlc.arg(now)::timestamptz, due_at),
    dunning_wait = NULL,
    dunning_retry_reason = NULL,
    dunning_scheduled_window = NULL,
    updated_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = sqlc.arg(customer_id)::uuid
  AND origin IN ('usage', 'merchant') AND collection_owner = 'engine' AND status = 'open' AND payment_status <> 'processing'
  AND COALESCE(amount_paid, 0) + credited_amount < total AND collection_method = 'charge_automatically'
  AND dunning_wait = 'payment_method';

-- name: FollowUsageCollectionMethod :execrows
-- The customer's invoice profile changed how its usage invoices are
-- collected: the open ones follow from their next step, their content as
-- issued. Charged automatically, one is due at its due date, now or what
-- network advice allows, whichever is latest; sent, nothing is charged and its
-- schedule stops, the counts kept as evidence. Uncollectible ones need the
-- merchant, and live collections belong to their verifier; one in a currency
-- the merchant's usage terms do not cover is never charged, so stays sent.
UPDATE billing.invoices
SET collection_method = sqlc.arg(collection_method)::text,
    next_collection_attempt_at = CASE WHEN sqlc.arg(collection_method)::text = 'charge_automatically'
        THEN GREATEST(sqlc.arg(now)::timestamptz, due_at, dunning_advised_at) END,
    dunning_wait = NULL, dunning_ends_at = NULL, dunning_retry_reason = NULL, dunning_scheduled_window = NULL,
    updated_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = sqlc.arg(customer_id)::uuid
  AND origin = 'usage' AND collection_owner = 'engine' AND status = 'open' AND payment_status <> 'processing'
  AND amount_paid + credited_amount < total AND collection_method <> sqlc.arg(collection_method)::text
  AND currency = ANY(sqlc.arg(currencies)::text[]);

-- name: ListOpenUsageInvoices :many
-- The customer's open usage invoices in every currency, oldest first in
-- each: at most a few, each a closed billing window.
SELECT * FROM billing.invoices
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = sqlc.arg(customer_id)::uuid
  AND origin = 'usage' AND status = 'open' AND payment_status <> 'processing' AND amount_paid + credited_amount < total
ORDER BY currency, created_at, id
LIMIT sqlc.arg(row_limit)::int;

-- name: PayUsageInvoice :one
-- Applies a payment, remittance or balance repayment to a usage invoice (a
-- draft's owed only by repayment). A live collection keeps its claim: only
-- its own settlement pays the invoice then.
UPDATE billing.invoices
SET amount_paid = amount_paid + sqlc.arg(amount)::bigint,
    next_collection_attempt_at = CASE WHEN amount_paid + credited_amount + sqlc.arg(amount)::bigint = total THEN NULL ELSE next_collection_attempt_at END,
    dunning_wait = CASE WHEN amount_paid + credited_amount + sqlc.arg(amount)::bigint = total THEN NULL ELSE dunning_wait END,
    dunning_retry_reason = CASE WHEN amount_paid + credited_amount + sqlc.arg(amount)::bigint = total THEN NULL ELSE dunning_retry_reason END,
    dunning_scheduled_window = CASE WHEN amount_paid + credited_amount + sqlc.arg(amount)::bigint = total THEN NULL ELSE dunning_scheduled_window END,
    last_payment_error = CASE WHEN amount_paid + credited_amount + sqlc.arg(amount)::bigint = total THEN NULL ELSE last_payment_error END,
    updated_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid AND origin = 'usage'
  AND status IN ('draft', 'open', 'uncollectible')
  AND (payment_status NOT IN ('processing', 'requires_action')
       OR collection_id = sqlc.narg(operation_id)::uuid
       OR collection_action_id = sqlc.narg(operation_id)::uuid)
  AND amount_paid + credited_amount + sqlc.arg(amount)::bigint <= total
RETURNING *;

-- name: WriteDownChargebackLine :execrows
-- What a won dispute took off a reopened debt, off its chargeback line, as
-- one dated posting: an update, so the line never reads below zero.
WITH line AS (
  UPDATE billing.invoice_lines
  SET unit_amount = amount - sqlc.arg(amount)::bigint, amount = amount - sqlc.arg(amount)::bigint
  WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND invoice_id = sqlc.arg(invoice_id)::uuid AND source = 'chargeback'
  RETURNING id
)
INSERT INTO billing.usage_line_postings (merchant_id, line_id, amount, posted_at, adjustment_payment_id, adjustment_principal)
SELECT sqlc.arg(merchant_id)::uuid, line.id, -sqlc.arg(amount)::bigint, sqlc.arg(now)::timestamptz,
       sqlc.arg(adjustment_payment_id)::uuid, sqlc.arg(adjustment_principal)::bigint
FROM line;

-- name: WriteDownReopenedInvoice :one
-- What a won dispute recovered off a chargeback's reopened debt still due:
-- its total falls with what it has due; nothing due ends its collection.
UPDATE billing.invoices
SET subtotal = subtotal - sqlc.arg(amount)::bigint,
    total = total - sqlc.arg(amount)::bigint,
    next_collection_attempt_at = CASE WHEN amount_paid + credited_amount = total - sqlc.arg(amount)::bigint THEN NULL ELSE next_collection_attempt_at END,
    dunning_wait = CASE WHEN amount_paid + credited_amount = total - sqlc.arg(amount)::bigint THEN NULL ELSE dunning_wait END,
    updated_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid AND origin = 'usage' AND reopens_payment_id IS NOT NULL
  AND status IN ('open', 'uncollectible') AND payment_status NOT IN ('processing', 'requires_action')
  AND sqlc.arg(amount)::bigint > 0 AND amount_paid + credited_amount <= total - sqlc.arg(amount)::bigint
RETURNING *;

-- name: CompleteUsageInvoice :execrows
-- A usage invoice paid in full, preserving the number assigned at issue.
-- payment_id is the payment that completed it, NULL when a funded balance or
-- credit note did.
UPDATE billing.invoices
SET status = 'paid', payment_status = 'succeeded',
    payment_id = COALESCE(sqlc.narg(payment_id)::uuid, payment_id), completed_at = sqlc.arg(now)::timestamptz,
    uncollectible_at = NULL, updated_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid AND origin = 'usage'
  AND status IN ('open', 'uncollectible') AND amount_paid + credited_amount = total;

-- name: VoidUsageInvoice :execrows
UPDATE billing.invoices
SET status = 'void', payment_status = 'requires_payment_method', voided_at = sqlc.arg(now)::timestamptz,
    next_collection_attempt_at = NULL, dunning_wait = NULL, dunning_retry_reason = NULL, dunning_scheduled_window = NULL, uncollectible_at = NULL, updated_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid AND origin = 'usage'
  AND status IN ('open', 'uncollectible') AND payment_status NOT IN ('processing', 'requires_action')
  AND credited_amount = 0
  AND NOT EXISTS (
      SELECT 1 FROM billing.credit_notes cn
      WHERE cn.merchant_id = billing.invoices.merchant_id AND cn.invoice_id = billing.invoices.id
  );

-- name: MarkUsageInvoiceUncollectible :execrows
UPDATE billing.invoices
SET status = 'uncollectible', uncollectible_at = sqlc.arg(now)::timestamptz, next_collection_attempt_at = NULL, dunning_wait = NULL,
    dunning_retry_reason = NULL, dunning_scheduled_window = NULL,
    updated_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid AND origin = 'usage'
  AND status = 'open' AND payment_status NOT IN ('processing', 'requires_action') AND amount_paid + credited_amount < total;

-- name: CountInvoiceCollections :one
-- An invoice's collections so far: a scheduled collection's ordinal.
SELECT (
    (SELECT count(*) FROM billing.payment_collections
     WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND invoice_id = sqlc.arg(invoice_id)::uuid)
    +
    (SELECT count(*) FROM billing.actions
     WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND invoice_id = sqlc.arg(invoice_id)::uuid
       AND collection_bound_at IS NOT NULL)
)::bigint;

-- name: InsertInvoicePayment :exec
-- A payment that paid a usage invoice: a settled collection charge, an
-- observed provider payment or a recorded remittance, with what it settled
-- of what was due (receivable_change, negative). What it brought beyond is
-- refunded, or is the rail's rounding.
INSERT INTO billing.payments (
    id, merchant_id, customer_id, invoice_id, channel, rail, psp_id, transaction_id,
    amount, currency, occurred_at, created_at, token_type, receivable_change, receivable_change_at
) VALUES (
    sqlc.arg(id)::uuid, sqlc.arg(merchant_id)::uuid, sqlc.arg(customer_id)::uuid, sqlc.arg(invoice_id)::uuid,
    sqlc.arg(channel)::text, sqlc.narg(rail)::text, sqlc.narg(psp_id)::uuid, sqlc.arg(transaction_id)::text,
    sqlc.arg(amount)::bigint, sqlc.arg(currency)::text, sqlc.arg(paid_at)::timestamptz, sqlc.arg(now)::timestamptz, sqlc.narg(token_type)::text,
    -sqlc.arg(settled)::bigint, sqlc.arg(now)::timestamptz
);

-- name: GetInvoicePayment :one
SELECT * FROM billing.payments
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = sqlc.arg(customer_id)::uuid
  AND invoice_id = sqlc.arg(invoice_id)::uuid AND id = sqlc.arg(id)::uuid;

-- name: ListInvoiceCollectionsForArchive :many
-- Every terminal invoice collection with the payment its payload names, if
-- any: the archive checks each pair before exporting or restoring it.
SELECT sqlc.embed(i), a.id AS payment_id, a.customer_id AS payment_customer_id, a.invoice_id AS payment_invoice_id,
    a.psp_id AS payment_psp_id, a.rail AS payment_rail, a.transaction_id AS payment_transaction_id, a.amount AS payment_amount,
    a.currency AS payment_currency, a.status AS payment_status
FROM billing.actions i
LEFT JOIN billing.payments a ON a.merchant_id = i.merchant_id AND a.id = (i.payload->>'payment_id')::uuid
WHERE i.merchant_id = sqlc.arg(merchant_id)::uuid AND i.intent_type = 'invoice_collection'
  AND (sqlc.narg(after_id)::uuid IS NULL OR i.id > sqlc.narg(after_id)::uuid)
ORDER BY i.id
LIMIT sqlc.arg(page_size)::int;

-- name: GetUsageRecoveryPayment :many
SELECT p.* FROM billing.payments p
JOIN billing.invoices o ON o.merchant_id = p.merchant_id AND o.id = p.invoice_id AND o.origin = 'usage'
WHERE p.merchant_id = sqlc.arg(merchant_id)::uuid AND p.psp_id = sqlc.arg(psp_id)::uuid
  AND p.transaction_id = sqlc.arg(transaction_id)::text AND p.deleted_at IS NULL
LIMIT 2;

-- name: UsageRecoveryHasOtherPayment :one
-- A transaction already allocated to a subscription or purchase cannot also
-- settle a usage invoice, including soft-deleted financial rows.
SELECT EXISTS(SELECT 1 FROM billing.payments p
    WHERE p.merchant_id = sqlc.arg(merchant_id)::uuid AND p.psp_id = sqlc.arg(psp_id)::uuid AND p.transaction_id = sqlc.arg(transaction_id)::text
      AND NOT EXISTS (SELECT 1 FROM billing.invoices o WHERE o.merchant_id = p.merchant_id AND o.id = p.invoice_id AND o.origin = 'usage'))::boolean;

-- name: UsageRecoveryVaultCustomers :many
SELECT DISTINCT customer_id FROM billing.payment_methods
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND psp_id = sqlc.arg(psp_id)::uuid
  AND rail = 'nmi' AND rail_customer_ref = sqlc.arg(vault)::text
LIMIT 2;

-- name: UsageRecoveryAllocationTotal :one
-- The invoice's retained paid amount must be explained by its payments: what
-- each settled of what was due.
SELECT COALESCE(sum(-p.receivable_change), 0)::bigint AS amount,
  COALESCE(bool_and(p.currency = sqlc.arg(currency)::text AND p.receivable_change IS NOT NULL AND p.amount >= -p.receivable_change), true)::boolean AS consistent
FROM billing.payments p
WHERE p.merchant_id = sqlc.arg(merchant_id)::uuid AND p.invoice_id = sqlc.arg(invoice_id)::uuid AND p.reversal_kind IS NULL AND p.deleted_at IS NULL;

-- name: GetPaymentSettledDue :one
-- What a usage invoice payment settled of what was due. No row for another
-- payment.
SELECT (-p.receivable_change)::bigint AS settled
FROM billing.payments p
JOIN billing.invoices i ON i.merchant_id = p.merchant_id AND i.id = p.invoice_id AND i.origin = 'usage'
WHERE p.merchant_id = sqlc.arg(merchant_id)::uuid AND p.id = sqlc.arg(payment_id)::uuid AND p.reversal_kind IS NULL AND p.deleted_at IS NULL
  AND p.receivable_change IS NOT NULL;

-- name: UsageRecoveryAccounts :many
-- A different chosen card does not hide a prior account's paid invoice, even
-- if that card was added after the backup. Inspect every known card account
-- in this deployment's money class; unrelated rails cannot collect it.
SELECT p.id, p.rail FROM billing.psps p
WHERE p.merchant_id = sqlc.arg(merchant_id)::uuid AND p.rail IN ('nmi', 'stripe')
  AND p.live = (SELECT live FROM billing.psps WHERE merchant_id = p.merchant_id AND id = sqlc.arg(routed_psp)::uuid)
ORDER BY p.id;

-- name: LockUsagePaymentReversals :exec
-- Serializes the syncs of one usage invoice payment's reversals.
SELECT id FROM billing.payments
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(payment_id)::uuid
FOR NO KEY UPDATE;

-- name: MarkReversalReceivable :execrows
-- Records once what a usage payment's reversal moved of what is owed: the
-- once-only guard of that move.
UPDATE billing.payments SET receivable_change = sqlc.arg(change)::bigint, receivable_change_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid AND receivable_change IS NULL;

-- name: ListUsagePaymentReversals :many
-- A usage invoice payment's settled reversals, ordered by when the movement
-- was known. A refund reservation only enters that order once it settles.
SELECT * FROM billing.payments
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND refunded_payment_id = sqlc.arg(payment_id)::uuid
  AND reversal_kind IN ('refund', 'chargeback', 'dispute_reversal') AND status = 'succeeded' AND deleted_at IS NULL
ORDER BY GREATEST(created_at, occurred_at), reversal_kind = 'dispute_reversal', id;

-- name: GetReopenedInvoice :one
-- The usage invoice of its own a chargeback's reopened debt was billed on.
SELECT * FROM billing.invoices
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND reopens_payment_id = sqlc.arg(chargeback_id)::uuid
FOR UPDATE;

-- name: ListUsageCashSettlements :many
-- Bounded principal still available on each usage receipt. An original
-- overpayment refund uses unapplied cash. Other refunds reduce what the
-- receipt settled. Outstanding chargebacks can consume the remaining
-- unapplied cash before taking settled principal.
WITH cash AS (
  SELECT p.merchant_id, p.id, p.amount, -p.receivable_change AS settled, p.created_at
  FROM billing.payments p
  JOIN billing.invoices i ON i.merchant_id = p.merchant_id AND i.id = p.invoice_id AND i.origin = 'usage'
  WHERE p.merchant_id = sqlc.arg(merchant_id)::uuid
    AND p.reversal_kind IS NULL AND p.deleted_at IS NULL AND p.receivable_change < 0
    AND CASE WHEN sqlc.narg(invoice_id)::uuid IS NOT NULL THEN p.invoice_id = sqlc.narg(invoice_id)::uuid
             ELSE p.customer_id = sqlc.narg(customer_id)::uuid AND p.currency = sqlc.narg(currency)::text
                  AND i.reopens_payment_id IS NULL END
)
SELECT p.id, (funding.eligible - loss.charged_back)::bigint AS room, loss.charged_back::bigint AS charged_back
FROM cash p
CROSS JOIN LATERAL (
    SELECT COALESCE(-SUM(r.amount) FILTER (WHERE r.reversal_kind = 'refund' AND r.refund_reason = 'overpayment'
               AND r.metadata ->> 'overpayment_of' = p.id::text), 0) AS unused_returned,
           COALESCE(-SUM(r.amount) FILTER (WHERE r.reversal_kind = 'refund'
               AND (r.refund_reason IS DISTINCT FROM 'overpayment' OR r.metadata ->> 'overpayment_of' IS DISTINCT FROM p.id::text)), 0) AS principal_returned,
           COALESCE(-SUM(r.amount) FILTER (WHERE r.reversal_kind IN ('chargeback', 'dispute_reversal')
               AND r.status = 'succeeded'), 0) AS chargeback_net
    FROM billing.payments r
    WHERE r.merchant_id = p.merchant_id AND r.refunded_payment_id = p.id AND r.deleted_at IS NULL
      AND (r.status = 'succeeded' OR (r.reversal_kind = 'refund' AND r.status = 'pending'))
) r
CROSS JOIN LATERAL (
    SELECT GREATEST(p.settled - r.principal_returned, 0) AS eligible,
           GREATEST(p.amount - p.settled - r.unused_returned, 0) AS unused
) funding
CROSS JOIN LATERAL (
    SELECT LEAST(funding.eligible, GREATEST(r.chargeback_net - funding.unused, 0)) AS charged_back
) loss
ORDER BY CASE WHEN sqlc.narg(invoice_id)::uuid IS NULL THEN p.created_at END DESC,
         CASE WHEN sqlc.narg(invoice_id)::uuid IS NULL THEN p.id END DESC, p.created_at, p.id;

-- name: ListIssuedUsageInvoicesDue :many
-- The customer's issued usage invoices in a currency that still have due
-- and no collection in flight, newest first: where a price drop is taken
-- off.
SELECT * FROM billing.invoices
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = sqlc.arg(customer_id)::uuid AND currency = sqlc.arg(currency)::text
  AND origin = 'usage' AND reopens_payment_id IS NULL AND status IN ('open', 'uncollectible') AND payment_status <> 'processing'
  AND amount_paid + credited_amount < total
ORDER BY created_at DESC, id DESC
FOR UPDATE;

-- name: ListUsagePeriodPayers :many
-- What the customer's usage invoices in a currency billed of each pricing
-- period's metered usage, what credit paid of it (less what falls gave back
-- as credit), and the invoices carrying it: how a fall of the period splits
-- between credit and cash. A void invoice bills nothing.
SELECT l.period_starts_at::timestamptz AS period_starts_at, sum(l.amount)::bigint AS billed, COALESCE(sum(l.credit), 0)::bigint AS credit,
       array_agg(DISTINCT l.invoice_id)::uuid[] AS invoice_ids
FROM billing.invoice_lines l
JOIN billing.invoices i ON i.merchant_id = l.merchant_id AND i.id = l.invoice_id
WHERE l.merchant_id = sqlc.arg(merchant_id)::uuid AND l.customer_id = sqlc.arg(customer_id)::uuid
  AND l.period_starts_at = ANY(sqlc.arg(periods)::timestamptz[]) AND l.metered_quantity IS NOT NULL
  AND i.currency = sqlc.arg(currency)::text AND i.origin = 'usage' AND i.status <> 'void'
GROUP BY l.period_starts_at;

-- name: WriteDownUsageInvoice :one
-- What a price drop takes off an issued usage invoice still due: its total
-- falls with what it has due; nothing due ends its collection.
UPDATE billing.invoices
SET subtotal = subtotal - sqlc.arg(amount)::bigint,
    total = total - sqlc.arg(amount)::bigint,
    next_collection_attempt_at = CASE WHEN amount_paid + credited_amount = total - sqlc.arg(amount)::bigint THEN NULL ELSE next_collection_attempt_at END,
    dunning_wait = CASE WHEN amount_paid + credited_amount = total - sqlc.arg(amount)::bigint THEN NULL ELSE dunning_wait END,
    updated_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid AND origin = 'usage'
  AND status IN ('open', 'uncollectible') AND payment_status <> 'processing'
  AND sqlc.arg(amount)::bigint > 0 AND amount_paid + credited_amount <= total - sqlc.arg(amount)::bigint
RETURNING *;

-- name: HoldRecovery :exec
-- Records what a won dispute recovered that nothing could take: held.
UPDATE billing.payments SET recovery_held = sqlc.arg(held)::bigint
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid AND reversal_kind = 'dispute_reversal' AND recovery_held IS NULL;

-- name: ListUsageLineDrifts :many
-- Usage invoice lines whose amount disagrees with what the writes that grew
-- them recorded (usage_line_postings), which revenue reads. Consolidated
-- subscription and commit true-up lines have no usage_line_postings rows.
SELECT l.id, l.invoice_id, l.amount::bigint AS stored, COALESCE(p.amount, 0)::bigint AS posted
FROM billing.invoice_lines l
JOIN billing.invoices i ON i.merchant_id = l.merchant_id AND i.id = l.invoice_id AND i.origin = 'usage'
LEFT JOIN (SELECT line_id, sum(amount) AS amount FROM billing.usage_line_postings
    WHERE merchant_id = sqlc.arg(merchant_id)::uuid GROUP BY line_id) p ON p.line_id = l.id
WHERE l.merchant_id = sqlc.arg(merchant_id)::uuid
  AND (l.metered_quantity IS NOT NULL OR l.usage_session_id IS NOT NULL OR l.source IN ('chargeback', 'price_drop', 'forgiven'))
  AND l.amount <> COALESCE(p.amount, 0)
ORDER BY l.invoice_id, l.id;

-- name: AddUsageConsolidatedSubLine :exec
-- Attaches a consolidated engine subscription renewal item line directly onto
-- the customer's draft usage invoice right before issuance.
INSERT INTO billing.invoice_lines (
    merchant_id, id, invoice_id, customer_id, "position",
    price_id, product_id, description, quantity, unit_amount, amount,
    discount_amount, tax_amount, tax_inclusive_amount,
    ownership, claim_key, billing_interval_hours, billing_interval_months,
    access_duration_hours, credit_grant,
    subscription_id, subscription_item_id,
    service_starts_at, service_ends_at, created_at
) VALUES (
    sqlc.arg(merchant_id)::uuid, sqlc.arg(id)::uuid, sqlc.arg(invoice_id)::uuid, sqlc.arg(customer_id)::uuid,
    (SELECT COALESCE(max(x."position") + 1, 0) FROM billing.invoice_lines x WHERE x.merchant_id = sqlc.arg(merchant_id)::uuid AND x.invoice_id = sqlc.arg(invoice_id)::uuid),
    sqlc.arg(price_id)::uuid, sqlc.arg(product_id)::uuid, sqlc.arg(description)::text,
    sqlc.narg(quantity)::int, sqlc.arg(unit_amount)::bigint, sqlc.arg(amount)::bigint,
    sqlc.arg(discount_amount)::bigint, sqlc.arg(tax_amount)::bigint, sqlc.arg(tax_inclusive_amount)::bigint,
    sqlc.arg(ownership)::text, sqlc.narg(claim_key)::text,
    sqlc.narg(billing_interval_hours)::int, sqlc.narg(billing_interval_months)::int,
    sqlc.narg(access_duration_hours)::int, sqlc.narg(credit_grant)::jsonb,
    sqlc.arg(subscription_id)::uuid, sqlc.narg(subscription_item_id)::uuid,
    sqlc.arg(service_starts_at)::timestamptz, sqlc.arg(service_ends_at)::timestamptz, sqlc.arg(now)::timestamptz
);

-- name: SetUsageDraftTax :exec
-- Who calculated the tax a consolidated renewal's lines bring to the draft,
-- and on which of the customer's tax facts.
UPDATE billing.invoices
SET tax_provider = sqlc.arg(tax_provider)::text, tax_provider_key = sqlc.narg(tax_provider_key)::text,
    tax_behavior = sqlc.narg(tax_behavior)::text, tax_valuation = sqlc.narg(tax_valuation)::jsonb,
    tax_address = sqlc.narg(tax_address)::jsonb, tax_exempt = sqlc.arg(tax_exempt)::text,
    customer_tax_id = sqlc.narg(customer_tax_id)::jsonb, updated_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid AND origin = 'usage' AND status = 'draft';

-- name: AddUsageCommitTrueupLine :exec
-- Attaches a postpaid commit (MARC) shortfall true-up line directly onto the
-- customer's draft usage invoice right before issuance.
INSERT INTO billing.invoice_lines (
    merchant_id, id, invoice_id, customer_id, "position", description,
    quantity, unit_amount, amount, discount_amount, tax_amount, tax_inclusive_amount,
    source, service_starts_at, service_ends_at, created_at
) VALUES (
    sqlc.arg(merchant_id)::uuid, sqlc.arg(id)::uuid, sqlc.arg(invoice_id)::uuid, sqlc.arg(customer_id)::uuid,
    (SELECT COALESCE(max(x."position") + 1, 0) FROM billing.invoice_lines x WHERE x.merchant_id = sqlc.arg(merchant_id)::uuid AND x.invoice_id = sqlc.arg(invoice_id)::uuid),
    sqlc.arg(description)::text,
    1, sqlc.arg(amount)::bigint, sqlc.arg(amount)::bigint, 0, 0, 0,
    sqlc.arg(source)::text, sqlc.arg(service_starts_at)::timestamptz, sqlc.arg(service_ends_at)::timestamptz, sqlc.arg(now)::timestamptz
);

-- name: HasConsolidatedSubLineForPeriod :one
SELECT EXISTS (
    SELECT 1 FROM billing.invoice_lines l
    JOIN billing.invoices i ON i.merchant_id = l.merchant_id AND i.id = l.invoice_id
    WHERE l.merchant_id = sqlc.arg(merchant_id)::uuid
      AND l.subscription_id = sqlc.arg(subscription_id)::uuid
      AND l.service_starts_at = sqlc.arg(service_starts_at)::timestamptz
      AND i.status <> 'void'
)::boolean;

-- name: ListUsageReversalAdjustments :many
SELECT i.reopens_payment_id AS chargeback_id, p.adjustment_principal::bigint AS principal
FROM billing.usage_line_postings p
JOIN billing.invoice_lines l ON l.merchant_id = p.merchant_id AND l.id = p.line_id
JOIN billing.invoices i ON i.merchant_id = l.merchant_id AND i.id = l.invoice_id
WHERE p.merchant_id = sqlc.arg(merchant_id)::uuid AND p.adjustment_payment_id = sqlc.arg(payment_id)::uuid;

-- name: MarkUsageReversalAdjustment :exec
-- A zero posting records a reduction that did not change a chargeback line.
INSERT INTO billing.usage_line_postings (merchant_id, line_id, amount, posted_at, adjustment_payment_id, adjustment_principal)
SELECT merchant_id, id, 0, sqlc.arg(now)::timestamptz, sqlc.arg(payment_id)::uuid, sqlc.arg(principal)::bigint
FROM billing.invoice_lines
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND invoice_id = sqlc.arg(invoice_id)::uuid AND source = 'chargeback'
ON CONFLICT DO NOTHING;

-- name: ReopenedDebtPendingRefund :one
SELECT EXISTS (
    SELECT 1 FROM billing.payments cb
    JOIN billing.payments r ON r.merchant_id = cb.merchant_id AND r.refunded_payment_id = cb.refunded_payment_id
    WHERE cb.merchant_id = sqlc.arg(merchant_id)::uuid AND cb.id = sqlc.arg(chargeback_id)::uuid
      AND r.reversal_kind = 'refund' AND r.status = 'pending' AND r.deleted_at IS NULL
)::boolean;
