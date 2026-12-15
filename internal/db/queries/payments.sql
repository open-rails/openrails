-- billing.payments: money that moved. A charge is written once it settled
-- (status NULL); a reversal names its status. A zero created_at means now.

-- name: CreatePayment :execrows
INSERT INTO billing.payments (
    id, merchant_id, channel, rail, transaction_id, amount, currency,
    status, subscription_id, refunded_payment_id, metadata, occurred_at, created_at,
    card_brand, card_last4, customer_id, psp_id, reversal_kind, token_type,
    invoice_id, checkout_session_id, refund_reason, payment_method_id, tax_reversed_amount, chargeback_payment_id
) VALUES (
    sqlc.arg(id)::uuid, sqlc.arg(merchant_id)::uuid, sqlc.arg(channel)::text, sqlc.narg(rail)::text,
    sqlc.arg(transaction_id)::text, sqlc.arg(amount)::bigint, sqlc.arg(currency),
    sqlc.narg(status)::text, sqlc.narg(subscription_id), sqlc.narg(refunded_payment_id),
    sqlc.narg(metadata),
    sqlc.arg(occurred_at)::timestamptz,
    COALESCE(NULLIF(sqlc.arg(created_at)::timestamptz, '0001-01-01 00:00:00+00'::timestamptz), now()),
    sqlc.narg(card_brand), sqlc.narg(card_last4), sqlc.arg(customer_id),
    sqlc.narg(psp_id)::uuid, sqlc.narg(reversal_kind), sqlc.narg(token_type),
    sqlc.narg(invoice_id)::uuid, sqlc.narg(checkout_session_id)::uuid, sqlc.narg(refund_reason)::text, sqlc.narg(payment_method_id)::uuid,
    sqlc.narg(tax_reversed_amount)::bigint, sqlc.narg(chargeback_payment_id)::uuid
);

-- name: CreatePaymentIfNotExists :execrows
INSERT INTO billing.payments (
    id, merchant_id, channel, rail, transaction_id, amount, currency,
    status, subscription_id, refunded_payment_id, metadata, occurred_at, created_at,
    card_brand, card_last4, customer_id, psp_id, reversal_kind, token_type,
    invoice_id, checkout_session_id, refund_reason, payment_method_id, tax_reversed_amount, chargeback_payment_id
) VALUES (
    sqlc.arg(id)::uuid, sqlc.arg(merchant_id)::uuid, sqlc.arg(channel)::text, sqlc.narg(rail)::text,
    sqlc.arg(transaction_id)::text, sqlc.arg(amount)::bigint, sqlc.arg(currency),
    sqlc.narg(status)::text, sqlc.narg(subscription_id), sqlc.narg(refunded_payment_id),
    sqlc.narg(metadata),
    sqlc.arg(occurred_at)::timestamptz,
    COALESCE(NULLIF(sqlc.arg(created_at)::timestamptz, '0001-01-01 00:00:00+00'::timestamptz), now()),
    sqlc.narg(card_brand), sqlc.narg(card_last4), sqlc.arg(customer_id),
    sqlc.narg(psp_id)::uuid, sqlc.narg(reversal_kind), sqlc.narg(token_type),
    sqlc.narg(invoice_id)::uuid, sqlc.narg(checkout_session_id)::uuid, sqlc.narg(refund_reason)::text, sqlc.narg(payment_method_id)::uuid,
    sqlc.narg(tax_reversed_amount)::bigint, sqlc.narg(chargeback_payment_id)::uuid
)
ON CONFLICT DO NOTHING;

-- name: GetPaymentByID :one
SELECT * FROM billing.payments WHERE payments.merchant_id = sqlc.arg(merchant_id)::uuid AND id = $1
  AND deleted_at IS NULL;

