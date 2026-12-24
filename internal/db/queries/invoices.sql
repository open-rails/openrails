-- Invoices: bills, their lines, what a customer holds and numbers.

-- name: CreateInvoice :exec
-- A merchant invoice charged automatically opens its dunning case, its first
-- charge due at once.
INSERT INTO billing.invoices (
    merchant_id, id, customer_id, origin, status, payment_status, currency, subtotal, discount_amount,
    tax_amount, tax_inclusive_amount, tax_provider, tax_provider_key, tax_behavior, tax_valuation, tax_calculation_id, tax_address, tax_exempt, customer_tax_id, total, number,
    finalized_at, memo, due_at, metadata,
    idempotency_key, request_digest, created_at, updated_at, collection_method,
    dunning_declines, dunning_transient_declines, next_collection_attempt_at
) SELECT
    sqlc.arg(merchant_id)::uuid, sqlc.arg(id)::uuid, sqlc.arg(customer_id)::uuid, sqlc.arg(origin)::text,
    'open', 'requires_payment_method', sqlc.arg(currency)::text, sqlc.arg(subtotal)::bigint, 0,
    sqlc.arg(tax_amount)::bigint, sqlc.arg(tax_inclusive_amount)::bigint, sqlc.arg(tax_provider)::text,
    sqlc.narg(tax_provider_key)::text, sqlc.narg(tax_behavior)::text, sqlc.narg(tax_valuation)::jsonb,
    sqlc.narg(tax_calculation_id)::text, sqlc.narg(tax_address)::jsonb, sqlc.arg(tax_exempt)::text, sqlc.narg(customer_tax_id)::jsonb,
    sqlc.arg(total)::bigint, sqlc.arg(number)::bigint,
    sqlc.arg(now)::timestamptz, sqlc.narg(memo)::text, sqlc.narg(due_at)::timestamptz, sqlc.narg(metadata)::jsonb,
    sqlc.narg(idempotency_key)::text, sqlc.narg(request_digest)::bytea, sqlc.arg(now)::timestamptz, sqlc.arg(now)::timestamptz,
    sqlc.arg(collection_method)::text,
    CASE WHEN c.dunned THEN 0 END, CASE WHEN c.dunned THEN 0 END, CASE WHEN c.dunned THEN sqlc.arg(now)::timestamptz END
FROM (SELECT sqlc.arg(origin)::text = 'merchant' AND sqlc.arg(collection_method)::text = 'charge_automatically' AS dunned) c;

-- name: CreateDraftInvoice :exec
-- An editable pre-finalization merchant invoice: unnumbered, unfinalized, no
-- pay URL and no collection scheduled until finalized.
INSERT INTO billing.invoices (
    merchant_id, id, customer_id, origin, status, payment_status, currency, subtotal, discount_amount,
    tax_amount, tax_inclusive_amount, tax_provider, tax_provider_key, tax_behavior, tax_valuation, tax_calculation_id, tax_address, tax_exempt, customer_tax_id, total,
    memo, due_at, metadata,
    idempotency_key, request_digest, created_at, updated_at, collection_method,
    dunning_declines, dunning_transient_declines
) SELECT
    sqlc.arg(merchant_id)::uuid, sqlc.arg(id)::uuid, sqlc.arg(customer_id)::uuid, 'merchant',
    'draft', 'requires_payment_method', sqlc.arg(currency)::text, sqlc.arg(subtotal)::bigint, sqlc.arg(discount_amount)::bigint,
    sqlc.arg(tax_amount)::bigint, sqlc.arg(tax_inclusive_amount)::bigint, sqlc.arg(tax_provider)::text,
    sqlc.narg(tax_provider_key)::text, sqlc.narg(tax_behavior)::text, sqlc.narg(tax_valuation)::jsonb,
    sqlc.narg(tax_calculation_id)::text, sqlc.narg(tax_address)::jsonb, sqlc.arg(tax_exempt)::text, sqlc.narg(customer_tax_id)::jsonb,
    sqlc.arg(total)::bigint,
    sqlc.narg(memo)::text, sqlc.narg(due_at)::timestamptz, sqlc.narg(metadata)::jsonb,
    sqlc.narg(idempotency_key)::text, sqlc.narg(request_digest)::bytea, sqlc.arg(now)::timestamptz, sqlc.arg(now)::timestamptz,
    sqlc.arg(collection_method)::text,
    CASE WHEN c.dunned THEN 0 END, CASE WHEN c.dunned THEN 0 END
FROM (SELECT sqlc.arg(collection_method)::text = 'charge_automatically' AS dunned) c;

-- name: UpdateDraftInvoice :execrows
-- Updates mutable draft fields of a pre-finalization merchant invoice.
UPDATE billing.invoices
SET currency = sqlc.arg(currency)::text,
    subtotal = sqlc.arg(subtotal)::bigint,
    discount_amount = sqlc.arg(discount_amount)::bigint,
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
    memo = sqlc.narg(memo)::text,
    due_at = sqlc.narg(due_at)::timestamptz,
    metadata = sqlc.narg(metadata)::jsonb,
    updated_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND id = sqlc.arg(id)::uuid
  AND origin = 'merchant'
  AND status = 'draft';

-- name: DeleteDraftInvoiceLines :exec
DELETE FROM billing.invoice_lines
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND invoice_id = sqlc.arg(invoice_id)::uuid;

