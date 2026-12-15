-- modules/money serialization: a balance is balances and credit_transactions
-- (balance.sql), wallet grants are wallet_grants.sql, and the per-customer spend
-- mutex is a FOR NO KEY UPDATE lock on the customers row.

-- name: LockCustomerForSpend :one
-- The per-customer spend mutex: every spend, capture and deposit path locks this
-- row before touching the customer's balance. NO KEY: rows that only reference
-- the customer (its MRR) take KEY SHARE and never wait on it. Returns the
-- customer id.
SELECT id FROM billing.customers
WHERE id = $1 AND merchant_id = $2
FOR NO KEY UPDATE;

-- name: LockCustomersForSpend :many
-- Take the spend locks in order when a transaction touches two customers.
SELECT id FROM billing.customers
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = ANY(sqlc.arg(ids)::uuid[])
ORDER BY id
FOR NO KEY UPDATE;
