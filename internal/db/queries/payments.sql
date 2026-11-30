-- billing.payments — immutable payment event log.
--
-- Inserts name the status; a zero purchased_at or created_at means now.

-- name: CreatePayment :execrows
INSERT INTO billing.payments (
    id, merchant_id, channel, rail, transaction_id, amount, list_amount, currency,
    status, subscription_id, refunded_payment_id, discount_code,
    discount_reason, discount_metadata,
    metadata, purchased_at, created_at, card_brand,
    card_last4, customer_id, psp_id,
    attempt_kind, failure_code, failure_reason, reversal_kind, token_type,
    money_movement, invoice_id, quantity, refund_reason, payment_method_id
) VALUES (
    sqlc.arg(id)::uuid, sqlc.arg(merchant_id)::uuid, sqlc.arg(channel)::text, sqlc.narg(rail)::text,
    sqlc.arg(transaction_id)::text, sqlc.arg(amount)::bigint, sqlc.arg(list_amount)::bigint,
    sqlc.arg(currency),
    sqlc.arg(status)::text,
    sqlc.narg(subscription_id), sqlc.narg(refunded_payment_id),
    sqlc.narg(discount_code), sqlc.narg(discount_reason),
    sqlc.narg(discount_metadata),
    sqlc.narg(metadata),
    COALESCE(NULLIF(sqlc.arg(purchased_at)::timestamptz, '0001-01-01 00:00:00+00'::timestamptz), now()),
    COALESCE(NULLIF(sqlc.arg(created_at)::timestamptz, '0001-01-01 00:00:00+00'::timestamptz), now()),
    sqlc.narg(card_brand), sqlc.narg(card_last4), sqlc.arg(customer_id),
    sqlc.narg(psp_id)::uuid,
    sqlc.narg(attempt_kind), sqlc.narg(failure_code), sqlc.narg(failure_reason), sqlc.narg(reversal_kind),
    sqlc.narg(token_type),
    sqlc.arg(money_movement)::text, sqlc.narg(invoice_id)::uuid, sqlc.narg(quantity)::int, sqlc.narg(refund_reason)::text, sqlc.narg(payment_method_id)::uuid
);

-- name: CreatePaymentIfNotExists :execrows
INSERT INTO billing.payments (
    id, merchant_id, channel, rail, transaction_id, amount, list_amount, currency,
    status, subscription_id, refunded_payment_id, discount_code,
    discount_reason, discount_metadata,
    metadata, purchased_at, created_at, card_brand,
    card_last4, customer_id, psp_id,
    attempt_kind, failure_code, failure_reason, reversal_kind, token_type,
    money_movement, invoice_id, quantity, refund_reason, payment_method_id
) VALUES (
    sqlc.arg(id)::uuid, sqlc.arg(merchant_id)::uuid, sqlc.arg(channel)::text, sqlc.narg(rail)::text,
    sqlc.arg(transaction_id)::text, sqlc.arg(amount)::bigint, sqlc.arg(list_amount)::bigint,
    sqlc.arg(currency),
    sqlc.arg(status)::text,
    sqlc.narg(subscription_id), sqlc.narg(refunded_payment_id),
    sqlc.narg(discount_code), sqlc.narg(discount_reason),
    sqlc.narg(discount_metadata),
    sqlc.narg(metadata),
    COALESCE(NULLIF(sqlc.arg(purchased_at)::timestamptz, '0001-01-01 00:00:00+00'::timestamptz), now()),
    COALESCE(NULLIF(sqlc.arg(created_at)::timestamptz, '0001-01-01 00:00:00+00'::timestamptz), now()),
    sqlc.narg(card_brand), sqlc.narg(card_last4), sqlc.arg(customer_id),
    sqlc.narg(psp_id)::uuid,
    sqlc.narg(attempt_kind), sqlc.narg(failure_code), sqlc.narg(failure_reason), sqlc.narg(reversal_kind),
    sqlc.narg(token_type),
    sqlc.arg(money_movement)::text, sqlc.narg(invoice_id)::uuid, sqlc.narg(quantity)::int, sqlc.narg(refund_reason)::text, sqlc.narg(payment_method_id)::uuid
)
ON CONFLICT DO NOTHING;

