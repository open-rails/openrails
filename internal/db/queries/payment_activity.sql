-- Payments and disputes as paymentlog and a restore read them.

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