-- name: GetRenewalAfterRefund :one
WITH renewal AS (
    SELECT p.id, p.amount, p.currency, p.psp_id, p.merchant_id, p.subscription_id, p.occurred_at, p.created_at
    FROM billing.payments p
    JOIN billing.invoices i ON i.merchant_id = p.merchant_id AND i.id = p.invoice_id AND i.subscription_id = p.subscription_id
    WHERE p.merchant_id = sqlc.arg(merchant_id)::uuid AND p.subscription_id = sqlc.arg(subscription_id)::uuid
      AND i.period_ends_at > sqlc.arg(previous_period_ends_at)::timestamptz
      AND i.subscription_bill_kind IS DISTINCT FROM 'adjustment'
      AND p.refunded_payment_id IS NULL AND p.amount > 0 AND p.deleted_at IS NULL
    ORDER BY p.occurred_at DESC, p.created_at DESC, p.id DESC
    LIMIT 1
)
SELECT renewal.id, renewal.amount, renewal.currency, renewal.psp_id, previous.id AS refunded_payment_id
FROM renewal
CROSS JOIN LATERAL (
    SELECT p.id, p.amount
    FROM billing.payments p
    WHERE p.merchant_id = renewal.merchant_id AND p.subscription_id = renewal.subscription_id
      AND p.refunded_payment_id IS NULL AND p.amount > 0 AND p.deleted_at IS NULL
      AND NOT EXISTS (
          SELECT 1 FROM billing.invoices pi
          WHERE pi.merchant_id = p.merchant_id AND pi.id = p.invoice_id
            AND pi.subscription_bill_kind = 'adjustment')
      AND (p.occurred_at, p.created_at, p.id) < (renewal.occurred_at, renewal.created_at, renewal.id)
    ORDER BY p.occurred_at DESC, p.created_at DESC, p.id DESC
    LIMIT 1
) previous
WHERE previous.amount <= (
    SELECT -sum(r.amount)
    FROM billing.payments r
    WHERE r.merchant_id = renewal.merchant_id AND r.refunded_payment_id = previous.id
      AND r.reversal_kind = 'refund' AND r.status = 'succeeded' AND r.deleted_at IS NULL
      AND r.occurred_at <= renewal.occurred_at
);

-- name: ListReversalsForPayment :many
SELECT * FROM billing.payments
WHERE payments.merchant_id = sqlc.arg(merchant_id)::uuid AND refunded_payment_id = $1
  AND deleted_at IS NULL
ORDER BY created_at DESC;


-- name: GetPaymentByPSPTransactionID :one
SELECT * FROM billing.payments purch
WHERE purch.merchant_id = sqlc.arg(merchant_id)::uuid
  AND purch.psp_id IS NOT DISTINCT FROM sqlc.narg(psp_id)::uuid
  AND purch.channel = sqlc.arg(channel)::text AND purch.rail IS NOT DISTINCT FROM sqlc.narg(rail)::text
  AND purch.transaction_id = sqlc.arg(transaction_id)::text
  AND purch.deleted_at IS NULL;

-- name: HasPendingRefundForPayment :one
SELECT EXISTS (
    SELECT 1 FROM billing.payments
    WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND refunded_payment_id = sqlc.arg(payment_id)::uuid
      AND reversal_kind = 'refund' AND status = 'pending' AND deleted_at IS NULL
)::boolean;

-- name: HasSentPendingRefundForPayment :one
SELECT EXISTS (
    SELECT 1 FROM billing.payments r
    JOIN billing.actions a ON a.merchant_id = r.merchant_id AND a.payment_id = r.refunded_payment_id
        AND a.intent_type = 'refund' AND a.payload->>'reservation_id' = r.id::text
    WHERE r.merchant_id = sqlc.arg(merchant_id)::uuid AND r.refunded_payment_id = sqlc.arg(payment_id)::uuid
      AND r.reversal_kind = 'refund' AND r.status = 'pending' AND r.deleted_at IS NULL
      AND a.result_evidence ? 'refund_sent_at'
)::boolean;

-- name: ChargeReversalTotals :many
-- Calculate the signed settled total and bounded room at the charge level.
-- ReservationsFit includes the reservation already held by the worker.
-- Numeric sums keep intermediate values exact.
SELECT c.id AS payment_id, GREATEST(-r.settled, 0)::bigint AS net_reversed,
       LEAST(c.amount, GREATEST(c.amount + r.settled - r.reserved, 0))::bigint AS refund_room,
       (c.amount + r.settled - r.reserved >= 0)::boolean AS reservations_fit
