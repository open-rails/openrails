-- Customers' wallets: credit_balances.balance (one row per customer and currency or
-- unit), the append-only credit_transactions that move it and the wallet
-- grants they name. balance.Post is the one writer.

-- name: InsertWalletTransaction :one
-- A movement at its once-only key: a replay inserts nothing and returns no
-- row, whatever the caller's lock order. Stored under the customer's lock,
-- it is stored after every movement of the customer in the currency: a
-- transaction that began earlier and commits later is never stored before
-- what committed first; its ending_balance is the wallet's after it.
INSERT INTO billing.credit_transactions (
    merchant_id, customer_id, currency, type, grant_id, amount, ending_balance, invoice_id, payment_id,
    operation, source, source_id, invoker, resource, occurred_at, created_at
) VALUES (
    sqlc.arg(merchant_id)::uuid, sqlc.arg(customer_id)::uuid, sqlc.arg(currency)::text, sqlc.arg(type)::text,
    sqlc.arg(grant_id)::uuid, sqlc.arg(amount)::bigint, sqlc.arg(ending_balance)::bigint, sqlc.narg(invoice_id)::uuid, sqlc.narg(payment_id)::uuid,
    sqlc.arg(operation)::text, sqlc.arg(source)::text, sqlc.arg(source_id)::text, sqlc.narg(invoker)::text, sqlc.narg(resource)::text,
    sqlc.arg(occurred_at)::timestamptz,
    GREATEST(clock_timestamp(), (SELECT max(x.created_at) + interval '1 microsecond' FROM billing.credit_transactions x
        WHERE x.merchant_id = sqlc.arg(merchant_id)::uuid AND x.customer_id = sqlc.arg(customer_id)::uuid AND x.currency = sqlc.arg(currency)::text))
)
ON CONFLICT DO NOTHING
RETURNING *;

-- name: GetWalletTransactionAtKey :one
-- The movement a replay's insert lost to.
SELECT * FROM billing.credit_transactions
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = sqlc.arg(customer_id)::uuid
  AND currency = sqlc.arg(currency)::text AND operation = sqlc.arg(operation)::text
  AND source = sqlc.arg(source)::text AND source_id = sqlc.arg(source_id)::text
  AND type = sqlc.arg(type)::text AND grant_id = sqlc.arg(grant_id)::uuid;

-- name: GetWallet :one
SELECT * FROM billing.credit_balances
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = sqlc.arg(customer_id)::uuid AND currency = sqlc.arg(currency)::text;

-- name: MoveWallet :one
-- Moves a customer's wallet by a movement balance.Post inserted, opening it
-- at its first; no row when the customer has no wallet in the currency yet.
UPDATE billing.credit_balances
SET balance = balance + sqlc.arg(amount)::bigint,
    opened_at = COALESCE(opened_at, now()), updated_at = now()
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = sqlc.arg(customer_id)::uuid AND currency = sqlc.arg(currency)::text
RETURNING balance;

-- name: AddWallet :one
-- Opens the wallet at the customer's first movement in the currency.
-- PostgreSQL checks the proposed row before ON CONFLICT, so a movement that
-- draws goes through MoveWallet: here only a wallet opened since that update
-- is added to.
INSERT INTO billing.credit_balances AS w (merchant_id, customer_id, currency, balance, opened_at)
VALUES (sqlc.arg(merchant_id)::uuid, sqlc.arg(customer_id)::uuid, sqlc.arg(currency)::text, sqlc.arg(amount)::bigint, now())
ON CONFLICT (merchant_id, customer_id, currency) DO UPDATE
SET balance = w.balance + EXCLUDED.balance,
    opened_at = COALESCE(w.opened_at, EXCLUDED.opened_at), updated_at = now()
RETURNING balance;

