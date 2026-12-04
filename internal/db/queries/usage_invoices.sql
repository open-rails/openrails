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
  AND origin = 'usage' AND status = 'draft'
FOR UPDATE;

-- name: LatestIssuedUsageInvoiceEnd :one
-- Where the customer's issued usage invoices in the currency end: the next
-- draft starts no earlier, and owed is never dated before it. No row with
-- none issued.
SELECT period_ends_at::timestamptz AS period_end FROM billing.invoices
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = sqlc.arg(customer_id)::uuid AND currency = sqlc.arg(currency)::text
  AND origin = 'usage' AND status <> 'draft'
ORDER BY period_ends_at DESC
LIMIT 1;

-- name: CreateUsageDraft :exec
-- A period's usage invoice, a draft until it is issued: nothing due, nothing
-- collected. due_at is its period's end until then.
INSERT INTO billing.invoices (
    merchant_id, id, customer_id, origin, status, payment_status, currency, total, amount_paid,
    period_starts_at, period_ends_at, due_at, collection_method, tax, billing_contacts,
    dunning_declines, dunning_transient_declines, created_at, updated_at
) VALUES (
    sqlc.arg(merchant_id)::uuid, sqlc.arg(id)::uuid, sqlc.arg(customer_id)::uuid, 'usage', 'draft', 'requires_payment_method',
    sqlc.arg(currency)::text, 0, 0, sqlc.arg(period_starts_at)::timestamptz, sqlc.arg(period_ends_at)::timestamptz,
    sqlc.arg(period_ends_at)::timestamptz, sqlc.arg(collection_method)::text, '{}'::jsonb, '[]'::jsonb,
    0, 0, sqlc.arg(now)::timestamptz, sqlc.arg(now)::timestamptz
);

-- name: AddUsageMeteredLine :exec
-- What a posting took of one meter cell under one price version in a pricing
-- period, added to the draft's line for it.
INSERT INTO billing.invoice_lines AS l (merchant_id, id, invoice_id, customer_id, "position", description, unit_amount, amount, source,
    price_id, cell, period_starts_at, period_ends_at, metered_quantity, forgiven, created_at)
VALUES (sqlc.arg(merchant_id)::uuid, sqlc.arg(id)::uuid, sqlc.arg(invoice_id)::uuid, sqlc.arg(customer_id)::uuid,
    (SELECT COALESCE(max(x."position") + 1, 0) FROM billing.invoice_lines x WHERE x.merchant_id = sqlc.arg(merchant_id)::uuid AND x.invoice_id = sqlc.arg(invoice_id)::uuid),
    sqlc.arg(source)::text, sqlc.arg(amount)::bigint, sqlc.arg(amount)::bigint, sqlc.arg(source)::text,
    sqlc.arg(price_id)::uuid, sqlc.narg(cell)::text, sqlc.arg(period_starts_at)::timestamptz, sqlc.arg(period_ends_at)::timestamptz,
    sqlc.arg(quantity)::bigint, sqlc.arg(forgiven)::bigint, sqlc.arg(now)::timestamptz)
ON CONFLICT (merchant_id, invoice_id, period_starts_at, price_id, cell) WHERE metered_quantity IS NOT NULL DO UPDATE SET
    unit_amount = l.amount + EXCLUDED.amount, amount = l.amount + EXCLUDED.amount,
    metered_quantity = l.metered_quantity + EXCLUDED.metered_quantity, forgiven = l.forgiven + EXCLUDED.forgiven;