FROM billing.payments c
CROSS JOIN LATERAL (
    SELECT COALESCE(SUM(p.amount) FILTER (WHERE p.status = 'succeeded'), 0) AS settled,
           COALESCE(-SUM(p.amount) FILTER (WHERE p.reversal_kind = 'refund' AND p.status = 'pending'), 0) AS reserved
    FROM billing.payments p
    WHERE p.merchant_id = c.merchant_id AND p.refunded_payment_id = c.id AND p.deleted_at IS NULL
) r
WHERE c.merchant_id = sqlc.arg(merchant_id)::uuid AND c.id = ANY(sqlc.arg(payment_ids)::uuid[])
    AND c.reversal_kind IS NULL AND c.amount > 0 AND c.deleted_at IS NULL;

-- name: ChargebackCreditFits :one
SELECT (COALESCE(SUM(amount), 0) + sqlc.arg(credit_amount)::bigint <= sqlc.arg(debit_amount)::bigint)::boolean
FROM billing.payments
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND chargeback_payment_id = sqlc.arg(debit_id)::uuid
  AND reversal_kind = 'dispute_reversal' AND status = 'succeeded' AND deleted_at IS NULL;

-- name: LinkRefundedPayment :execrows
UPDATE billing.payments
SET refunded_payment_id = $2
WHERE payments.merchant_id = sqlc.arg(merchant_id)::uuid AND id = $1 AND refunded_payment_id IS NULL
  AND deleted_at IS NULL;

-- name: GetRefundByAdminIdempotencyKey :one
SELECT * FROM billing.payments purch
WHERE purch.merchant_id = sqlc.arg(merchant_id)::uuid AND purch.refunded_payment_id = $1
  AND purch.reversal_kind = 'refund' AND purch.metadata ->> 'admin_refund_idempotency_key' = sqlc.arg(idem_key)::text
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
SET transaction_id = $2, status = 'succeeded', metadata = $3, occurred_at = sqlc.arg(settled_at)::timestamptz
WHERE payments.merchant_id = sqlc.arg(merchant_id)::uuid AND id = $1
  AND refunded_payment_id IS NOT NULL
  AND amount < 0
  AND reversal_kind = 'refund'
  AND status = 'pending'
  AND deleted_at IS NULL;

-- name: GetLatestChargeBySubscriptionID :one
SELECT * FROM billing.payments purch
WHERE purch.merchant_id = sqlc.arg(merchant_id)::uuid AND purch.subscription_id = $1
  AND purch.reversal_kind IS NULL AND purch.amount > 0
  AND purch.deleted_at IS NULL
ORDER BY purch.occurred_at DESC
LIMIT 1;

-- A subscription's charges, its reversals aside.
-- name: CountSubscriptionCharges :one
SELECT count(*)::bigint FROM billing.payments
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND subscription_id = sqlc.arg(subscription_id)::uuid
  AND reversal_kind IS NULL AND deleted_at IS NULL;

-- name: GetSolanaPeriodPaidAmount :one
-- What Solana transfers paid for a subscription's period starting at
-- period_start: its lines serving that period on the paid invoices a Solana
-- charge paid. A period no transfer paid reads zero, never a list price.
SELECT COALESCE(sum(l.amount), 0)::bigint AS amount
FROM billing.invoice_lines l
JOIN billing.invoices o ON o.merchant_id = l.merchant_id AND o.id = l.invoice_id
WHERE l.merchant_id = sqlc.arg(merchant_id)::uuid
  AND l.subscription_id = sqlc.arg(subscription_id)::uuid
  AND l.service_starts_at = sqlc.arg(period_start)::timestamptz
  AND o.status = 'paid' AND o.currency = sqlc.arg(currency)::text
  AND EXISTS (SELECT 1 FROM billing.payments p
              WHERE p.merchant_id = o.merchant_id AND p.invoice_id = o.id AND p.psp_id = sqlc.arg(psp_id)::uuid
                AND p.channel = 'rail' AND p.rail = 'solana'
                AND p.reversal_kind IS NULL AND p.amount > 0 AND p.deleted_at IS NULL);