-- name: DeleteDraftInvoice :execrows
DELETE FROM billing.invoices
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND id = sqlc.arg(id)::uuid
  AND origin = 'merchant'
  AND status = 'draft';

-- name: FinalizeDraftInvoice :one
-- Transitions a draft merchant invoice to open with its sequential number and
-- immutable finalized_at timestamp; schedules automatic collection when due.
UPDATE billing.invoices
SET status = 'open',
    number = sqlc.arg(number)::bigint,
    finalized_at = sqlc.arg(now)::timestamptz,
    next_collection_attempt_at = CASE
        WHEN collection_method = 'charge_automatically' AND total > 0 AND NOT sqlc.arg(is_unit)::boolean
        THEN sqlc.arg(now)::timestamptz
        ELSE NULL
    END,
    updated_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND id = sqlc.arg(id)::uuid
  AND origin = 'merchant'
  AND status = 'draft'
RETURNING *;

-- name: ApplyCreditNoteToInvoice :one
-- Applies a credit note's applied_to_invoice_amount to an open engine-collected
-- non-subscription invoice without mutating its immutable total.
UPDATE billing.invoices
SET credited_amount = credited_amount + sqlc.arg(amount)::bigint,
    next_collection_attempt_at = CASE WHEN COALESCE(amount_paid, 0) + credited_amount + sqlc.arg(amount)::bigint = total THEN NULL ELSE next_collection_attempt_at END,
    dunning_wait = CASE WHEN COALESCE(amount_paid, 0) + credited_amount + sqlc.arg(amount)::bigint = total THEN NULL ELSE dunning_wait END,
    last_payment_error = CASE WHEN COALESCE(amount_paid, 0) + credited_amount + sqlc.arg(amount)::bigint = total THEN NULL ELSE last_payment_error END,
    updated_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND id = sqlc.arg(id)::uuid
  AND origin <> 'subscription'
  AND collection_owner = 'engine'
  AND status = 'open'
  AND payment_status = 'requires_payment_method'
  AND COALESCE(amount_paid, 0) + credited_amount + sqlc.arg(amount)::bigint <= total
RETURNING *;

-- name: ApplyCreditBalanceToRenewalInvoice :one
-- Applies drawn prepaid fiat credit balance to an open engine-collected
-- subscription renewal invoice without mutating its immutable total.
UPDATE billing.invoices
SET credited_amount = credited_amount + sqlc.arg(amount)::bigint,
    next_collection_attempt_at = CASE WHEN COALESCE(amount_paid, 0) + credited_amount + sqlc.arg(amount)::bigint = total THEN NULL ELSE next_collection_attempt_at END,
    dunning_wait = CASE WHEN COALESCE(amount_paid, 0) + credited_amount + sqlc.arg(amount)::bigint = total THEN NULL ELSE dunning_wait END,
    last_payment_error = CASE WHEN COALESCE(amount_paid, 0) + credited_amount + sqlc.arg(amount)::bigint = total THEN NULL ELSE last_payment_error END,
    updated_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND id = sqlc.arg(id)::uuid
  AND origin = 'subscription'
  AND collection_owner = 'engine'
  AND status = 'open'
  AND payment_status = 'requires_payment_method'
  AND COALESCE(amount_paid, 0) + credited_amount + sqlc.arg(amount)::bigint <= total
RETURNING *;

-- name: GetCheckoutCustomer :one
-- Who a new checkout's customer is: their paid purchases (paid invoices in
-- money, never a merchant's unit, and observed initial enrollments), whether
-- they ever had MRR with the merchant, and whether they have any at at: a
-- subscription adding MRR then, its end not come.
SELECT
    (SELECT count(*) FROM billing.invoices
     WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = sqlc.arg(customer_id)::uuid
       AND status = 'paid' AND (origin IN ('checkout', 'merchant') OR subscription_bill_kind = 'initial')
       AND currency = ANY(sqlc.arg(money)::text[]))::int AS purchases,
    EXISTS (SELECT 1 FROM billing.mrr_movements m
            WHERE m.merchant_id = sqlc.arg(merchant_id)::uuid
              AND m.customer_id = sqlc.arg(customer_id)::uuid
              AND m.occurred_at <= sqlc.arg(at)::timestamptz
              AND m.stated_at <= sqlc.arg(at)::timestamptz
              AND m.mrr_after > 0)::boolean AS had_mrr,
    EXISTS (SELECT 1 FROM (
              SELECT DISTINCT ON (m.currency) m.mrr_after
              FROM billing.mrr_movements m
              WHERE m.merchant_id = sqlc.arg(merchant_id)::uuid
                AND m.customer_id = sqlc.arg(customer_id)::uuid
                AND m.occurred_at <= sqlc.arg(at)::timestamptz
                AND m.stated_at <= sqlc.arg(at)::timestamptz
              ORDER BY m.currency, m.occurred_at DESC, m.id DESC) cur
            WHERE cur.mrr_after > 0)::boolean AS has_mrr;

-- name: SetSubscriptionCheckout :many
-- The checkout session whose payment created the subscription, kept from the
-- first; nothing when the invoice is not a checkout's.
UPDATE billing.subscriptions s
SET checkout_session_id = o.checkout_session_id
FROM billing.invoices o
WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid AND s.id = sqlc.arg(id)::uuid AND s.checkout_session_id IS NULL
  AND o.merchant_id = s.merchant_id AND o.customer_id = s.customer_id AND o.id = sqlc.arg(invoice_id)::uuid
  AND o.origin = 'checkout'
