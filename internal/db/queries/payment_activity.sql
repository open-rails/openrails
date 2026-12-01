-- What payments, disputes and fraud reports keep beside them, written by
-- paymentlog with each write of one: a customer's paid totals, a card PSP's
-- network activity, the host's payment.settled.

-- name: AddCustomerPaidTotal :exec
INSERT INTO billing.customer_paid_totals AS t (merchant_id, customer_id, currency, net_paid_amount, first_paid_at)
VALUES (sqlc.arg(merchant_id)::uuid, sqlc.arg(customer_id)::uuid, sqlc.arg(currency)::text, sqlc.arg(amount)::bigint, sqlc.narg(first_paid_at)::timestamptz)
ON CONFLICT (merchant_id, customer_id, currency) DO UPDATE
SET net_paid_amount = t.net_paid_amount + EXCLUDED.net_paid_amount, first_paid_at = LEAST(t.first_paid_at, EXCLUDED.first_paid_at);

-- name: ResetCustomerFirstPaid :exec
-- A receipt that stops counting hands first_paid_at to the earliest one
-- left: a settled positive charge taken at a rail on a PSP, or recorded by
-- the merchant (paymentlog's receipt).
UPDATE billing.customer_paid_totals t SET first_paid_at = (
    SELECT min(o.purchased_at) FROM billing.payments o
    WHERE o.merchant_id = t.merchant_id AND o.customer_id = t.customer_id AND o.currency = t.currency
      AND o.deleted_at IS NULL AND o.reversal_kind IS NULL AND o.amount > 0 AND o.status IN ('succeeded', 'refunded')
      AND (o.channel = 'manual' OR o.money_movement = 'rail' AND o.psp_id IS NOT NULL))
WHERE t.merchant_id = sqlc.arg(merchant_id)::uuid AND t.customer_id = sqlc.arg(customer_id)::uuid
  AND t.currency = sqlc.arg(currency)::text AND t.first_paid_at = sqlc.arg(purchased_at)::timestamptz;

-- name: AddNetworkActivity :exec
-- Folds counts and amounts into each card PSP's day, in key order.
INSERT INTO billing.network_activity_daily AS d (merchant_id, psp_id, rail, network, currency, day_at,
    sales, sales_amount, refunds, refund_amount, chargebacks, chargeback_amount,
    fraud_chargebacks, fraud_chargeback_amount, fraud_reports, fraud_report_amount)
SELECT sqlc.arg(merchant_id)::uuid, x.psp_id, x.rail, x.network, x.currency, x.day_at,
    x.sales, x.sales_amount, x.refunds, x.refund_amount, x.chargebacks, x.chargeback_amount,
    x.fraud_chargebacks, x.fraud_chargeback_amount, x.fraud_reports, x.fraud_report_amount
FROM jsonb_to_recordset(sqlc.arg(days)::jsonb) AS x(psp_id uuid, rail text, network text, currency text, day_at timestamptz,
    sales bigint, sales_amount bigint, refunds bigint, refund_amount bigint, chargebacks bigint, chargeback_amount bigint,
    fraud_chargebacks bigint, fraud_chargeback_amount bigint, fraud_reports bigint, fraud_report_amount bigint)
ORDER BY x.psp_id, x.network, x.currency, x.day_at
ON CONFLICT (merchant_id, psp_id, network, currency, day_at) DO UPDATE SET
    sales = d.sales + EXCLUDED.sales, sales_amount = d.sales_amount + EXCLUDED.sales_amount,
    refunds = d.refunds + EXCLUDED.refunds, refund_amount = d.refund_amount + EXCLUDED.refund_amount,
    chargebacks = d.chargebacks + EXCLUDED.chargebacks, chargeback_amount = d.chargeback_amount + EXCLUDED.chargeback_amount,
    fraud_chargebacks = d.fraud_chargebacks + EXCLUDED.fraud_chargebacks, fraud_chargeback_amount = d.fraud_chargeback_amount + EXCLUDED.fraud_chargeback_amount,
    fraud_reports = d.fraud_reports + EXCLUDED.fraud_reports, fraud_report_amount = d.fraud_report_amount + EXCLUDED.fraud_report_amount;

-- name: InsertPaymentSettled :exec
-- The host's payment.settled, once per payment.
INSERT INTO billing.host_outbox (merchant_id, event_type, subject_type, subject_id, payment_id, amount, currency, occurred_at, dedupe_key)
VALUES (sqlc.arg(merchant_id)::uuid, 'payment.settled', 'payment', sqlc.arg(payment_id)::uuid, sqlc.arg(payment_id)::uuid,
    sqlc.arg(amount)::bigint, sqlc.arg(currency)::text, sqlc.arg(occurred_at)::timestamptz, 'payment:' || sqlc.arg(payment_id)::uuid::text)
ON CONFLICT (merchant_id, dedupe_key) DO NOTHING;

-- name: ListPaymentsAfter :many
-- A merchant's payments in id order, a page after a cursor: a restore
-- rebuilds what they keep.
SELECT * FROM billing.payments
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id > sqlc.arg(after_id)::uuid
ORDER BY id
LIMIT sqlc.arg(row_limit)::int;

-- name: GetPaymentsAnyState :many
-- Payments by id, deleted ones included.
SELECT * FROM billing.payments
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = ANY(sqlc.arg(ids)::uuid[]);

-- name: ListDisputesAfter :many
SELECT * FROM billing.disputes
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id > sqlc.arg(after_id)::uuid
ORDER BY id
LIMIT sqlc.arg(row_limit)::int;

-- name: ListFraudReportsAfter :many
SELECT * FROM billing.fraud_reports
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id > sqlc.arg(after_id)::uuid
ORDER BY id
LIMIT sqlc.arg(row_limit)::int;

-- name: GetPaymentForChange :one
-- A payment as it stands before a write changes it, locked.
SELECT * FROM billing.payments
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid
FOR UPDATE;

-- name: LockDispute :one
SELECT * FROM billing.disputes
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid
FOR UPDATE;