-- name: GetPeriodChargedAndKept :one
-- What the charges for a subscription's period starting at period_start took
-- (those paying an invoice whose line serves that period), and what they keep
-- after their refunds, chargebacks and won disputes. A pending refund counts
-- as given back.
WITH charges AS (
    SELECT p.id, p.amount FROM billing.payments p
    WHERE p.merchant_id = sqlc.arg(merchant_id)::uuid
      AND p.currency = sqlc.arg(currency)::text
      AND p.reversal_kind IS NULL AND p.amount > 0
      AND p.deleted_at IS NULL
      AND p.invoice_id IN (SELECT l.invoice_id FROM billing.invoice_lines l
                           WHERE l.merchant_id = sqlc.arg(merchant_id)::uuid
                             AND l.subscription_id = sqlc.arg(subscription_id)::uuid
                             AND l.service_starts_at = sqlc.arg(period_start)::timestamptz)
)
SELECT COALESCE(sum(c.amount), 0)::bigint AS charged,
       COALESCE(sum(LEAST(c.amount, GREATEST(c.amount + r.net, 0))), 0)::bigint AS kept
FROM charges c
CROSS JOIN LATERAL (
    SELECT COALESCE(sum(r.amount), 0) AS net
    FROM billing.payments r
    WHERE r.merchant_id = sqlc.arg(merchant_id)::uuid AND r.refunded_payment_id = c.id
      AND (r.status = 'succeeded' OR (r.status = 'pending' AND r.reversal_kind = 'refund'))
      AND r.deleted_at IS NULL
) r;

-- name: MarkRefundFailed :execrows
-- A refund the PSP refused, or one OpenRails released unsent.
UPDATE billing.payments SET status = 'failed'
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid
  AND reversal_kind = 'refund' AND status = 'pending'
  AND deleted_at IS NULL;

-- A chargeback can release conversion credit owned by another customer.
-- name: LockChargebackCustomers :many
SELECT c.id FROM billing.customers c
WHERE c.merchant_id = sqlc.arg(merchant_id)::uuid
  AND (c.id = sqlc.arg(customer_id)::uuid OR c.id IN (
    SELECT d.customer_id FROM billing.payments r
    JOIN billing.duplicate_resolutions d ON d.merchant_id = r.merchant_id
      AND d.id = (r.metadata->>'duplicate_resolution_id')::uuid
    WHERE r.merchant_id = c.merchant_id AND r.refunded_payment_id = sqlc.arg(payment_id)::uuid
      AND r.reversal_kind = 'refund' AND r.status = 'pending' AND r.deleted_at IS NULL
  ))
ORDER BY c.id
FOR NO KEY UPDATE;

-- A chargeback decides its charge: OpenRails' refunds of it that never left
-- for their provider (no refund_sent_at fence) are released, newest first, as
-- far as the chargeback needs room beside its other reversals; the rest are
-- still sent. A booked chargeback's replay releases nothing more. Call under
-- LockPaymentForRefund.
-- name: ReleaseUnsentRefundReservations :many
WITH unsent AS (
  SELECT r.id,
         COALESCE(sum(-r.amount) OVER (
           ORDER BY r.created_at DESC, r.id DESC
           ROWS BETWEEN UNBOUNDED PRECEDING AND 1 PRECEDING
         ), 0) AS newer_amount
  FROM billing.payments r
  WHERE r.merchant_id = sqlc.arg(merchant_id)::uuid AND r.refunded_payment_id = sqlc.arg(payment_id)::uuid
    AND r.reversal_kind = 'refund' AND r.status = 'pending' AND r.deleted_at IS NULL
    AND EXISTS (
      SELECT 1 FROM billing.actions i
      WHERE i.merchant_id = r.merchant_id AND i.payment_id = r.refunded_payment_id
        AND i.intent_type = 'refund'
        AND i.payload->>'reservation_id' = r.id::text
        AND NOT (COALESCE(i.result_evidence, '{}'::jsonb) ? 'refund_sent_at'))
),
excess AS (
  SELECT -COALESCE((
    SELECT sum(p.amount)
    FROM billing.payments p
    WHERE p.merchant_id = c.merchant_id AND p.refunded_payment_id = c.id
      AND p.deleted_at IS NULL
      AND (p.status = 'succeeded' OR (p.status = 'pending' AND p.reversal_kind = 'refund'))
  ), 0) - c.amount AS amount
  FROM billing.payments c
  WHERE c.merchant_id = sqlc.arg(merchant_id)::uuid AND c.id = sqlc.arg(payment_id)::uuid
    AND c.deleted_at IS NULL
)
UPDATE billing.payments r SET status = 'failed'
FROM unsent u, excess e
WHERE r.merchant_id = sqlc.arg(merchant_id)::uuid AND r.id = u.id
  AND u.newer_amount < e.amount