-- name: GetPaymentByID :one
SELECT * FROM billing.payments WHERE payments.merchant_id = sqlc.arg(merchant_id)::uuid AND id = $1
  AND deleted_at IS NULL;

-- name: ListRefundsForPayment :many
SELECT * FROM billing.payments
WHERE payments.merchant_id = sqlc.arg(merchant_id)::uuid AND refunded_payment_id = $1
  AND deleted_at IS NULL
ORDER BY created_at DESC;

-- name: ListPaymentsByCustomer :many
SELECT * FROM billing.payments purch
WHERE purch.merchant_id = sqlc.arg(merchant_id)::uuid
  AND purch.customer_id = sqlc.arg(customer_id)::uuid
  AND COALESCE(purch.metadata ->> 'nmi_subscription_order_id', '') = ''
  AND purch.deleted_at IS NULL
ORDER BY purch.purchased_at DESC;

-- name: GetPaymentByPSPTransactionID :one
SELECT * FROM billing.payments purch
WHERE purch.merchant_id = sqlc.arg(merchant_id)::uuid
  AND purch.psp_id IS NOT DISTINCT FROM sqlc.narg(psp_id)::uuid
  AND purch.channel = sqlc.arg(channel)::text AND purch.rail IS NOT DISTINCT FROM sqlc.narg(rail)::text
  AND purch.transaction_id = sqlc.arg(transaction_id)::text
  AND purch.deleted_at IS NULL;

-- name: ListPaymentCustomersByPSPTransactionIDs :many
-- The customers of the PSP's payments among these provider transactions
-- (GetPaymentByPSPTransactionID for many).
SELECT purch.transaction_id, purch.customer_id FROM billing.payments purch
WHERE purch.merchant_id = sqlc.arg(merchant_id)::uuid AND purch.psp_id = sqlc.arg(psp_id)::uuid
  AND purch.channel = sqlc.arg(channel)::text AND purch.rail = sqlc.arg(rail)::text
  AND purch.transaction_id = ANY(sqlc.arg(transaction_ids)::text[])
  AND purch.deleted_at IS NULL;

-- name: DeletePayment :execrows
DELETE FROM billing.payments WHERE payments.merchant_id = sqlc.arg(merchant_id)::uuid AND id = $1
  AND deleted_at IS NULL;

-- name: ListRefundRowsForTotal :many
SELECT amount, status FROM billing.payments
WHERE payments.merchant_id = sqlc.arg(merchant_id)::uuid AND refunded_payment_id = $1
  AND deleted_at IS NULL;

-- Customer history needs completed display totals, not pending refund reservations.
-- Scope ownership through the original charge before aggregating linked refunds.
-- name: GetPaymentRefundTotals :many
-- Completed reversals against each listed charge, net, including those outside
-- the page the charges came from: a won dispute gives back what its chargeback
-- took.
SELECT original.id AS payment_id, GREATEST(-sum(refund.amount::numeric), 0)::bigint AS amount_refunded
FROM billing.payments original
JOIN billing.payments refund ON refund.refunded_payment_id = original.id
    AND refund.merchant_id = sqlc.arg(merchant_id)::uuid
WHERE original.merchant_id = sqlc.arg(merchant_id)::uuid
    AND original.id = ANY(sqlc.arg(payment_ids)::uuid[])
    AND original.amount > 0 AND original.refunded_payment_id IS NULL
    AND original.deleted_at IS NULL AND refund.deleted_at IS NULL
    AND refund.status = 'succeeded'
GROUP BY original.id;

-- name: LinkRefundedPayment :execrows
UPDATE billing.payments
SET refunded_payment_id = $2
WHERE payments.merchant_id = sqlc.arg(merchant_id)::uuid AND id = $1 AND refunded_payment_id IS NULL
  AND deleted_at IS NULL;

