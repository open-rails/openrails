-- billing.psp_customers: a customer's customer object at one PSP.

-- name: RelinkPSPCustomer :execrows
-- Points the customer's customer object at one PSP at remote_customer_ref
-- (ClaimPSPCustomer having claimed nothing); 0 rows when it maps none there or
-- already maps that one. The mapping is per PSP: two Stripe accounts on one
-- merchant hold independent rows for the same customer.
UPDATE billing.psp_customers
SET remote_customer_ref = sqlc.arg(remote_customer_ref)::text, updated_at = sqlc.arg(at)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = sqlc.arg(customer_id)::uuid AND psp_id = sqlc.arg(psp_id)::uuid
  AND remote_customer_ref <> sqlc.arg(remote_customer_ref)::text;

-- name: ClaimPSPCustomer :execrows
-- Records a customer's customer object at one PSP unless the customer already
-- maps one there or another customer holds the ref: 0 rows then, and
-- GetPSPCustomerByRef and GetPSPCustomerRef say which.
INSERT INTO billing.psp_customers (
    merchant_id, customer_id, psp_id, remote_customer_ref, created_at, updated_at
) VALUES (
    sqlc.arg(merchant_id)::uuid, sqlc.arg(customer_id)::uuid, sqlc.arg(psp_id)::uuid,
    sqlc.arg(remote_customer_ref)::text, sqlc.arg(at)::timestamptz, sqlc.arg(at)::timestamptz
)
ON CONFLICT DO NOTHING;

-- name: GetPSPCustomerRef :one
SELECT remote_customer_ref FROM billing.psp_customers
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND customer_id = sqlc.arg(customer_id)::uuid
  AND psp_id = sqlc.arg(psp_id)::uuid;

-- name: GetPSPCustomerRefForRail :one
-- Rail-scoped read for callers that legitimately hold no PSP (the customer
-- portal, invoice collection). Deterministic by recency: with two PSPs on a
-- rail this returns the most recently written mapping, never an arbitrary one.
SELECT c.remote_customer_ref FROM billing.psp_customers c
JOIN billing.psps p ON p.merchant_id = c.merchant_id AND p.id = c.psp_id
WHERE c.merchant_id = sqlc.arg(merchant_id)::uuid
  AND c.customer_id = sqlc.arg(customer_id)::uuid
  AND p.rail = sqlc.arg(rail)::text
ORDER BY c.updated_at DESC, c.id DESC
LIMIT 1;

-- name: GetPSPCustomerByRef :one
SELECT customer_id::text FROM billing.psp_customers
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND psp_id = sqlc.arg(psp_id)::uuid
  AND remote_customer_ref = sqlc.arg(remote_customer_ref)::text;
