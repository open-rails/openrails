-- name: ListPSPVaultCustomers :many
-- The customers holding each named vault at the PSP: through its customer
-- object there, or a card stored on it.
SELECT c.remote_customer_ref::text AS vault, c.customer_id
FROM billing.psp_customers c
WHERE c.merchant_id = sqlc.arg(merchant_id)::uuid AND c.psp_id = sqlc.arg(psp_id)::uuid AND c.remote_customer_ref = ANY(sqlc.arg(vaults)::text[])
UNION
SELECT m.rail_customer_ref::text, m.customer_id
FROM billing.payment_methods m
WHERE m.merchant_id = sqlc.arg(merchant_id)::uuid AND m.psp_id = sqlc.arg(psp_id)::uuid AND m.rail_customer_ref = ANY(sqlc.arg(vaults)::text[]);

-- name: ListCustomerPSPSubscriptions :many
-- The named customers' subscriptions at the PSP, ended ones included.
SELECT id, customer_id, rail_subscription_id, started_at, first_seen_at, ended_at, last_seen_at
FROM billing.subscriptions
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND psp_id = sqlc.arg(psp_id)::uuid AND customer_id = ANY(sqlc.arg(customer_ids)::uuid[])
  AND deleted_at IS NULL
ORDER BY id;

-- name: ListPSPSubscriptionsByRailID :many
-- The PSP's subscriptions of the named provider ids.
SELECT id, rail_subscription_id::text AS rail_subscription_id
FROM billing.subscriptions
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND psp_id = sqlc.arg(psp_id)::uuid AND rail_subscription_id = ANY(sqlc.arg(rail_ids)::text[])
  AND deleted_at IS NULL;

-- name: ListRecordedPSPTransactions :many
-- Which of the named provider transactions the PSP's payments already record.
SELECT DISTINCT transaction_id
FROM billing.payments
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND psp_id = sqlc.arg(psp_id)::uuid AND transaction_id = ANY(sqlc.arg(transaction_ids)::text[])
  AND deleted_at IS NULL;