RETURNING r.*;

-- name: ListPaymentsPage :many
-- One page of payments, newest first by when the payment occurred (falling back
-- to created_at), after an (occurred_at, id) cursor; every filter is optional.
-- kind is charge, refund, chargeback or dispute_reversal.
SELECT * FROM billing.payments p
WHERE p.merchant_id = sqlc.arg(merchant_id)::uuid
  AND p.deleted_at IS NULL
  AND (sqlc.narg(customer_id)::uuid IS NULL OR p.customer_id = sqlc.narg(customer_id)::uuid)
  AND (sqlc.narg(subscription_id)::uuid IS NULL OR p.subscription_id = sqlc.narg(subscription_id)::uuid)
  AND (sqlc.narg(invoice_id)::uuid IS NULL OR p.invoice_id = sqlc.narg(invoice_id)::uuid)
  AND (sqlc.narg(rail)::text IS NULL OR p.rail = sqlc.narg(rail)::text)
  AND (sqlc.narg(transaction_id)::text IS NULL OR p.transaction_id = sqlc.narg(transaction_id)::text)
  AND (sqlc.narg(kind)::text IS NULL OR COALESCE(p.reversal_kind, 'charge') = sqlc.narg(kind)::text)
  -- status is the wire's: a reversal's own; a charge's succeeded reversals,
  -- net (a won dispute gives back its chargeback), make it
  -- partially_refunded or refunded.
  AND (sqlc.narg(status)::text IS NULL OR sqlc.narg(status)::text = CASE
        WHEN p.reversal_kind IS NOT NULL THEN p.status
        ELSE (SELECT CASE WHEN GREATEST(-COALESCE(sum(r.amount::numeric), 0), 0) = 0 THEN 'succeeded'
                          WHEN -sum(r.amount::numeric) >= p.amount THEN 'refunded' ELSE 'partially_refunded' END
              FROM billing.payments r
              WHERE r.merchant_id = p.merchant_id AND r.refunded_payment_id = p.id AND r.status = 'succeeded' AND r.deleted_at IS NULL)
      END)
  AND (sqlc.narg(after_at)::timestamptz IS NULL
       OR (COALESCE(p.occurred_at, p.created_at), p.id) < (sqlc.narg(after_at)::timestamptz, sqlc.narg(after_id)::uuid))
ORDER BY COALESCE(p.occurred_at, p.created_at) DESC, p.id DESC
LIMIT sqlc.arg(row_limit)::int;

-- name: ListPaymentsByIDs :many
SELECT * FROM billing.payments
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = ANY(sqlc.arg(ids)::uuid[]) AND deleted_at IS NULL
ORDER BY COALESCE(occurred_at, created_at) DESC, id DESC;

-- name: MatchChargebackPayments :many
-- NMI chargeback reconciliation (webhooks/nmi.go): candidate charges
-- (subscription or one-time) matched by amount + card last4 within ±7d of the
-- chargeback date, unreversed charges nearest its calendar day first. The
-- amount is the charge's or what its reversals left of it.
-- same_day counts the candidates inside that day; one_subscription is whether
-- every candidate is one subscription's charge.
-- The batch names no currency: (currencies, amounts) is every registered
-- reading of its amount, and a charge matches in its own currency.
SELECT payment_id, payment_transaction_id, subscription_id, rail_subscription_id,
       user_id, amount, currency, occurred_at, card_last4,
       day_distance, unreversed, candidates, customer_candidates, same_day, one_subscription