-- name: GetRefundByAdminIdempotencyKey :one
SELECT * FROM billing.payments purch
WHERE purch.merchant_id = sqlc.arg(merchant_id)::uuid AND purch.refunded_payment_id = $1
  AND purch.metadata ->> 'admin_refund_idempotency_key' = sqlc.arg(idem_key)::text
  AND purch.deleted_at IS NULL
LIMIT 1;

-- name: RecordRefundProviderReceipt :exec
-- Capture the provider's exact success before retryable local finalization.
UPDATE billing.payments
SET metadata = COALESCE(metadata, '{}'::jsonb)
    || jsonb_build_object('provider_refund_id', sqlc.arg(provider_refund_id)::text)
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND id = sqlc.arg(reservation_id)::uuid
  AND status = 'pending'
  AND deleted_at IS NULL;

-- name: CompleteRefundReservation :execrows
-- The rail confirmed and named the reversal: the row records real (negative)
-- money movement, settled when the rail confirmed it.
UPDATE billing.payments
SET transaction_id = $2, status = 'succeeded', metadata = $3, money_movement = 'rail', purchased_at = sqlc.arg(settled_at)::timestamptz
WHERE payments.merchant_id = sqlc.arg(merchant_id)::uuid AND id = $1
  AND refunded_payment_id IS NOT NULL
  AND amount < 0
  AND status = 'pending'
  AND deleted_at IS NULL;

-- name: GetPaymentByNMISubscriptionOrder :one
SELECT * FROM billing.payments purch
WHERE purch.merchant_id = sqlc.arg(merchant_id)::uuid AND purch.psp_id = sqlc.arg(psp_id)::uuid
  AND purch.metadata ->> 'nmi_subscription_order_id' = sqlc.arg(order_id)::text
  AND purch.deleted_at IS NULL
LIMIT 1;

-- name: GetPaymentByStripeInvoice :one
SELECT * FROM billing.payments purch
WHERE purch.merchant_id = sqlc.arg(merchant_id)::uuid AND purch.psp_id = sqlc.arg(psp_id)::uuid
  AND purch.metadata ->> 'stripe_invoice_id' = sqlc.arg(invoice_id)::text
  AND purch.deleted_at IS NULL
LIMIT 1;

-- The attempt row becomes the real charge: it takes the rail's transaction id
-- and so declares money movement. The settlement trigger fires on this update.
-- name: CompleteProviderAttempt :execrows
UPDATE billing.payments
SET transaction_id = $2, status = 'succeeded', metadata = $3, money_movement = 'rail'
WHERE payments.merchant_id = sqlc.arg(merchant_id)::uuid AND id = $1
  AND amount > 0
  AND status = 'pending'
  AND deleted_at IS NULL;

-- Resolves a provider attempt row whose real payment is recorded separately
-- (NMI subscription purchase), so it never reads as stuck pending. It keeps its
-- synthetic transaction_id, is hidden from listings by the
-- nmi_subscription_order_id metadata key, and keeps money_movement = 'none':
-- the money moved on the real charge row, so no second settlement publishes.
-- name: CompleteProviderAttemptInPlace :execrows
UPDATE billing.payments
SET metadata = $2, status = 'succeeded', money_movement = 'none'
WHERE payments.merchant_id = sqlc.arg(merchant_id)::uuid AND id = $1
  AND amount > 0
  AND status = 'pending'
  AND deleted_at IS NULL;

-- name: GetLatestChargeBySubscriptionID :one
SELECT * FROM billing.payments purch
WHERE purch.merchant_id = sqlc.arg(merchant_id)::uuid AND purch.subscription_id = $1
  AND purch.amount > 0
  AND COALESCE(purch.status::text, 'succeeded') = 'succeeded'
  AND purch.deleted_at IS NULL
ORDER BY purch.purchased_at DESC
LIMIT 1;

