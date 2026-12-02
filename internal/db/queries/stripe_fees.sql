-- Stripe fee reads (billing.stripe_fee_reads): the Stripe charges, refunds and
-- disputes whose processor fees the general ledger has yet to read.

-- ListDueStripeFeeReads: the reads due now, across merchants, by the due
-- index, each with its PSP's account.
-- name: ListDueStripeFeeReads :many
SELECT r.merchant_id, r.psp_id, r.ref, r.kind, r.due_at, r.attempts, p.account_id
FROM billing.stripe_fee_reads r
JOIN billing.psps p ON p.merchant_id = r.merchant_id AND p.id = r.psp_id
WHERE r.due_at <= now()
ORDER BY r.due_at, r.merchant_id, r.psp_id, r.ref
LIMIT sqlc.arg(row_limit)::int;

-- DoneStripeFeeRead: a read whose fees posted, unless its object was queued
-- again since the read took it.
-- name: DoneStripeFeeRead :execrows
DELETE FROM billing.stripe_fee_reads
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND psp_id = sqlc.arg(psp_id)::uuid AND ref = sqlc.arg(ref)::text
  AND due_at = sqlc.arg(due_at)::timestamptz;

-- DeferStripeFeeRead: a read that failed waits, unless its object was queued
-- again since the read took it; at park_after failures it waits for its
-- finding (infinity). Answers the failures so far.
-- name: DeferStripeFeeRead :one
UPDATE billing.stripe_fee_reads
SET due_at = CASE WHEN attempts + 1 >= sqlc.arg(park_after)::int THEN 'infinity'::timestamptz
                  ELSE now() + make_interval(secs => sqlc.arg(wait_seconds)::double precision) END,
    attempts = attempts + 1, last_error = sqlc.arg(error)::text
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND psp_id = sqlc.arg(psp_id)::uuid AND ref = sqlc.arg(ref)::text
  AND due_at = sqlc.arg(due_at)::timestamptz
RETURNING attempts;

-- GetStripeInvoicePaymentLinks: the charge or payment intent an invoice
-- payment was linked to (LinkStripeInvoicePayment).
-- name: GetStripeInvoicePaymentLinks :one
SELECT COALESCE(metadata->>'stripe_charge_id', '')::text AS charge_id,
       COALESCE(metadata->>'stripe_payment_intent_id', '')::text AS payment_intent_id
FROM billing.payments
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND psp_id = sqlc.arg(psp_id)::uuid AND rail = 'stripe'
  AND transaction_id = sqlc.arg(transaction_id)::text AND deleted_at IS NULL
ORDER BY created_at DESC
LIMIT 1;

-- name: RequeueParkedStripeFeeReads :exec
-- A parked read (due at infinity) whose unread finding a person cleared is
-- read again now, its failures forgotten.
UPDATE billing.stripe_fee_reads r SET due_at = now(), attempts = 0, last_error = NULL
FROM unnest(sqlc.arg(psp_ids)::uuid[], sqlc.arg(refs)::text[]) AS k (psp_id, ref)
WHERE r.merchant_id = sqlc.arg(merchant_id)::uuid AND r.psp_id = k.psp_id AND r.ref = k.ref AND r.due_at = 'infinity';

-- name: QueueStripeFeeRead :exec
-- A Stripe charge or refund that settled through the rail is read for its
-- fees now, once.
INSERT INTO billing.stripe_fee_reads (merchant_id, psp_id, ref, kind, due_at)
VALUES (sqlc.arg(merchant_id)::uuid, sqlc.arg(psp_id)::uuid, sqlc.arg(ref)::text, sqlc.arg(kind)::text, now())
ON CONFLICT DO NOTHING;

-- name: QueueStripeDisputeFeeRead :exec
-- A Stripe dispute is read for its fees when recorded and again, failures
-- forgotten, whenever its status changes (fresh).
INSERT INTO billing.stripe_fee_reads AS r (merchant_id, psp_id, ref, kind, due_at)
VALUES (sqlc.arg(merchant_id)::uuid, sqlc.arg(psp_id)::uuid, sqlc.arg(ref)::text, 'dispute', now())
ON CONFLICT (merchant_id, psp_id, ref) DO UPDATE SET kind = 'dispute',
    due_at = CASE WHEN sqlc.arg(fresh)::boolean THEN now() ELSE r.due_at END,
    attempts = CASE WHEN sqlc.arg(fresh)::boolean THEN 0 ELSE r.attempts END,
    last_error = CASE WHEN sqlc.arg(fresh)::boolean THEN NULL ELSE r.last_error END;

-- name: InsertProcessorFee :exec
-- A fee a processor reported, once per balance transaction.
INSERT INTO billing.processor_fees (merchant_id, psp_id, balance_transaction, ref, kind, amount, currency, occurred_at)
VALUES (sqlc.arg(merchant_id)::uuid, sqlc.arg(psp_id)::uuid, sqlc.arg(balance_transaction)::text, sqlc.arg(ref)::text,
    sqlc.arg(kind)::text, sqlc.arg(amount)::bigint, sqlc.arg(currency)::text, sqlc.arg(occurred_at)::timestamptz)
ON CONFLICT DO NOTHING;