RETURNING s.*;

-- name: InheritSubscriptionCheckout :many
-- A membership that replaces another (an upgrade, a tier change) keeps the
-- checkout of the one it replaces.
UPDATE billing.subscriptions s
SET checkout_session_id = p.checkout_session_id
FROM billing.subscriptions p
WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid AND s.id = sqlc.arg(id)::uuid AND s.checkout_session_id IS NULL
  AND p.merchant_id = s.merchant_id AND p.customer_id = s.customer_id AND p.id = sqlc.arg(predecessor_id)::uuid
  AND p.checkout_session_id IS NOT NULL
RETURNING s.*;

-- name: CreateRenewalInvoice :execrows
-- A renewal's invoice, once per subscription and period: zero rows when it
-- exists. It names the checkout that bought its subscription.
INSERT INTO billing.invoices (
    merchant_id, id, customer_id, origin, status, payment_status, currency,
    subtotal, discount_amount, tax_amount, tax_inclusive_amount, tax_provider, tax_provider_key, tax_behavior, tax_valuation, tax_calculation_id,
    tax_address, tax_exempt, customer_tax_id, total, discount_id, discount_code_id, discount_snapshot, number, finalized_at,
    subscription_id, period_starts_at, period_ends_at, due_at, created_at, updated_at, subscription_bill_kind, checkout_session_id,
    dunning_declines, dunning_transient_declines, collection_method
) VALUES (
    sqlc.arg(merchant_id)::uuid, sqlc.arg(id)::uuid, sqlc.arg(customer_id)::uuid, 'subscription',
    'open', 'requires_payment_method', sqlc.arg(currency)::text,
    sqlc.arg(subtotal)::bigint, sqlc.arg(discount_amount)::bigint,
    sqlc.arg(tax_amount)::bigint, sqlc.arg(tax_inclusive_amount)::bigint, sqlc.arg(tax_provider)::text,
    sqlc.narg(tax_provider_key)::text, sqlc.narg(tax_behavior)::text, sqlc.narg(tax_valuation)::jsonb,
    sqlc.narg(tax_calculation_id)::text, sqlc.narg(tax_address)::jsonb, sqlc.arg(tax_exempt)::text, sqlc.narg(customer_tax_id)::jsonb,
    sqlc.arg(total)::bigint,
    sqlc.narg(discount_id)::uuid, sqlc.narg(discount_code_id)::uuid, sqlc.narg(discount_snapshot)::jsonb, sqlc.arg(number)::bigint, sqlc.arg(now)::timestamptz,
    sqlc.arg(subscription_id)::uuid, sqlc.arg(period_starts_at)::timestamptz, sqlc.arg(period_ends_at)::timestamptz,
    sqlc.arg(due_at)::timestamptz, sqlc.arg(now)::timestamptz, sqlc.arg(now)::timestamptz, 'renewal',
    (SELECT s.checkout_session_id FROM billing.subscriptions s
     WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid AND s.id = sqlc.arg(subscription_id)::uuid),
    0, 0, sqlc.arg(collection_method)::text
)
ON CONFLICT (merchant_id, subscription_id, period_starts_at) WHERE origin = 'subscription' AND collection_owner = 'engine' AND subscription_bill_kind = 'renewal' DO NOTHING;

-- name: GetRenewalInvoice :one
SELECT * FROM billing.invoices
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND origin = 'subscription' AND collection_owner = 'engine' AND subscription_bill_kind = 'renewal'
  AND subscription_id = sqlc.arg(subscription_id)::uuid AND period_starts_at = sqlc.arg(period_starts_at)::timestamptz;

-- name: VoidRenewalInvoice :execrows
-- A live renewal its subscription's end left unowed. A payment that landed
-- anyway stays on it (refunded).
UPDATE billing.invoices
SET status = 'void', voided_at = sqlc.arg(now)::timestamptz, updated_at = sqlc.arg(now)::timestamptz,
    next_collection_attempt_at = NULL, dunning_wait = NULL, dunning_ends_at = NULL,
    payment_id = sqlc.narg(payment_id)::uuid,
    payment_status = CASE WHEN sqlc.narg(payment_id)::uuid IS NULL THEN 'requires_payment_method' ELSE 'succeeded' END
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid
  AND origin = 'subscription' AND status = 'open';

-- name: GetOpenRenewalInvoice :one
-- The subscription's unpaid renewal, if any.
SELECT * FROM billing.invoices
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND origin = 'subscription' AND collection_owner = 'engine' AND subscription_bill_kind = 'renewal'
  AND subscription_id = sqlc.arg(subscription_id)::uuid AND status = 'open'
ORDER BY period_starts_at DESC
LIMIT 1;

-- name: HasOpenNMIScheduleRenewalInvoice :one
-- Reports whether an open nmi_schedule renewal invoice exists for the subscription.
SELECT EXISTS (
    SELECT 1 FROM billing.invoices
    WHERE merchant_id = sqlc.arg(merchant_id)::uuid
      AND origin = 'subscription'
      AND collection_owner = 'nmi_schedule'
      AND subscription_bill_kind = 'renewal'
      AND subscription_id = sqlc.arg(subscription_id)::uuid
      AND status = 'open'
)::boolean;