-- name: GetSolanaPeriodPaidAmount :one
SELECT COALESCE(sum(p.amount), 0)::bigint AS amount
FROM billing.payments p
WHERE p.merchant_id = sqlc.arg(merchant_id)::uuid
  AND p.psp_id = sqlc.arg(psp_id)::uuid
  AND p.subscription_id = sqlc.arg(subscription_id)::uuid
  AND p.currency = sqlc.arg(currency)::text
  AND p.metadata ->> 'period_start' = sqlc.arg(period_start)::text
  AND p.channel = 'rail' AND p.rail = 'solana' AND p.money_movement = 'rail'
  AND p.status = 'succeeded' AND p.amount > 0
  AND p.refunded_payment_id IS NULL AND p.reversal_kind IS NULL
  AND p.deleted_at IS NULL;

-- name: GetPeriodChargedAndKept :one
-- What a subscription's charges for one paid period took, and what they keep
-- after their refunds, chargebacks and won disputes. A pending refund counts
-- as given back.
WITH charges AS (
    SELECT p.id, p.amount FROM billing.payments p
    WHERE p.merchant_id = sqlc.arg(merchant_id)::uuid
      AND p.subscription_id = sqlc.arg(subscription_id)::uuid
      AND p.currency = sqlc.arg(currency)::text
      AND p.metadata ->> 'period_start' = sqlc.arg(period_start)::text
      AND p.status IN ('succeeded', 'refunded') AND p.amount > 0
      AND p.refunded_payment_id IS NULL AND p.reversal_kind IS NULL
      AND p.deleted_at IS NULL
)
SELECT COALESCE((SELECT sum(c.amount) FROM charges c), 0)::bigint AS charged,
       GREATEST(COALESCE((SELECT sum(c.amount) FROM charges c), 0)
         + COALESCE((SELECT sum(r.amount) FROM billing.payments r JOIN charges c ON r.refunded_payment_id = c.id
                     WHERE r.merchant_id = sqlc.arg(merchant_id)::uuid
                       AND r.status IN ('succeeded', 'pending') AND r.deleted_at IS NULL), 0), 0)::bigint AS kept;

-- name: MarkPaymentFailed :exec
UPDATE billing.payments SET status = 'failed' WHERE payments.merchant_id = sqlc.arg(merchant_id)::uuid AND id = $1
  AND deleted_at IS NULL;

-- name: ListPaymentsPage :many
-- One page of payments, newest first, after a (created_at, id) cursor; every
-- filter is optional. kind is charge, refund, chargeback or dispute_reversal.
SELECT * FROM billing.payments p
WHERE p.merchant_id = sqlc.arg(merchant_id)::uuid
  AND COALESCE(p.metadata ->> 'nmi_subscription_order_id', '') = ''
  AND p.deleted_at IS NULL
  AND (sqlc.narg(customer_id)::uuid IS NULL OR p.customer_id = sqlc.narg(customer_id)::uuid)
  AND (sqlc.narg(subscription_id)::uuid IS NULL OR p.subscription_id = sqlc.narg(subscription_id)::uuid)
  AND (sqlc.narg(invoice_id)::uuid IS NULL OR p.invoice_id = sqlc.narg(invoice_id)::uuid)
  AND (sqlc.narg(rail)::text IS NULL OR p.rail = sqlc.narg(rail)::text)
  AND (sqlc.narg(transaction_id)::text IS NULL OR p.transaction_id = sqlc.narg(transaction_id)::text)
  AND (sqlc.narg(kind)::text IS NULL OR COALESCE(p.reversal_kind,
        CASE WHEN p.refunded_payment_id IS NOT NULL OR p.amount < 0 THEN 'refund' ELSE 'charge' END) = sqlc.narg(kind)::text)
  -- status is the wire's: a charge's succeeded reversals, net (a won
  -- dispute gives back its chargeback), make it partially_refunded or
  -- refunded.
  AND (sqlc.narg(status)::text IS NULL OR sqlc.narg(status)::text = CASE
        WHEN p.status <> 'succeeded' THEN p.status
        WHEN p.reversal_kind IS NOT NULL OR p.refunded_payment_id IS NOT NULL OR p.amount <= 0 THEN 'succeeded'
        ELSE (SELECT CASE WHEN GREATEST(-COALESCE(sum(r.amount::numeric), 0), 0) = 0 THEN 'succeeded'
                          WHEN -sum(r.amount::numeric) >= p.amount THEN 'refunded' ELSE 'partially_refunded' END
              FROM billing.payments r
              WHERE r.merchant_id = p.merchant_id AND r.refunded_payment_id = p.id AND r.status = 'succeeded' AND r.deleted_at IS NULL)
      END)
  AND (sqlc.narg(after_at)::timestamptz IS NULL
       OR (p.created_at, p.id) < (sqlc.narg(after_at)::timestamptz, sqlc.narg(after_id)::uuid))