-- name: InsertOpenUsageAccounts :exec
-- Opens customers' usage accounts in (customer, currency) order: the anchor
-- of their usage periods. One that exists is left to OpenUsageAccounts,
-- unlocked. The customers' rows must exist.
INSERT INTO billing.usage_accounts (merchant_id, customer_id, currency, opened_at)
SELECT sqlc.arg(merchant_id)::uuid, a.customer_id, a.currency, now()
FROM unnest(sqlc.arg(customer_ids)::uuid[], sqlc.arg(currencies)::text[]) AS a(customer_id, currency)
ORDER BY a.customer_id, a.currency
ON CONFLICT DO NOTHING;

-- name: OpenUsageAccounts :exec
-- Opens the usage accounts InsertOpenUsageAccounts found, in a later snapshot:
-- one another transaction made since (a sync queueing it) is opened too.
-- Only an unopened account is locked.
UPDATE billing.usage_accounts a SET opened_at = now(), updated_at = now()
FROM unnest(sqlc.arg(customer_ids)::uuid[], sqlc.arg(currencies)::text[]) AS k(customer_id, currency)
WHERE a.merchant_id = sqlc.arg(merchant_id)::uuid AND a.customer_id = k.customer_id AND a.currency = k.currency
  AND a.opened_at IS NULL;

-- name: AddWalletOverdraft :one
-- Adds to a unit's overdraft what its usage took beyond its grants, opening
-- the wallet at now when it had none. A real currency's never moves
-- (spendBalanceThenOwedTx overdraws a unit only): its excess is owed.
INSERT INTO billing.credit_balances AS w (merchant_id, customer_id, currency, balance, overdraft, opened_at)
VALUES (sqlc.arg(merchant_id)::uuid, sqlc.arg(customer_id)::uuid, sqlc.arg(currency)::text, 0, sqlc.arg(amount)::bigint, sqlc.arg(now)::timestamptz)
ON CONFLICT (merchant_id, customer_id, currency) DO UPDATE
SET overdraft = w.overdraft + EXCLUDED.overdraft,
    opened_at = COALESCE(w.opened_at, EXCLUDED.opened_at), updated_at = now()
RETURNING overdraft;

-- name: ReduceWalletOverdraft :one
-- Takes up to amount off a unit's overdraft, as a grant settles it or a
-- price fall gives it back; answers the overdraft left.
UPDATE billing.credit_balances
SET overdraft = overdraft - LEAST(overdraft, sqlc.arg(amount)::bigint), updated_at = now()
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = sqlc.arg(customer_id)::uuid AND currency = sqlc.arg(currency)::text
  AND overdraft > 0
RETURNING overdraft;

-- name: ListCustomersWallets :many
-- The named customers' opened wallets, one row per customer and currency.
SELECT w.customer_id::uuid AS customer_id, w.currency, w.balance, w.overdraft
FROM billing.credit_balances w
WHERE w.merchant_id = sqlc.arg(merchant_id)::uuid AND w.customer_id = ANY(sqlc.arg(customer_ids)::uuid[])
  AND w.opened_at IS NOT NULL
ORDER BY w.customer_id, w.currency
LIMIT sqlc.arg(row_limit)::int;

-- name: DrawWalletGrant :execrows
-- Takes an amount from a grant a movement drew; never below zero (the CHECK).
-- It empties when the movement happened.
UPDATE billing.credit_grants
SET remaining = remaining - sqlc.arg(amount)::bigint,
    emptied_at = CASE WHEN remaining = sqlc.arg(amount)::bigint THEN sqlc.arg(at)::timestamptz ELSE emptied_at END
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid AND customer_id = sqlc.arg(customer_id)::uuid;

-- name: ListWalletTransactionsByCustomer :many
-- A customer's movements in one currency, newest first.
SELECT * FROM billing.credit_transactions
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = sqlc.arg(customer_id)::uuid
  AND currency = sqlc.arg(currency)::text
  AND (sqlc.narg(after_at)::timestamptz IS NULL
   OR (created_at, id) < (sqlc.narg(after_at)::timestamptz, sqlc.narg(after_id)::uuid))
ORDER BY created_at DESC, id DESC
LIMIT sqlc.arg(row_limit)::int;