-- name: GetAcceptedUpgradeInvoiceBySourceKey :one
-- The paid accepted_upgrade adjustment invoice recorded for a customer-scoped
-- idempotency key, used to replay zero-charge immediate upgrades idempotently.
SELECT * FROM billing.invoices
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND origin = 'subscription'
  AND subscription_bill_kind = 'adjustment'
  AND source_kind = 'accepted_upgrade'
  AND source_key = sqlc.arg(source_key)::text
ORDER BY created_at DESC, id DESC
LIMIT 1;

-- name: CreateInvoiceLine :exec
INSERT INTO billing.invoice_lines (
    merchant_id, id, invoice_id, customer_id, "position", price_id, product_id, description,
    quantity, unit_amount, amount, discount_amount, tax_amount, tax_inclusive_amount, ownership, claim_key, billing_interval_hours, billing_interval_months,
    access_duration_hours, provider_access_default, credit_grant, created_at
) VALUES (
    sqlc.arg(merchant_id)::uuid, sqlc.arg(id)::uuid, sqlc.arg(invoice_id)::uuid, sqlc.arg(customer_id)::uuid,
    sqlc.arg(position)::int, sqlc.arg(price_id)::uuid, sqlc.arg(product_id)::uuid, sqlc.arg(description)::text,
    sqlc.narg(quantity)::int, sqlc.arg(unit_amount)::bigint, sqlc.arg(amount)::bigint, sqlc.arg(discount_amount)::bigint,
    sqlc.arg(tax_amount)::bigint, sqlc.arg(tax_inclusive_amount)::bigint, sqlc.arg(ownership)::text,
    sqlc.narg(claim_key)::text, sqlc.narg(billing_interval_hours)::int, sqlc.narg(billing_interval_months)::int, sqlc.narg(access_duration_hours)::int, sqlc.arg(provider_access_default)::boolean,
    sqlc.narg(credit_grant)::jsonb, sqlc.arg(now)::timestamptz
);

-- name: GetInvoice :one
SELECT * FROM billing.invoices
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid;

-- name: LockInvoice :one
-- No key update: a bill's deferred check of the checkout it names (KEY
-- SHARE) never waits on it.
SELECT * FROM billing.invoices
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid
FOR NO KEY UPDATE;

-- name: GetInvoiceByIdempotencyKey :one
-- The invoice a scoped create key made: unique per merchant, whichever customer
-- it was for.
SELECT * FROM billing.invoices
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND idempotency_key = sqlc.arg(idempotency_key)::text;

-- name: ListInvoicesPage :many
-- One page of invoices, newest first by due date (falling back to creation
-- date when undated); every filter is optional. price_id names invoices with a
-- line on that price; overdue_at the open ones due before it.
SELECT o.* FROM billing.invoices o
WHERE o.merchant_id = sqlc.arg(merchant_id)::uuid
  AND (sqlc.narg(customer_id)::uuid IS NULL OR o.customer_id = sqlc.narg(customer_id)::uuid)
  AND (sqlc.narg(status)::text IS NULL OR o.status = sqlc.narg(status)::text)
  AND (sqlc.narg(origin)::text IS NULL OR o.origin = sqlc.narg(origin)::text)
  AND (NOT sqlc.arg(imported)::boolean OR starts_with(o.source_kind, 'import_'))
  AND (NOT sqlc.arg(exclude_merchant_drafts)::boolean OR NOT (o.origin = 'merchant' AND o.status = 'draft'))
  AND (sqlc.narg(subscription_id)::uuid IS NULL OR o.subscription_id = sqlc.narg(subscription_id)::uuid)
  AND (sqlc.narg(overdue_at)::timestamptz IS NULL OR (o.status = 'open' AND o.payment_status <> 'processing' AND o.due_at < sqlc.narg(overdue_at)::timestamptz))
  AND (sqlc.narg(price_id)::uuid IS NULL OR EXISTS (
        SELECT 1 FROM billing.invoice_lines l
        WHERE l.merchant_id = o.merchant_id AND l.invoice_id = o.id AND l.price_id = sqlc.narg(price_id)::uuid))
  AND (sqlc.narg(after_created_at)::timestamptz IS NULL
       OR (COALESCE(o.due_at, o.created_at), o.id) < (sqlc.narg(after_created_at)::timestamptz, sqlc.narg(after_id)::uuid))
ORDER BY COALESCE(o.due_at, o.created_at) DESC, o.id DESC
LIMIT sqlc.arg(row_limit)::int;

-- name: ListInvoicesByIDs :many
-- The merchant's named invoices, newest first.
SELECT * FROM billing.invoices
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = ANY(sqlc.arg(ids)::uuid[])
  AND (NOT sqlc.arg(exclude_merchant_drafts)::boolean OR NOT (origin = 'merchant' AND status = 'draft'))
ORDER BY COALESCE(due_at, created_at) DESC, id DESC;

-- name: GetInvoiceLine :one
SELECT * FROM billing.invoice_lines
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid;

-- name: GetInvoiceLineBySubscription :one
-- The line of invoice that produced a subscription; its renewal invoices' lines
-- name it too.
SELECT * FROM billing.invoice_lines
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND invoice_id = sqlc.arg(invoice_id)::uuid
  AND subscription_id = sqlc.arg(subscription_id)::uuid;

-- name: ListInvoiceLines :many
SELECT * FROM billing.invoice_lines
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND invoice_id = ANY(sqlc.arg(invoice_ids)::uuid[])
ORDER BY invoice_id, "position";