ORDER BY p.created_at DESC, p.id DESC
LIMIT sqlc.arg(row_limit)::int;

-- name: ListPaymentsByIDs :many
SELECT * FROM billing.payments
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = ANY(sqlc.arg(ids)::uuid[]) AND deleted_at IS NULL
ORDER BY created_at DESC, id DESC;

-- name: MatchChargebackPayments :many
-- NMI chargeback reconciliation (webhooks/nmi.go): candidate charges
-- (subscription or one-time) matched by amount + card last4 within ±7d of the
-- chargeback date, preferring unreversed charges nearest its calendar day.
-- Match only one customer's unique best unreversed charge, or a sole reversed charge.
-- The batch names no currency: (currencies, amounts) is every registered
-- reading of its amount, and a charge matches in its own currency.
SELECT payment_id, payment_transaction_id, subscription_id, rail_subscription_id,
       user_id, amount, currency, purchased_at, card_last4,
       day_distance, unreversed, candidates, customer_candidates
FROM (
  SELECT p.id AS payment_id,
         p.transaction_id AS payment_transaction_id,
         p.subscription_id AS subscription_id,
         COALESCE(sub.rail_subscription_id, '')::text AS rail_subscription_id,
         p.customer_id::text AS user_id,
         p.amount AS amount,
         p.currency AS currency,
         p.purchased_at AS purchased_at,
         COALESCE(pm.card_last4, '')::text AS card_last4,
         CASE WHEN p.purchased_at < sqlc.arg(day_start)::timestamptz
                THEN EXTRACT(EPOCH FROM (sqlc.arg(day_start)::timestamptz - p.purchased_at))
              WHEN p.purchased_at >= sqlc.arg(day_end)::timestamptz
                THEN EXTRACT(EPOCH FROM (p.purchased_at - sqlc.arg(day_end)::timestamptz))
              ELSE 0 END::float8 AS day_distance,
         (p.amount - (SELECT GREATEST(-COALESCE(sum(r.amount::numeric), 0), 0)
                      FROM billing.payments r
                      WHERE r.merchant_id = p.merchant_id AND r.refunded_payment_id = p.id
                        AND r.deleted_at IS NULL AND r.status <> 'failed') > 0)::boolean AS unreversed,
         count(*) OVER () AS candidates,
         count(*) OVER (PARTITION BY p.customer_id) AS customer_candidates
  FROM billing.payments p
  LEFT JOIN billing.subscriptions sub ON sub.id = p.subscription_id
    AND sub.merchant_id = p.merchant_id AND sub.psp_id = p.psp_id
    AND sub.deleted_at IS NULL AND sub.rail::text = p.rail::text
  LEFT JOIN billing.payment_methods pm ON pm.merchant_id = sub.merchant_id
    AND pm.id = billing.subscription_payment_method_id(sub.merchant_id, sub.customer_id, sub.payment_method_id, sub.price_id, sub.rail, sub.collection_policy)
  -- A lateral probe, not EXISTS under OR, which plans as a hash of every merchant's cards.
  LEFT JOIN LATERAL (
    SELECT cpm.id FROM billing.payment_methods cpm
    WHERE p.subscription_id IS NULL
      AND cpm.merchant_id = p.merchant_id AND cpm.customer_id = p.customer_id AND cpm.psp_id = p.psp_id
      AND cpm.card_last4 = sqlc.arg(last4)::text
    LIMIT 1) customer_card ON true
  WHERE p.merchant_id = sqlc.arg(merchant_id)::uuid AND p.psp_id = sqlc.arg(psp_id)::uuid
    AND (p.subscription_id IS NULL OR sub.id IS NOT NULL)
    AND p.refunded_payment_id IS NULL
    AND p.deleted_at IS NULL
    AND p.rail = sqlc.arg(rail)::text
    AND p.amount > 0
    AND (p.currency, p.amount) IN (
      SELECT reading.currency, reading.amount
      FROM unnest(sqlc.arg(currencies)::text[], sqlc.arg(amounts)::bigint[]) AS reading(currency, amount))
    AND (pm.card_last4 = sqlc.arg(last4)::text
      OR RIGHT(regexp_replace(COALESCE(p.card_last4, ''), '[^0-9]', '', 'g'), 4) = sqlc.arg(last4)::text
      OR customer_card.id IS NOT NULL)
    AND p.purchased_at >= sqlc.arg(from_at)::timestamptz
    AND p.purchased_at <= sqlc.arg(to_at)::timestamptz
) candidates
ORDER BY unreversed DESC, day_distance ASC, purchased_at DESC
LIMIT 2;