FROM (
  SELECT p.id AS payment_id,
         p.transaction_id AS payment_transaction_id,
         p.subscription_id AS subscription_id,
         COALESCE(sub.rail_subscription_id, '')::text AS rail_subscription_id,
         p.customer_id::text AS user_id,
         p.amount AS amount,
         p.currency AS currency,
         p.occurred_at AS occurred_at,
         COALESCE(charged_card.last4, pm.card_last4, '')::text AS card_last4,
         CASE WHEN p.occurred_at < sqlc.arg(day_start)::timestamptz
                THEN EXTRACT(EPOCH FROM (sqlc.arg(day_start)::timestamptz - p.occurred_at))
              WHEN p.occurred_at >= sqlc.arg(day_end)::timestamptz
                THEN EXTRACT(EPOCH FROM (p.occurred_at - sqlc.arg(day_end)::timestamptz))
              ELSE 0 END::float8 AS day_distance,
         (p.amount - reversals.reversed > 0)::boolean AS unreversed,
         count(*) OVER () AS candidates,
         count(*) OVER (PARTITION BY p.customer_id) AS customer_candidates,
         count(*) FILTER (WHERE p.occurred_at >= sqlc.arg(day_start)::timestamptz
                            AND p.occurred_at < sqlc.arg(day_end)::timestamptz) OVER () AS same_day,
         (count(p.subscription_id) OVER () = count(*) OVER ()
          AND min(p.subscription_id::text) OVER () = max(p.subscription_id::text) OVER ())::boolean AS one_subscription
  FROM billing.payments p
  CROSS JOIN LATERAL (
    SELECT LEAST(p.amount, GREATEST(-COALESCE(sum(r.amount), 0), 0))::bigint AS reversed
    FROM billing.payments r
    WHERE r.merchant_id = p.merchant_id AND r.refunded_payment_id = p.id
      AND r.deleted_at IS NULL AND r.status = 'succeeded'
  ) reversals
  -- The charge's card snapshot takes precedence over the customer's current cards.
  CROSS JOIN LATERAL (
    SELECT substring(regexp_replace(p.card_last4, '[^0-9]', '', 'g') FROM '[0-9]{4}$') AS last4
  ) charged_card
  LEFT JOIN billing.subscriptions sub ON sub.id = p.subscription_id
    AND sub.merchant_id = p.merchant_id AND sub.psp_id = p.psp_id
    AND sub.deleted_at IS NULL AND sub.rail::text = p.rail::text
  LEFT JOIN billing.customers cu ON cu.merchant_id = sub.merchant_id AND cu.id = sub.customer_id AND sub.payment_method_id IS NULL AND sub.price_id IS NOT NULL AND sub.card_subscription
  LEFT JOIN billing.payment_methods pm ON pm.merchant_id = sub.merchant_id
    AND pm.id = COALESCE(sub.payment_method_id, cu.default_payment_method_id)
  -- A lateral probe, not EXISTS under OR, which plans as a hash of every merchant's cards.
  LEFT JOIN LATERAL (
    SELECT cpm.id FROM billing.payment_methods cpm
    WHERE p.subscription_id IS NULL
      AND charged_card.last4 IS NULL
      AND cpm.merchant_id = p.merchant_id AND cpm.customer_id = p.customer_id AND cpm.psp_id = p.psp_id
      AND cpm.card_last4 = sqlc.arg(last4)::text
    LIMIT 1) customer_card ON true
  WHERE p.merchant_id = sqlc.arg(merchant_id)::uuid AND p.psp_id = sqlc.arg(psp_id)::uuid
    AND (p.subscription_id IS NULL OR sub.id IS NOT NULL)
    AND p.reversal_kind IS NULL
    AND p.deleted_at IS NULL
    AND p.rail = sqlc.arg(rail)::text
    AND p.amount > 0
    AND EXISTS (
      SELECT 1
      FROM ROWS FROM (unnest(sqlc.arg(currencies)::text[]), unnest(sqlc.arg(amounts)::bigint[])) AS reading(currency, amount)
      WHERE reading.currency = p.currency AND reading.amount IN (p.amount, p.amount - reversals.reversed))
    AND (charged_card.last4 = sqlc.arg(last4)::text
      OR (charged_card.last4 IS NULL AND (pm.card_last4 = sqlc.arg(last4)::text OR customer_card.id IS NOT NULL)))
    AND p.occurred_at >= sqlc.arg(from_at)::timestamptz
    AND p.occurred_at <= sqlc.arg(to_at)::timestamptz
) candidates
ORDER BY unreversed DESC, day_distance ASC, occurred_at DESC
LIMIT 2;