-- name: SetInvoiceLineProduced :exec
UPDATE billing.invoice_lines
SET subscription_id = COALESCE(sqlc.narg(subscription_id)::uuid, subscription_id),
    subscription_item_id = COALESCE(
        sqlc.narg(subscription_item_id)::uuid,
        subscription_item_id,
        CASE WHEN sqlc.narg(subscription_id)::uuid IS NOT NULL THEN (
            SELECT i.id FROM billing.subscription_items i
            WHERE i.merchant_id = sqlc.arg(merchant_id)::uuid
              AND i.subscription_id = sqlc.narg(subscription_id)::uuid
              AND i.is_primary AND i.removed_at IS NULL
        ) END
    ),
    product_access_id = COALESCE(sqlc.narg(product_access_id)::uuid, product_access_id)
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid;

-- An invoice whose one line is a subscription: its payment is that
-- subscription's first, so refunds and disputes of it reach the subscription.
-- name: SetPaymentSubscription :exec
UPDATE billing.payments SET subscription_id = sqlc.arg(subscription_id)::uuid
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid AND subscription_id IS NULL AND deleted_at IS NULL;

-- A collection starts on an open invoice: one that takes payment, or awaits
-- the customer's action on a collection that has since ended.
-- Admission is durable before provider execution: a lost process must not make
-- potentially billable work look like a cart that still needs a payment method.
-- name: StartInvoiceCollection :execrows
UPDATE billing.invoices
SET payment_status = 'processing', collection_id = sqlc.arg(operation_id)::uuid, collection_action_id = NULL,
    payment_method_id = sqlc.narg(payment_method_id)::uuid,
    psp_id = sqlc.arg(psp_id)::uuid, last_payment_error = NULL, updated_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid AND status = 'open' AND payment_status <> 'processing'
  AND NOT EXISTS (
      SELECT 1 FROM billing.actions a
      WHERE a.merchant_id = billing.invoices.merchant_id
        AND a.invoice_id = billing.invoices.id
        AND a.collection_bound_at IS NOT NULL
        AND a.status IN ('pending', 'in_flight', 'unknown_needs_verify', 'failed_retryable')
  );

-- name: StartInvoiceActionCollection :execrows
UPDATE billing.invoices
SET payment_status = 'processing', collection_id = NULL, collection_action_id = sqlc.arg(operation_id)::uuid,
    payment_method_id = sqlc.narg(payment_method_id)::uuid,
    psp_id = sqlc.arg(psp_id)::uuid, last_payment_error = NULL, updated_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid AND status = 'open' AND payment_status <> 'processing'
  AND NOT EXISTS (
      SELECT 1 FROM billing.payment_collections pc
      WHERE pc.merchant_id = billing.invoices.merchant_id
        AND pc.invoice_id = billing.invoices.id
        AND pc.status = 'requires_action'
  );

-- name: AdvanceInvoiceActionCollection :execrows
-- Re-points a processing invoice atomically from a terminal prior failover hop
-- to the newly admitted next-hop action.
UPDATE billing.invoices
SET collection_action_id = sqlc.arg(operation_id)::uuid,
    psp_id = sqlc.arg(psp_id)::uuid,
    updated_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid
  AND status = 'open'
  AND payment_status = 'processing'
  AND collection_action_id = sqlc.arg(prev_operation_id)::uuid;

-- name: SetInvoicePending :execrows
-- The live collection awaits the customer (the invoice stays open) or the
-- provider (the payment is processing). Requires the invoice to still be in a
-- pending payment state and the named interactive collection or direct charge
-- action to still be live, so a stale inline writer never overwrites a
-- concurrent decline.
UPDATE billing.invoices
SET payment_status = sqlc.arg(payment_status)::text,
    updated_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid
  AND status = 'open'
  AND payment_status IN ('requires_action', 'processing')
  AND sqlc.arg(payment_status)::text IN ('requires_action', 'processing')
  AND (
      (
          collection_id = sqlc.arg(operation_id)::uuid
          AND EXISTS (
              SELECT 1 FROM billing.payment_collections c
              WHERE c.merchant_id = billing.invoices.merchant_id
                AND c.id = billing.invoices.collection_id
                AND c.status = 'requires_action'
          )
      )
      OR (
          collection_action_id = sqlc.arg(operation_id)::uuid
          AND EXISTS (
              SELECT 1 FROM billing.actions a
              WHERE a.merchant_id = billing.invoices.merchant_id
                AND a.id = billing.invoices.collection_action_id
                AND a.collection_bound_at IS NOT NULL
                AND a.status IN ('pending', 'in_flight', 'unknown_needs_verify', 'failed_retryable')
          )
      )
  );

-- name: SetInvoiceDeclined :execrows
UPDATE billing.invoices
SET status = 'open', payment_status = 'requires_payment_method', last_payment_error = sqlc.arg(last_payment_error)::jsonb,
    updated_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid
  AND (collection_id = sqlc.arg(operation_id)::uuid OR collection_action_id = sqlc.arg(operation_id)::uuid)
  AND status = 'open';

-- name: SetInvoicePaymentMethod :execrows
-- The card a new card's charge saved, once it exists.
UPDATE billing.invoices
SET payment_method_id = sqlc.arg(payment_method_id)::uuid, updated_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid;