-- name: AddUsageChargeLine :exec
-- What a posting took of one running charge, added to the draft's line for it
-- (described by the charge's reference), which then runs through ends_at.
INSERT INTO billing.invoice_lines AS l (merchant_id, id, invoice_id, customer_id, "position", description, unit_amount, amount, source,
    running_charge_id, period_starts_at, period_ends_at, created_at)
VALUES (sqlc.arg(merchant_id)::uuid, sqlc.arg(id)::uuid, sqlc.arg(invoice_id)::uuid, sqlc.arg(customer_id)::uuid,
    (SELECT COALESCE(max(x."position") + 1, 0) FROM billing.invoice_lines x WHERE x.merchant_id = sqlc.arg(merchant_id)::uuid AND x.invoice_id = sqlc.arg(invoice_id)::uuid),
    sqlc.arg(description)::text, sqlc.arg(amount)::bigint, sqlc.arg(amount)::bigint, 'running_charge',
    sqlc.arg(running_charge_id)::uuid, sqlc.arg(starts_at)::timestamptz, sqlc.arg(ends_at)::timestamptz, sqlc.arg(now)::timestamptz)
ON CONFLICT (merchant_id, invoice_id, running_charge_id) WHERE running_charge_id IS NOT NULL DO UPDATE SET
    unit_amount = l.amount + EXCLUDED.amount, amount = l.amount + EXCLUDED.amount,
    period_ends_at = GREATEST(l.period_ends_at, EXCLUDED.period_ends_at);

-- name: AddUsageChargebackLine :exec
-- Owed a chargeback reopened, added to the draft's chargeback line.
INSERT INTO billing.invoice_lines AS l (merchant_id, id, invoice_id, customer_id, "position", description, unit_amount, amount, source, created_at)
VALUES (sqlc.arg(merchant_id)::uuid, sqlc.arg(id)::uuid, sqlc.arg(invoice_id)::uuid, sqlc.arg(customer_id)::uuid,
    (SELECT COALESCE(max(x."position") + 1, 0) FROM billing.invoice_lines x WHERE x.merchant_id = sqlc.arg(merchant_id)::uuid AND x.invoice_id = sqlc.arg(invoice_id)::uuid),
    'chargeback', sqlc.arg(amount)::bigint, sqlc.arg(amount)::bigint, 'chargeback', sqlc.arg(now)::timestamptz)
ON CONFLICT (merchant_id, invoice_id) WHERE source = 'chargeback' DO UPDATE SET
    unit_amount = l.amount + EXCLUDED.amount, amount = l.amount + EXCLUDED.amount;

-- name: AddUsageFailedLine :exec
-- What a posting charged of failed usage beyond its grace windows, added to
-- the draft's failed-usage line.
INSERT INTO billing.invoice_lines AS l (merchant_id, id, invoice_id, customer_id, "position", description, unit_amount, amount, source, created_at)
VALUES (sqlc.arg(merchant_id)::uuid, sqlc.arg(id)::uuid, sqlc.arg(invoice_id)::uuid, sqlc.arg(customer_id)::uuid,
    (SELECT COALESCE(max(x."position") + 1, 0) FROM billing.invoice_lines x WHERE x.merchant_id = sqlc.arg(merchant_id)::uuid AND x.invoice_id = sqlc.arg(invoice_id)::uuid),
    'failed_usage', sqlc.arg(amount)::bigint, sqlc.arg(amount)::bigint, 'failed_usage', sqlc.arg(now)::timestamptz)
ON CONFLICT (merchant_id, invoice_id) WHERE source = 'failed_usage' DO UPDATE SET
    unit_amount = l.amount + EXCLUDED.amount, amount = l.amount + EXCLUDED.amount;

-- name: AddUsageDraftAmounts :one
-- A posting's change to the draft: its total moves by what the posting took
-- net, and what it still has due by the owed the posting accrued less what
-- a fall took back.
UPDATE billing.invoices
SET total = total + sqlc.arg(total)::bigint,
    amount_paid = amount_paid + sqlc.arg(total)::bigint - sqlc.arg(due)::bigint,
    updated_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid AND origin = 'usage' AND status = 'draft'
RETURNING *;

-- name: ExtendUsageDraft :exec
-- A draft whose due is below the minimum invoice carries into the next
-- period.
UPDATE billing.invoices
SET period_ends_at = sqlc.arg(period_ends_at)::timestamptz, due_at = sqlc.arg(period_ends_at)::timestamptz, updated_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid AND origin = 'usage' AND status = 'draft';

-- name: IssueUsageInvoice :one
-- Issues a draft at the end of its period (period_ends_at): open with what it
-- has due, first charged at its due date when collected automatically; or
-- paid, numbered, when the balance paid it all.
UPDATE billing.invoices
SET status = CASE WHEN sqlc.narg(number)::bigint IS NULL THEN 'open' ELSE 'paid' END,
    payment_status = CASE WHEN sqlc.narg(number)::bigint IS NULL THEN 'requires_payment_method' ELSE 'succeeded' END,
    number = sqlc.narg(number)::bigint,
    completed_at = CASE WHEN sqlc.narg(number)::bigint IS NULL THEN NULL ELSE sqlc.arg(now)::timestamptz END,
    period_ends_at = sqlc.arg(period_ends_at)::timestamptz, due_at = sqlc.arg(due_at)::timestamptz,
    collection_method = sqlc.arg(collection_method)::text, po_number = sqlc.narg(po_number)::text, memo = sqlc.narg(memo)::text,
    tax = sqlc.arg(tax)::jsonb, billing_contacts = sqlc.arg(billing_contacts)::jsonb,
    next_collection_attempt_at = CASE WHEN sqlc.narg(number)::bigint IS NULL AND sqlc.arg(collection_method)::text = 'charge_automatically'
        THEN sqlc.arg(due_at)::timestamptz END,
    updated_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid AND origin = 'usage' AND status = 'draft'
RETURNING *;

-- name: SumUsagePeriodForgiveness :many
-- What a customer's usage invoices in a currency forgave, net, of each of
-- some pricing periods.
SELECT l.period_starts_at::timestamptz AS period_starts_at, sum(l.forgiven)::bigint AS forgiven
FROM billing.invoice_lines l
JOIN billing.invoices i ON i.merchant_id = l.merchant_id AND i.id = l.invoice_id
WHERE l.merchant_id = sqlc.arg(merchant_id)::uuid AND l.customer_id = sqlc.arg(customer_id)::uuid
  AND l.forgiven <> 0 AND l.period_starts_at = ANY(sqlc.arg(periods)::timestamptz[])
  AND i.origin = 'usage' AND i.currency = sqlc.arg(currency)::text
GROUP BY 1;

-- name: ListForgivenUsageLines :many
-- The lines of the merchant's issued usage invoices ending after one instant
-- and through another that forgave usage or took forgiveness back, with the
-- event type their meter counts.
SELECT l.customer_id, i.currency, i.period_ends_at::timestamptz AS period_ends_at,
       p.meter_key::text AS meter_key, COALESCE(NULLIF(m.event_type, ''), m.key)::text AS event_type, l.cell, l.forgiven::bigint AS forgiven
FROM billing.invoices i
JOIN billing.invoice_lines l ON l.merchant_id = i.merchant_id AND l.invoice_id = i.id
JOIN billing.prices p ON p.merchant_id = l.merchant_id AND p.id = l.price_id
JOIN billing.catalog_meters m ON m.merchant_id = p.merchant_id AND m.key = p.meter_key
WHERE i.merchant_id = sqlc.arg(merchant_id)::uuid AND i.origin = 'usage' AND i.status <> 'draft'
  AND i.period_ends_at > sqlc.arg(after)::timestamptz AND i.period_ends_at <= sqlc.arg(through)::timestamptz
  AND l.forgiven <> 0
ORDER BY i.period_ends_at, i.id, l."position";

-- name: ListFailedUsageLines :many
-- The failed-usage lines of the merchant's issued usage invoices ending after
-- one instant and through another: what failed usage was charged beyond its
-- grace windows.
SELECT l.customer_id, i.currency, i.period_ends_at::timestamptz AS period_ends_at, l.amount
FROM billing.invoices i
JOIN billing.invoice_lines l ON l.merchant_id = i.merchant_id AND l.invoice_id = i.id
WHERE i.merchant_id = sqlc.arg(merchant_id)::uuid AND i.origin = 'usage' AND i.status <> 'draft'
  AND i.period_ends_at > sqlc.arg(after)::timestamptz AND i.period_ends_at <= sqlc.arg(through)::timestamptz
  AND l.source = 'failed_usage'
ORDER BY i.period_ends_at, i.id;

-- name: ListDueUsageCollections :many
-- CROSS-MERCHANT: open usage and merchant invoices collected automatically
-- whose next charge is due, in due order; none of a merchant whose rebills are
-- held. merchant_id names one merchant (a forecast's). An idle pass reads no
-- row.
SELECT merchant_id, id, customer_id, origin, next_collection_attempt_at::timestamptz AS next_collection_attempt_at
FROM billing.invoices
WHERE origin IN ('usage', 'merchant') AND collection_owner = 'engine' AND status = 'open' AND payment_status <> 'processing' AND collection_method = 'charge_automatically'
  AND next_collection_attempt_at <= sqlc.arg(now)::timestamptz
  AND (sqlc.narg(merchant_id)::uuid IS NULL OR merchant_id = sqlc.narg(merchant_id)::uuid)
  AND EXISTS (SELECT 1 FROM billing.merchants c WHERE c.id = invoices.merchant_id AND NOT c.rebills_held)
  AND (sqlc.narg(after_at)::timestamptz IS NULL
       OR (next_collection_attempt_at, merchant_id, id) > (sqlc.narg(after_at)::timestamptz, sqlc.narg(after_merchant_id)::uuid, sqlc.narg(after_id)::uuid))
ORDER BY next_collection_attempt_at, merchant_id, id
LIMIT sqlc.arg(row_limit)::int;

-- name: ParkUsageCollection :execrows
-- The customer has no card that can pay the usage or merchant invoice:
-- charging waits until it designates one.
UPDATE billing.invoices SET next_collection_attempt_at = NULL, dunning_wait = 'payment_method', updated_at = sqlc.arg(now)::timestamptz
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
-- Points the usage or merchant invoice at its one live collection, its
-- attempt. Collecting an uncollectible invoice reopens it.
UPDATE billing.invoices
SET status = 'open', payment_status = 'processing', operation_id = sqlc.arg(operation_id)::uuid,
    payment_method_id = sqlc.arg(payment_method_id)::uuid, psp_id = sqlc.arg(psp_id)::uuid,
    next_collection_attempt_at = NULL, dunning_wait = NULL, uncollectible_at = NULL, updated_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid AND origin IN ('usage', 'merchant')
  AND status IN ('open', 'uncollectible') AND payment_status <> 'processing' AND COALESCE(amount_paid, 0) < total;

-- name: EndUsageCollection :execrows
-- A collection that moved no money, settled, or was not executed: the invoice
-- takes payment again, its next scheduled try at next_attempt_at (NULL: none
-- scheduled).
UPDATE billing.invoices
SET status = 'open', payment_status = 'requires_payment_method',
    next_collection_attempt_at = sqlc.narg(next_attempt_at)::timestamptz, updated_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid AND origin IN ('usage', 'merchant')
  AND status = 'open' AND payment_status = 'processing' AND operation_id = sqlc.arg(operation_id)::uuid;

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
    next_collection_attempt_at = sqlc.narg(next_attempt_at)::timestamptz,
    last_payment_error = sqlc.arg(last_payment_error)::jsonb,
    uncollectible_at = CASE WHEN sqlc.arg(terminal)::boolean AND origin = 'usage' THEN sqlc.arg(now)::timestamptz END,
    updated_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid AND origin IN ('usage', 'merchant')
  AND status = 'open' AND payment_status = 'processing' AND operation_id = sqlc.arg(operation_id)::uuid;

-- name: StopUsageCollection :execrows
-- The collection card carries no customer agreement for a merchant-initiated
-- charge: charging waits for a card the customer agrees to, as a fix-your-card
-- decline waits. No decline is charged.
UPDATE billing.invoices
SET dunning_wait = 'payment_method',
    next_collection_attempt_at = NULL,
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
    updated_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = sqlc.arg(customer_id)::uuid
  AND origin IN ('usage', 'merchant') AND collection_owner = 'engine' AND status = 'open' AND payment_status <> 'processing'
  AND COALESCE(amount_paid, 0) < total AND collection_method = 'charge_automatically'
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
    dunning_wait = NULL, dunning_ends_at = NULL,
    updated_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = sqlc.arg(customer_id)::uuid
  AND origin = 'usage' AND collection_owner = 'engine' AND status = 'open' AND payment_status <> 'processing'
  AND amount_paid < total AND collection_method <> sqlc.arg(collection_method)::text
  AND currency = ANY(sqlc.arg(currencies)::text[]);

-- name: ListOpenUsageInvoices :many
-- The customer's open usage invoices in every currency, oldest first in
-- each: at most a few, each a closed billing window.
SELECT * FROM billing.invoices
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = sqlc.arg(customer_id)::uuid
  AND origin = 'usage' AND status = 'open' AND payment_status <> 'processing' AND amount_paid < total
ORDER BY currency, created_at, id
LIMIT sqlc.arg(row_limit)::int;

-- name: PayUsageInvoice :one
-- Applies a payment, remittance or balance repayment to a usage invoice (a
-- draft's owed only by repayment). A live collection keeps its claim: only
-- its own settlement pays the invoice then.
UPDATE billing.invoices
SET amount_paid = amount_paid + sqlc.arg(amount)::bigint,
    next_collection_attempt_at = CASE WHEN amount_paid + sqlc.arg(amount)::bigint = total THEN NULL ELSE next_collection_attempt_at END,
    dunning_wait = CASE WHEN amount_paid + sqlc.arg(amount)::bigint = total THEN NULL ELSE dunning_wait END,
    last_payment_error = CASE WHEN amount_paid + sqlc.arg(amount)::bigint = total THEN NULL ELSE last_payment_error END,
    updated_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid AND origin = 'usage'
  AND status IN ('draft', 'open', 'uncollectible')
  AND (payment_status <> 'processing' OR operation_id = sqlc.narg(operation_id)::uuid)
  AND amount_paid + sqlc.arg(amount)::bigint <= total
RETURNING *;

-- name: CompleteUsageInvoice :execrows
-- A usage invoice paid in full: numbered and complete. payment_id is the
-- payment that completed it, NULL when a funded balance did.
UPDATE billing.invoices
SET status = 'paid', payment_status = 'succeeded', number = sqlc.arg(number)::bigint,
    payment_id = COALESCE(sqlc.narg(payment_id)::uuid, payment_id), completed_at = sqlc.arg(now)::timestamptz,
    uncollectible_at = NULL, updated_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid AND origin = 'usage'
  AND status IN ('open', 'uncollectible') AND amount_paid = total;

-- name: VoidUsageInvoice :execrows
UPDATE billing.invoices
SET status = 'void', payment_status = 'requires_payment_method', voided_at = sqlc.arg(now)::timestamptz,
    next_collection_attempt_at = NULL, dunning_wait = NULL, uncollectible_at = NULL, updated_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid AND origin = 'usage'
  AND status IN ('open', 'uncollectible') AND payment_status <> 'processing';

-- name: MarkUsageInvoiceUncollectible :execrows
UPDATE billing.invoices
SET status = 'uncollectible', uncollectible_at = sqlc.arg(now)::timestamptz, next_collection_attempt_at = NULL, dunning_wait = NULL,
    updated_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid AND origin = 'usage'
  AND status = 'open' AND payment_status <> 'processing' AND amount_paid < total;

-- name: ListOwedInvoiceClaims :many
-- Usage invoices that still claim a customer's owed money, oldest first (the
-- draft last), locked so a collection cannot start on one while funding
-- repays it. A processing one has a collection in flight.
SELECT id, total - amount_paid AS amount_due, payment_status
FROM billing.invoices
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = sqlc.arg(customer_id)::uuid AND currency = sqlc.arg(currency)::text
  AND origin = 'usage' AND status IN ('draft', 'open', 'uncollectible') AND amount_paid < total
ORDER BY due_at, created_at, id
FOR UPDATE;

-- name: CountInvoiceCollections :one
-- An invoice's collections so far: a scheduled collection's ordinal.
SELECT count(*)::bigint FROM billing.provider_intents
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND invoice_id = sqlc.arg(invoice_id)::uuid;

-- name: InsertInvoicePayment :exec
-- A payment that paid a usage invoice: a settled collection charge or a
-- recorded remittance. Its owed_payment transaction names it.
INSERT INTO billing.payments (
    id, merchant_id, customer_id, invoice_id, channel, rail, psp_id, transaction_id,
    amount, currency, occurred_at, created_at, token_type
) VALUES (
    sqlc.arg(id)::uuid, sqlc.arg(merchant_id)::uuid, sqlc.arg(customer_id)::uuid, sqlc.arg(invoice_id)::uuid,
    sqlc.arg(channel)::text, sqlc.narg(rail)::text, sqlc.narg(psp_id)::uuid, sqlc.arg(transaction_id)::text,
    sqlc.arg(amount)::bigint, sqlc.arg(currency)::text, sqlc.arg(paid_at)::timestamptz, sqlc.arg(now)::timestamptz, sqlc.narg(token_type)::text
);

-- name: GetInvoicePayment :one
SELECT * FROM billing.payments
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = sqlc.arg(customer_id)::uuid
  AND invoice_id = sqlc.arg(invoice_id)::uuid AND id = sqlc.arg(id)::uuid;

-- name: ListInvoiceCollectionsForArchive :many
-- Every terminal invoice collection with the payment its payload names, if
-- any, and that payment's owed_payment transaction (its owed, negative): the
-- archive checks each pair before exporting or restoring it.
SELECT sqlc.embed(i), a.id AS payment_id, a.customer_id AS payment_customer_id, a.invoice_id AS payment_invoice_id,
    a.psp_id AS payment_psp_id, a.rail AS payment_rail, a.transaction_id AS payment_transaction_id, a.amount AS payment_amount,
    a.currency AS payment_currency, a.status AS payment_status, l.owed AS owed_paid,
    COALESCE(l.merchant_id = a.merchant_id AND l.customer_id = a.customer_id
        AND l.invoice_id = a.invoice_id AND l.currency = a.currency
        AND l.source = 'invoice_charge' AND l.source_id = i.idempotency_key
        AND l.operation = 'invoice_payment' AND l.type = 'owed_payment', false)::boolean AS owed_matches
FROM billing.provider_intents i
LEFT JOIN billing.payments a ON a.merchant_id = i.merchant_id AND a.id = (i.payload->>'payment_id')::uuid
LEFT JOIN billing.wallet_transactions l ON l.merchant_id = a.merchant_id AND l.payment_id = a.id AND l.type = 'owed_payment'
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
-- The invoice's retained paid amount must be explained by its allocations,
-- including native rounding (provider amount can exceed the allocated debt).
SELECT COALESCE(sum(-l.owed), 0)::bigint AS amount,
  COALESCE(bool_and(l.id IS NOT NULL AND l.invoice_id IS NOT DISTINCT FROM p.invoice_id AND l.customer_id IS NOT DISTINCT FROM p.customer_id
    AND l.currency = p.currency AND l.currency = sqlc.arg(currency)::text
    AND l.operation IN ('invoice_payment', 'manual_invoice_payment')
    AND l.owed < 0 AND p.amount >= -l.owed), true)::boolean AS consistent
FROM billing.payments p LEFT JOIN LATERAL (SELECT * FROM billing.wallet_transactions x
    WHERE x.merchant_id = p.merchant_id AND x.payment_id = p.id AND x.type = 'owed_payment' ORDER BY x.created_at, x.id LIMIT 1) l ON true
WHERE p.merchant_id = sqlc.arg(merchant_id)::uuid AND p.invoice_id = sqlc.arg(invoice_id)::uuid AND p.reversal_kind IS NULL AND p.deleted_at IS NULL;

-- name: GetPaymentOwedPayment :one
-- The owed_payment transaction a usage invoice payment settled.
SELECT * FROM billing.wallet_transactions
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND payment_id = sqlc.arg(payment_id)::uuid AND type = 'owed_payment'
ORDER BY created_at, id
LIMIT 1;

-- name: UsageRecoveryAccounts :many
-- A different chosen card does not hide a prior account's paid invoice, even
-- if that card was added after the backup. Inspect every known card account
-- in this deployment's money class; unrelated rails cannot collect it.
SELECT p.id, p.rail FROM billing.psps p
WHERE p.merchant_id = sqlc.arg(merchant_id)::uuid AND p.rail IN ('nmi', 'stripe')
  AND p.live = (SELECT live FROM billing.psps WHERE merchant_id = p.merchant_id AND id = sqlc.arg(routed_psp)::uuid)
ORDER BY p.id;

-- name: ListUsagePaymentReversals :many
-- A usage invoice payment's settled reversals (refunds, chargebacks and won
-- disputes), in the order they were stored; at one instant a won dispute
-- follows the chargebacks it may recover.
SELECT * FROM billing.payments
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND refunded_payment_id = sqlc.arg(payment_id)::uuid
  AND reversal_kind IN ('refund', 'chargeback', 'dispute_reversal') AND status = 'succeeded' AND deleted_at IS NULL
ORDER BY created_at, reversal_kind = 'dispute_reversal', id;