-- name: ListWalletTransactionsByIDs :many
-- A customer's named movements, newest first.
SELECT * FROM billing.credit_transactions
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = ANY(sqlc.arg(ids)::uuid[])
  AND customer_id = sqlc.arg(customer_id)::uuid
ORDER BY created_at DESC, id DESC;

-- name: ListWalletTransactionsAtKey :many
-- An operation's movements of a type at its key, whatever grants they drew:
-- a replay finds them before it chooses grants.
SELECT * FROM billing.credit_transactions
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = sqlc.arg(customer_id)::uuid
  AND currency = sqlc.arg(currency)::text AND type = sqlc.arg(type)::text
  AND operation = sqlc.arg(operation)::text AND source = sqlc.arg(source)::text AND source_id = sqlc.arg(source_id)::text
ORDER BY created_at, id;

-- name: ListInvoiceWalletDraws :many
-- The spends an operation's draws at a source took for an invoice, oldest
-- first: a renewal draws once per admission, each at its own key.
SELECT * FROM billing.credit_transactions
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = sqlc.arg(customer_id)::uuid
  AND currency = sqlc.arg(currency)::text AND invoice_id = sqlc.arg(invoice_id)::uuid
  AND type = 'spend' AND amount < 0 AND operation = sqlc.arg(operation)::text AND source = sqlc.arg(source)::text
ORDER BY created_at, id;

-- name: ListPrepaidCreditReturns :many
SELECT grant_id, amount FROM billing.credit_transactions
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND invoice_id = sqlc.arg(invoice_id)::uuid
  AND type = 'deposit' AND operation = 'credit_release' AND source = 'prepaid_credit_return'
ORDER BY created_at, id;

-- name: ListGrantUnitScales :many
-- The scale each of the merchant's own units' grants were written at.
SELECT DISTINCT currency::text AS unit, unit_scale::int AS scale
FROM billing.credit_grants
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND currency <> ALL(sqlc.arg(registry)::text[])
ORDER BY 1, 2;

-- name: ListGrantDrifts :many
-- Grants whose remaining amount disagrees with the transactions naming them.
SELECT g.id, g.customer_id, g.currency, g.remaining AS stored, COALESCE(x.amount, 0)::bigint AS logged
FROM billing.credit_grants g
LEFT JOIN (SELECT grant_id, sum(amount) AS amount FROM billing.credit_transactions
    WHERE merchant_id = sqlc.arg(merchant_id)::uuid GROUP BY grant_id) x ON x.grant_id = g.id
WHERE g.merchant_id = sqlc.arg(merchant_id)::uuid AND g.remaining <> COALESCE(x.amount, 0)
ORDER BY g.currency, g.id;

-- name: ListWalletDrifts :many
-- Wallets whose balance disagrees with their transactions or with the
-- latest one's ending balance, a transaction with no wallet included.
SELECT COALESCE(w.customer_id, x.customer_id)::uuid AS customer_id, COALESCE(w.currency, x.currency)::text AS currency,
       COALESCE(w.balance, 0)::bigint AS stored, COALESCE(x.amount, 0)::bigint AS logged,
       COALESCE(x.ending, 0)::bigint AS ending, (w.customer_id IS NOT NULL)::boolean AS kept
FROM (SELECT * FROM billing.credit_balances WHERE merchant_id = sqlc.arg(merchant_id)::uuid) w
FULL JOIN (SELECT customer_id, currency, sum(amount) AS amount, (array_agg(ending_balance ORDER BY created_at DESC, id DESC))[1] AS ending
    FROM billing.credit_transactions WHERE merchant_id = sqlc.arg(merchant_id)::uuid GROUP BY customer_id, currency) x
  ON x.customer_id = w.customer_id AND x.currency = w.currency
WHERE w.customer_id IS NULL OR COALESCE(x.amount, 0) <> w.balance OR COALESCE(x.ending, 0) <> w.balance
ORDER BY 2, 1;

-- name: GetGrantUnitScale :one
-- The scale a unit's grants were written at, once it has one.
SELECT unit_scale::int AS scale FROM billing.credit_grants
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND currency = sqlc.arg(unit)::text
LIMIT 1;