-- name: SetInvoicePaid :execrows
-- Paid, preserving the number assigned when finalized; its dunning schedule
-- ends and the counts stay as evidence.
UPDATE billing.invoices
SET status = 'paid', payment_status = 'succeeded', payment_id = sqlc.narg(payment_id)::uuid,
    completed_at = COALESCE(
        (SELECT LEAST(p.occurred_at, sqlc.arg(now)::timestamptz)
         FROM billing.payments p
         WHERE p.merchant_id = billing.invoices.merchant_id AND p.id = sqlc.narg(payment_id)::uuid),
        sqlc.arg(now)::timestamptz
    ),
    last_payment_error = NULL,
    next_collection_attempt_at = NULL, dunning_wait = NULL, dunning_ends_at = NULL, updated_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid AND status NOT IN ('draft', 'paid', 'void');

-- name: SetInvoiceLatePayment :execrows
-- Money moved on a void invoice: the payment is recorded, the invoice stays
-- void and the payment is refunded.
UPDATE billing.invoices
SET payment_id = sqlc.arg(payment_id)::uuid, payment_status = 'succeeded', updated_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid
  AND status = 'void' AND payment_id IS NULL;

-- name: VoidOwnedInvoice :execrows
-- A payment settled a bill whose every line its customer owned by then: the
-- bill closes void holding that payment, which is refunded.
UPDATE billing.invoices
SET status = 'void', payment_status = 'succeeded', payment_id = sqlc.arg(payment_id)::uuid,
    next_collection_attempt_at = NULL, dunning_wait = NULL, dunning_ends_at = NULL,
    voided_at = sqlc.arg(now)::timestamptz, updated_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid
  AND collection_owner = 'engine' AND status = 'open' AND payment_id IS NULL;

-- name: VoidInvoice :execrows
-- Void, its dunning schedule ends; the counts stay as evidence. An invoice with
-- issued credit notes cannot be voided (credit notes require an open, paid, or
-- uncollectible invoice).
UPDATE billing.invoices
SET status = 'void', payment_status = 'requires_payment_method', voided_at = sqlc.arg(now)::timestamptz,
    next_collection_attempt_at = NULL, dunning_wait = NULL, dunning_ends_at = NULL,
    updated_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid
  AND collection_owner = 'engine' AND status = 'open' AND payment_status <> 'processing'
  AND credited_amount = 0
  AND NOT EXISTS (
      SELECT 1 FROM billing.credit_notes cn
      WHERE cn.merchant_id = billing.invoices.merchant_id AND cn.invoice_id = billing.invoices.id
  );

-- name: ListCheckoutExpiryMerchants :many
-- The expiry's work queue: merchants with an open checkout session, or an
-- invoice's collection waiting on its customer, past its expiry, in id order
-- after a cursor.
SELECT merchant_id FROM (
    SELECT merchant_id FROM billing.checkout_sessions
    WHERE status = 'open' AND payment_status <> 'processing' AND expires_at <= sqlc.arg(now)::timestamptz
      AND merchant_id > sqlc.arg(after_merchant_id)::uuid
    UNION
    SELECT merchant_id FROM billing.payment_collections
    WHERE status = 'requires_action' AND expires_at < sqlc.arg(now)::timestamptz
      AND (collection_type = 'stripe_checkout' OR (checkout_session_id IS NULL AND collection_type <> 'solana_pay'))
      AND merchant_id > sqlc.arg(after_merchant_id)::uuid
) due
ORDER BY merchant_id
LIMIT sqlc.arg(merchant_limit)::int;

-- name: NextInvoiceNumber :one
-- The merchant's next invoice number, taken under its sequence row's lock,
-- which the transaction holds until it ends: numbers follow one another in
-- commit order, and a rollback takes none. Its caller holds the invoice
-- customer's spend lock (LockCustomerForSpend) first, as every caller does.
INSERT INTO billing.merchant_document_sequences AS s (merchant_id, doc_kind, next_number)
VALUES (sqlc.arg(merchant_id)::uuid, 'invoice', 2)
ON CONFLICT (merchant_id, doc_kind) DO UPDATE SET next_number = s.next_number + 1
RETURNING (s.next_number - 1)::bigint AS number;

-- name: ReturnInvoiceNumber :execrows
-- Gives back the number this transaction took and used for nothing. It still
-- holds the sequence row, so next_number is one past the number issued.
UPDATE billing.merchant_document_sequences
SET next_number = next_number - 1
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND doc_kind = 'invoice'
  AND next_number = sqlc.arg(number)::bigint + 1
  AND next_number > 1;

-- name: ListOwnershipHolders :many
-- What holds the given products or tier groups for a customer: a live
-- subscription (primary product or live subscription_items; a canceled one
-- while paid through or while its provider may still bill), purchased access
-- until it ends, a grant that never ends, and a payment in progress (any live
-- processing collection unconditionally, or a requires_action collection
-- started after since and still unexpired) of another open checkout session or
-- bill buying one of the claim keys. Under the customer lock it is current.
SELECT 'subscription'::text AS holder_type, s.id AS holder_id, s.product_id, COALESCE(s.tier_group, sp.tier_group) AS tier_group,
       NULL::text AS claim_key, s.status
FROM billing.subscriptions s
LEFT JOIN billing.products sp ON sp.merchant_id = s.merchant_id AND sp.id = s.product_id
WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid AND s.customer_id = sqlc.arg(customer_id)::uuid
  AND s.deleted_at IS NULL
  AND (s.product_id = ANY(sqlc.arg(product_ids)::uuid[]) OR COALESCE(s.tier_group, sp.tier_group) = ANY(sqlc.arg(tier_groups)::text[]))
  AND (s.status <> 'ended' OR s.current_period_ends_at > sqlc.arg(now)::timestamptz OR s.deletion_scheduled_at IS NOT NULL)
