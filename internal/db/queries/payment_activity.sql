-- What payments keep beside them, written by paymentlog with each write of
-- one: a customer's paid totals.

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

-- name: GetPaymentForChange :one
-- A payment as it stands before a write changes it, locked.
SELECT * FROM billing.payments
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid
FOR UPDATE;

-- name: LockDispute :one
SELECT * FROM billing.disputes
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid
FOR UPDATE;