-- name: SnapshotPaymentCards :exec
-- Fill a card snapshot onto Stripe payments, and the refunds of them, that
-- still lack one.
UPDATE billing.payments
SET card_brand = sqlc.arg(card_brand)::text,
    card_last4 = sqlc.arg(card_last4)::text
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND psp_id = sqlc.arg(psp_id)::uuid
  AND rail = 'stripe'
  AND (transaction_id = ANY(sqlc.arg(transaction_ids)::text[])
    OR refunded_payment_id IN (
      SELECT charge.id FROM billing.payments charge
      WHERE charge.merchant_id = sqlc.arg(merchant_id)::uuid AND charge.psp_id = sqlc.arg(psp_id)::uuid
        AND charge.rail = 'stripe'
        AND charge.transaction_id = ANY(sqlc.arg(transaction_ids)::text[])
        AND charge.deleted_at IS NULL))
  AND card_last4 IS NULL
  AND deleted_at IS NULL;

-- name: MergeStripePaymentMetadata :exec
UPDATE billing.payments
SET metadata = COALESCE(metadata, '{}'::jsonb) || sqlc.arg(patch)::jsonb
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND psp_id = sqlc.arg(psp_id)::uuid
  AND rail = 'stripe'
  AND transaction_id = sqlc.arg(transaction_id)
  AND deleted_at IS NULL;

-- name: GetStripeAliasCardSnapshot :one
SELECT card_brand, card_last4 FROM billing.payments
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND psp_id = sqlc.arg(psp_id)::uuid
  AND rail = 'stripe'
  AND transaction_id = ANY(sqlc.arg(transaction_ids)::text[])
  AND card_last4 IS NOT NULL
  AND deleted_at IS NULL
LIMIT 1;

-- name: LockPaymentForRefund :one
SELECT id FROM billing.payments
WHERE merchant_id=sqlc.arg(merchant_id)::uuid AND id=sqlc.arg(payment_id)::uuid
  AND deleted_at IS NULL
FOR UPDATE;

-- The newest positive completed sale on a subscription.
-- name: GetLatestPaidPaymentIDForSubscription :one
SELECT id FROM billing.payments
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND subscription_id = sqlc.arg(subscription_id)::uuid
  AND status = 'succeeded' AND deleted_at IS NULL AND reversal_kind IS NULL AND amount > 0
ORDER BY purchased_at DESC, id DESC
LIMIT 1;

-- name: LockAdminRefund :exec
SELECT pg_advisory_xact_lock(sqlc.arg(lock_key)::bigint);