UNION ALL
SELECT 'subscription'::text AS holder_type, s.id AS holder_id, si.product_id, COALESCE(si.tier_group, ip.tier_group) AS tier_group,
       NULL::text AS claim_key, s.status
FROM billing.subscription_items si
JOIN billing.subscriptions s ON s.merchant_id = si.merchant_id AND s.id = si.subscription_id
LEFT JOIN billing.products ip ON ip.merchant_id = si.merchant_id AND ip.id = si.product_id
WHERE si.merchant_id = sqlc.arg(merchant_id)::uuid AND si.customer_id = sqlc.arg(customer_id)::uuid
  AND NOT si.is_primary AND si.removed_at IS NULL
  AND s.deleted_at IS NULL
  AND (si.product_id = ANY(sqlc.arg(product_ids)::uuid[]) OR COALESCE(si.tier_group, ip.tier_group) = ANY(sqlc.arg(tier_groups)::text[]))
  AND (s.status <> 'ended' OR s.current_period_ends_at > sqlc.arg(now)::timestamptz OR s.deletion_scheduled_at IS NOT NULL)
UNION ALL
SELECT 'product_access'::text, a.id, a.product_id, p.tier_group, NULL::text, 'active'::text
FROM billing.product_access a
JOIN billing.products p ON p.merchant_id = a.merchant_id AND p.id = a.product_id
WHERE a.merchant_id = sqlc.arg(merchant_id)::uuid AND a.customer_id = sqlc.arg(customer_id)::uuid
  AND a.revoked_at IS NULL AND a.deleted_at IS NULL
  AND (a.product_id = ANY(sqlc.arg(product_ids)::uuid[]) OR p.tier_group = ANY(sqlc.arg(tier_groups)::text[]))
  AND (a.source_type = 'purchase' AND (a.ends_at IS NULL OR a.ends_at > sqlc.arg(now)::timestamptz)
       OR a.source_type = 'grant' AND a.ends_at IS NULL AND a.starts_at <= sqlc.arg(now)::timestamptz)
UNION ALL
SELECT 'checkout_session'::text, cs.id, l.product_id, NULL::text, l.claim_key, ca.status
FROM billing.payment_collections ca
JOIN billing.checkout_sessions cs ON cs.merchant_id = ca.merchant_id AND cs.id = ca.checkout_session_id AND cs.status = 'open'
JOIN billing.checkout_session_lines l ON l.merchant_id = ca.merchant_id AND l.checkout_session_id = ca.checkout_session_id
WHERE ca.merchant_id = sqlc.arg(merchant_id)::uuid AND ca.customer_id = sqlc.arg(customer_id)::uuid
  AND ca.status = 'requires_action'
  AND ca.bound_at > sqlc.arg(since)::timestamptz
  AND ca.expires_at > sqlc.arg(now)::timestamptz
  AND cs.expires_at > sqlc.arg(now)::timestamptz
  AND ca.checkout_session_id <> sqlc.arg(except_id)::uuid
  AND l.claim_key = ANY(sqlc.arg(claim_keys)::text[])
UNION ALL
SELECT 'checkout_session'::text, cs.id, l.product_id, NULL::text, l.claim_key, 'processing'::text
FROM billing.actions a
JOIN billing.checkout_sessions cs ON cs.merchant_id = a.merchant_id AND cs.id = a.checkout_session_id AND cs.status = 'open'
JOIN billing.checkout_session_lines l ON l.merchant_id = a.merchant_id AND l.checkout_session_id = a.checkout_session_id
WHERE a.merchant_id = sqlc.arg(merchant_id)::uuid AND a.customer_id = sqlc.arg(customer_id)::uuid
  AND a.collection_bound_at IS NOT NULL
  AND a.status IN ('pending', 'in_flight', 'unknown_needs_verify', 'failed_retryable')
  AND a.checkout_session_id <> sqlc.arg(except_id)::uuid
  AND l.claim_key = ANY(sqlc.arg(claim_keys)::text[])
UNION ALL
SELECT 'invoice'::text, i.id, l.product_id, NULL::text, l.claim_key, ca.status
FROM billing.payment_collections ca
JOIN billing.invoices i ON i.merchant_id = ca.merchant_id AND i.id = ca.invoice_id AND i.origin = 'merchant' AND i.status = 'open'
JOIN billing.invoice_lines l ON l.merchant_id = ca.merchant_id AND l.invoice_id = ca.invoice_id
WHERE ca.merchant_id = sqlc.arg(merchant_id)::uuid AND ca.customer_id = sqlc.arg(customer_id)::uuid
  AND ca.status = 'requires_action'
  AND ca.bound_at > sqlc.arg(since)::timestamptz
  AND ca.expires_at > sqlc.arg(now)::timestamptz
  AND ca.invoice_id <> sqlc.arg(except_id)::uuid
  AND l.claim_key = ANY(sqlc.arg(claim_keys)::text[])