-- name: SnapshotPaymentCards :many
-- Fill a card snapshot onto Stripe payments, and the refunds of them, that
-- still lack one; each row filled, with the brand it had.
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
  AND deleted_at IS NULL
RETURNING id, old.card_brand AS old_card_brand;

-- name: LockPaymentForRefund :one
SELECT id FROM billing.payments
WHERE merchant_id=sqlc.arg(merchant_id)::uuid AND id=sqlc.arg(payment_id)::uuid
  AND deleted_at IS NULL
FOR UPDATE;

-- name: LockAdminRefund :exec
SELECT pg_advisory_xact_lock(sqlc.arg(lock_key)::bigint);

-- name: GetPaymentBillKind :one
-- What a charge's bill was: initial (a sale, or a subscription's first bill
-- or seat increase), renewal, or unknown (a provider's bill no read dated).
SELECT CASE WHEN o.origin IN ('checkout', 'merchant') OR o.subscription_bill_kind IN ('initial', 'adjustment') THEN 'initial'
            WHEN o.subscription_bill_kind = 'renewal' THEN 'renewal'
            ELSE 'unknown' END::text AS kind
FROM billing.payments p
JOIN billing.invoices o ON o.merchant_id = p.merchant_id AND o.id = p.invoice_id
WHERE p.merchant_id = sqlc.arg(merchant_id)::uuid AND p.id = sqlc.arg(id)::uuid;

-- name: ListLatestApprovedActivityByPaymentMethodIDs :many
-- Latest settled positive payment or approved non-verify charge attempt for
-- each payment method (directly or via a live subscription paid by it), used
-- to detect network auto-updated cards still actively billing past stored expiry.
WITH method_ids AS (
    SELECT unnest(sqlc.arg(ids)::uuid[]) AS payment_method_id
),
method_subs AS (
    SELECT pm.id AS payment_method_id, s.id AS subscription_id
    FROM billing.payment_methods pm
    JOIN method_ids m ON m.payment_method_id = pm.id
    JOIN billing.subscriptions s
      ON s.merchant_id = pm.merchant_id
     AND s.customer_id = pm.customer_id
     AND s.deleted_at IS NULL
    LEFT JOIN billing.customers cu
      ON cu.merchant_id = s.merchant_id
     AND cu.id = s.customer_id
     AND s.collection_policy = 'engine'
     AND s.payment_method_id IS NULL
     AND s.card_subscription
    WHERE pm.merchant_id = sqlc.arg(merchant_id)::uuid
      AND COALESCE(s.payment_method_id, cu.default_payment_method_id) = pm.id
),
activity AS (
    SELECT p.payment_method_id AS payment_method_id, p.occurred_at AS at
    FROM billing.payments p
    JOIN method_ids m ON m.payment_method_id = p.payment_method_id
    WHERE p.merchant_id = sqlc.arg(merchant_id)::uuid
      AND p.deleted_at IS NULL
      AND p.amount > 0
      AND p.reversal_kind IS NULL
    UNION ALL
    SELECT ms.payment_method_id, p.occurred_at AS at
    FROM method_subs ms
    JOIN billing.payments p
      ON p.merchant_id = sqlc.arg(merchant_id)::uuid
     AND p.subscription_id = ms.subscription_id
     AND p.deleted_at IS NULL
     AND p.amount > 0
     AND p.reversal_kind IS NULL
    UNION ALL
    SELECT pa.payment_method_id AS payment_method_id, pa.attempted_at AS at
    FROM billing.payment_attempts pa
    JOIN method_ids m ON m.payment_method_id = pa.payment_method_id
    WHERE pa.merchant_id = sqlc.arg(merchant_id)::uuid
      AND pa.outcome = 'approved'
      AND pa.kind <> 'verify'
    UNION ALL
    SELECT ms.payment_method_id, pa.attempted_at AS at
    FROM method_subs ms
    JOIN billing.payment_attempts pa
      ON pa.merchant_id = sqlc.arg(merchant_id)::uuid
     AND pa.subscription_id = ms.subscription_id
     AND pa.outcome = 'approved'
     AND pa.kind <> 'verify'
)
SELECT payment_method_id::uuid AS payment_method_id, max(at)::timestamptz AS latest_at
FROM activity
GROUP BY payment_method_id;
