-- Merchant-scoped saved customer postal/shipping addresses and default pointer.

-- name: ListCustomerAddresses :many
SELECT * FROM billing.customer_addresses
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND customer_id = sqlc.arg(customer_id)::uuid
ORDER BY created_at ASC, id ASC;

-- name: GetCustomerAddress :one
SELECT * FROM billing.customer_addresses
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND customer_id = sqlc.arg(customer_id)::uuid
  AND id = sqlc.arg(id)::uuid;

-- name: CountCustomerAddresses :one
SELECT count(*)::bigint FROM billing.customer_addresses
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND customer_id = sqlc.arg(customer_id)::uuid;

-- name: CreateCustomerAddress :one
INSERT INTO billing.customer_addresses (
    merchant_id,
    id,
    customer_id,
    label,
    recipient_name,
    phone,
    address,
    created_at,
    updated_at
) VALUES (
    sqlc.arg(merchant_id)::uuid,
    sqlc.arg(id)::uuid,
    sqlc.arg(customer_id)::uuid,
    sqlc.narg(label)::text,
    sqlc.arg(recipient_name)::text,
    sqlc.narg(phone)::text,
    sqlc.arg(address)::jsonb,
    sqlc.arg(now)::timestamptz,
    sqlc.arg(now)::timestamptz
)
RETURNING *;

-- name: UpdateCustomerAddress :one
UPDATE billing.customer_addresses
SET label = CASE WHEN sqlc.arg(set_label)::boolean THEN sqlc.narg(label)::text ELSE label END,
    recipient_name = CASE WHEN sqlc.arg(set_recipient_name)::boolean THEN sqlc.arg(recipient_name)::text ELSE recipient_name END,
    phone = CASE WHEN sqlc.arg(set_phone)::boolean THEN sqlc.narg(phone)::text ELSE phone END,
    address = CASE WHEN sqlc.arg(set_address)::boolean THEN sqlc.arg(address)::jsonb ELSE address END,
    updated_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND customer_id = sqlc.arg(customer_id)::uuid
  AND id = sqlc.arg(id)::uuid
RETURNING *;

-- name: DeleteCustomerAddress :one
DELETE FROM billing.customer_addresses
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND customer_id = sqlc.arg(customer_id)::uuid
  AND id = sqlc.arg(id)::uuid
RETURNING id;

-- name: DeleteCustomerAddressesForCustomer :exec
DELETE FROM billing.customer_addresses
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND customer_id = sqlc.arg(customer_id)::uuid;

-- name: GetCustomerDefaultAddressID :one
SELECT default_address_id FROM billing.customers
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND id = sqlc.arg(customer_id)::uuid;

-- name: LockCustomerForAddressWrite :one
SELECT default_address_id FROM billing.customers
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND id = sqlc.arg(customer_id)::uuid
FOR NO KEY UPDATE;

-- name: SetCustomerDefaultAddress :exec
UPDATE billing.customers
SET default_address_id = sqlc.narg(address_id)::uuid
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND id = sqlc.arg(customer_id)::uuid;

-- name: ClearCustomerDefaultAddressIfMatches :exec
UPDATE billing.customers
SET default_address_id = NULL
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND id = sqlc.arg(customer_id)::uuid
  AND default_address_id = sqlc.arg(address_id)::uuid;