UNION ALL
SELECT 'invoice'::text, i.id, l.product_id, NULL::text, l.claim_key, 'processing'::text
FROM billing.actions a
JOIN billing.invoices i ON i.merchant_id = a.merchant_id AND i.id = a.invoice_id AND i.origin = 'merchant' AND i.status = 'open'
JOIN billing.invoice_lines l ON l.merchant_id = a.merchant_id AND l.invoice_id = a.invoice_id
WHERE a.merchant_id = sqlc.arg(merchant_id)::uuid AND a.customer_id = sqlc.arg(customer_id)::uuid
  AND a.collection_bound_at IS NOT NULL
  AND a.status IN ('pending', 'in_flight', 'unknown_needs_verify', 'failed_retryable')
  AND a.invoice_id <> sqlc.arg(except_id)::uuid
  AND l.claim_key = ANY(sqlc.arg(claim_keys)::text[]);

-- name: VoidPassedOverRenewals :many
-- A subscription's open renewal bills of cycles before due, which collection
-- passed over unbilled when it resumed after a pause: none is owed.
UPDATE billing.invoices
SET status = 'void', voided_at = sqlc.arg(now)::timestamptz, updated_at = sqlc.arg(now)::timestamptz, payment_status = 'requires_payment_method',
    next_collection_attempt_at = NULL, dunning_wait = NULL, dunning_ends_at = NULL
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND subscription_id = sqlc.arg(subscription_id)::uuid
  AND origin = 'subscription' AND subscription_bill_kind = 'renewal' AND status = 'open' AND payment_status <> 'processing'
  AND period_starts_at < sqlc.arg(due)::timestamptz
RETURNING id, customer_id, total, credited_amount, currency, number, voided_at, tax_provider, external_tax_transaction_id;

-- name: VoidEndedRenewalInvoices :many
-- A canceled or deleted subscription's open engine renewal invoices are void
-- (renewals.VoidEnded tells the host of each).
UPDATE billing.invoices o
SET status = 'void', payment_status = 'requires_payment_method', voided_at = sqlc.arg(now)::timestamptz, updated_at = sqlc.arg(now)::timestamptz,
    next_collection_attempt_at = NULL, dunning_wait = NULL, dunning_ends_at = NULL,
    dunning_retry_reason = NULL, dunning_scheduled_window = NULL
WHERE o.merchant_id = sqlc.arg(merchant_id)::uuid AND o.subscription_id = sqlc.arg(subscription_id)::uuid
  AND o.origin = 'subscription' AND o.collection_owner = 'engine' AND o.status = 'open' AND o.payment_status <> 'processing'
RETURNING o.id, o.customer_id, o.total, o.credited_amount, o.currency, o.number, o.voided_at, o.tax_provider, o.external_tax_transaction_id;

-- name: RepointRenewalInvoices :exec
-- A subscription moved to another PSP: its open engine renewal invoices on the
-- old one follow it, but one whose collection is live, which finishes there
-- (renewals.Repoint).
UPDATE billing.invoices o
SET psp_id = sqlc.arg(to_psp_id)::uuid, updated_at = now()
WHERE o.merchant_id = sqlc.arg(merchant_id)::uuid AND o.subscription_id = sqlc.arg(subscription_id)::uuid
  AND o.origin = 'subscription' AND o.collection_owner = 'engine' AND o.subscription_bill_kind = 'renewal'
  AND o.status = 'open' AND o.payment_status = 'requires_payment_method' AND o.psp_id = sqlc.arg(from_psp_id)::uuid;

-- name: VoidCustomerPaymentBill :one
UPDATE billing.invoices
SET status = 'void', voided_at = sqlc.arg(now)::timestamptz, updated_at = sqlc.arg(now)::timestamptz,
    completed_at = NULL, payment_id = NULL, payment_status = 'requires_payment_method'
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid
  AND payment_id = sqlc.narg(payment_id)::uuid AND status = 'paid' AND subscription_id IS NULL
  AND source_kind = sqlc.arg(source_kind)::text AND source_key = sqlc.arg(source_key)::text
RETURNING *;

-- name: MoveCustomerPaymentBillPayments :many
UPDATE billing.payments
SET invoice_id = sqlc.narg(invoice_id)::uuid, subscription_id = sqlc.narg(subscription_id)::uuid
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND invoice_id = sqlc.narg(old_invoice_id)::uuid
  AND (id = sqlc.arg(payment_id)::uuid OR refunded_payment_id = sqlc.arg(payment_id)::uuid)
  AND subscription_id IS NULL AND deleted_at IS NULL
RETURNING *;

-- name: MoveCustomerPaymentAttempt :exec
UPDATE billing.payment_attempts
SET invoice_id = sqlc.narg(invoice_id)::uuid, subscription_id = sqlc.narg(subscription_id)::uuid
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND invoice_id = sqlc.narg(old_invoice_id)::uuid
  AND payment_id = sqlc.narg(payment_id)::uuid AND subscription_id IS NULL;

-- name: ListStandaloneImportedCharges :many
SELECT p.id, p.transaction_id, p.amount, p.currency, p.occurred_at
FROM billing.payments p
JOIN billing.invoices i ON i.merchant_id = p.merchant_id AND i.id = p.invoice_id AND i.payment_id = p.id
WHERE p.merchant_id = sqlc.arg(merchant_id)::uuid AND p.psp_id = sqlc.arg(psp_id)::uuid
  AND p.customer_id = sqlc.arg(customer_id)::uuid AND p.subscription_id IS NULL
  AND p.amount > 0 AND p.reversal_kind IS NULL AND p.deleted_at IS NULL
  AND i.source_kind = 'import_payment' AND i.subscription_id IS NULL AND i.status = 'paid'
ORDER BY p.occurred_at, p.id;
