-- Customers' balances: money_accounts' balance and owed (one row per
-- customer and currency) and the append-only wallet_transactions that move
-- them and the wallet grants they name. balance.Post is the one writer.

-- name: InsertWalletTransaction :one
-- A movement at its once-only key: a replay inserts nothing and returns no
-- row, whatever the caller's lock order. Stored under the customer's lock,
-- it is stored after every movement of the customer in the currency: a
-- transaction that began earlier and commits later is never stored before
-- what committed first.
INSERT INTO billing.wallet_transactions (
    merchant_id, customer_id, currency, type, grant_id, amount, owed, invoice_id, payment_id,
    operation, source, source_id, invoker, resource, occurred_at, created_at
) VALUES (
    sqlc.arg(merchant_id)::uuid, sqlc.arg(customer_id)::uuid, sqlc.arg(currency)::text, sqlc.arg(type)::text,
    sqlc.narg(grant_id)::uuid, sqlc.arg(amount)::bigint, sqlc.arg(owed)::bigint, sqlc.narg(invoice_id)::uuid, sqlc.narg(payment_id)::uuid,
    sqlc.arg(operation)::text, sqlc.arg(source)::text, sqlc.arg(source_id)::text, sqlc.narg(invoker)::text, sqlc.narg(resource)::text,
    sqlc.arg(occurred_at)::timestamptz,
    GREATEST(clock_timestamp(), (SELECT max(x.created_at) + interval '1 microsecond' FROM billing.wallet_transactions x
        WHERE x.merchant_id = sqlc.arg(merchant_id)::uuid AND x.customer_id = sqlc.arg(customer_id)::uuid AND x.currency = sqlc.arg(currency)::text))
)
ON CONFLICT DO NOTHING
RETURNING *;

-- name: GetWalletTransactionAtKey :one
-- The movement a replay's insert lost to.
SELECT * FROM billing.wallet_transactions
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = sqlc.arg(customer_id)::uuid
  AND currency = sqlc.arg(currency)::text AND operation = sqlc.arg(operation)::text
  AND source = sqlc.arg(source)::text AND source_id = sqlc.arg(source_id)::text
  AND type = sqlc.arg(type)::text AND grant_id IS NOT DISTINCT FROM sqlc.narg(grant_id)::uuid;

-- name: MoveBalance :execrows
-- Moves a customer's balance and owed by a movement balance.Post inserted,
-- opening the balance at its first; no row moved when the customer has no
-- account in the currency yet.
UPDATE billing.money_accounts
SET balance = balance + sqlc.arg(amount)::bigint, owed = owed + sqlc.arg(owed)::bigint,
    balance_opened_at = COALESCE(balance_opened_at, now()), updated_at = now()
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = sqlc.arg(customer_id)::uuid AND currency = sqlc.arg(currency)::text;

-- name: AddBalance :exec
-- Opens the account at the customer's first movement in the currency.
-- PostgreSQL checks the proposed row before ON CONFLICT, so a movement that
-- draws goes through MoveBalance: here only an account opened since that
-- update is added to.
INSERT INTO billing.money_accounts AS b (merchant_id, customer_id, currency, balance, owed, balance_opened_at)
VALUES (sqlc.arg(merchant_id)::uuid, sqlc.arg(customer_id)::uuid, sqlc.arg(currency)::text, sqlc.arg(amount)::bigint, sqlc.arg(owed)::bigint, now())
ON CONFLICT (merchant_id, customer_id, currency) DO UPDATE
SET balance = b.balance + EXCLUDED.balance, owed = b.owed + EXCLUDED.owed,
    balance_opened_at = COALESCE(b.balance_opened_at, EXCLUDED.balance_opened_at), updated_at = now();

-- name: InsertOpenBalances :exec
-- Opens customers' accounts with their balances (zero) in (customer,
-- currency) order: the anchor of their usage periods. An account that
-- exists is left to OpenBalances, unlocked. The customers' rows must exist.
INSERT INTO billing.money_accounts (merchant_id, customer_id, currency, balance_opened_at)
SELECT sqlc.arg(merchant_id)::uuid, a.customer_id, a.currency, now()
FROM unnest(sqlc.arg(customer_ids)::uuid[], sqlc.arg(currencies)::text[]) AS a(customer_id, currency)
ORDER BY a.customer_id, a.currency
ON CONFLICT DO NOTHING;

-- name: OpenBalances :exec
-- Opens the balances of accounts InsertOpenBalances found, in a later
-- snapshot: one another transaction made since is opened too. Only an
-- unopened account is locked.
UPDATE billing.money_accounts a SET balance_opened_at = now(), updated_at = now()
FROM unnest(sqlc.arg(customer_ids)::uuid[], sqlc.arg(currencies)::text[]) AS k(customer_id, currency)
WHERE a.merchant_id = sqlc.arg(merchant_id)::uuid AND a.customer_id = k.customer_id AND a.currency = k.currency
  AND a.balance_opened_at IS NULL;

-- name: DrawWalletGrant :execrows
-- Takes units from a grant a movement drew; never below zero (the CHECK). It
-- empties when the movement happened.
UPDATE billing.wallet_grants
SET units_remaining = units_remaining - sqlc.arg(units)::bigint,
    emptied_at = CASE WHEN units_remaining = sqlc.arg(units)::bigint THEN sqlc.arg(at)::timestamptz ELSE emptied_at END
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid AND customer_id = sqlc.arg(customer_id)::uuid;

-- name: ListWalletTransactionsByCustomer :many
-- A customer's movements in one currency, newest first.
SELECT * FROM billing.wallet_transactions
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = sqlc.arg(customer_id)::uuid
  AND currency = sqlc.arg(currency)::text
  AND (sqlc.narg(after_at)::timestamptz IS NULL
   OR (created_at, id) < (sqlc.narg(after_at)::timestamptz, sqlc.narg(after_id)::uuid))
ORDER BY created_at DESC, id DESC
LIMIT sqlc.arg(row_limit)::int;

-- name: ListWalletTransactionsByIDs :many
-- A customer's named movements, newest first.
SELECT * FROM billing.wallet_transactions
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = ANY(sqlc.arg(ids)::uuid[])
  AND customer_id = sqlc.arg(customer_id)::uuid
ORDER BY created_at DESC, id DESC;

-- name: ListWalletTransactionsAtKey :many
-- An operation's movements of a type at its key, whatever grants they drew: a
-- replay finds them before it chooses grants.
SELECT * FROM billing.wallet_transactions
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = sqlc.arg(customer_id)::uuid
  AND currency = sqlc.arg(currency)::text AND type = sqlc.arg(type)::text
  AND operation = sqlc.arg(operation)::text AND source = sqlc.arg(source)::text AND source_id = sqlc.arg(source_id)::text
ORDER BY created_at, id;

-- name: SumSpendAtKey :one
-- What an operation spent from grants and accrued as owed at its key, and in
-- how many movements: a spend is one movement per grant drawn, so only the sum
-- is the operation's amount.
SELECT (COALESCE(-sum(amount) FILTER (WHERE type = 'spend'), 0) + COALESCE(sum(owed) FILTER (WHERE type = 'owed_accrual'), 0))::bigint AS total,
       count(*)::bigint AS transactions
FROM billing.wallet_transactions
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = sqlc.arg(customer_id)::uuid
  AND currency = sqlc.arg(currency)::text AND type IN ('spend', 'owed_accrual')
  AND operation = sqlc.arg(operation)::text AND source = sqlc.arg(source)::text AND source_id = sqlc.arg(source_id)::text;

-- name: ListWalletTransactionsAtSource :many
-- The movements at one source, oldest first: a usage invoice payment's
-- chargebacks and won disputes at (_, usage_payment:<id>, reversal id).
SELECT * FROM billing.wallet_transactions
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = sqlc.arg(customer_id)::uuid AND source = sqlc.arg(source)::text
ORDER BY created_at, id;

-- name: ListGrantUnitScales :many
-- The scale each of the merchant's own units' grants were written at.
SELECT DISTINCT unit::text AS unit, unit_scale::int AS scale
FROM billing.wallet_grants
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND unit <> ALL(sqlc.arg(registry)::text[])
ORDER BY 1, 2;

-- name: ListGrantDrifts :many
-- Grants whose remaining units disagree with the transactions naming them.
SELECT l.id, l.customer_id, l.unit, l.units_remaining AS stored, COALESCE(x.amount, 0)::bigint AS logged
FROM billing.wallet_grants l
LEFT JOIN (SELECT grant_id, sum(amount) AS amount FROM billing.wallet_transactions
    WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND grant_id IS NOT NULL GROUP BY grant_id) x ON x.grant_id = l.id
WHERE l.merchant_id = sqlc.arg(merchant_id)::uuid AND l.units_remaining <> COALESCE(x.amount, 0)
ORDER BY l.unit, l.id;

-- name: ListBalanceDrifts :many
-- Balances whose amount or owed disagree with their transactions, a
-- transaction with no account included.
SELECT COALESCE(b.customer_id, x.customer_id)::uuid AS customer_id, COALESCE(b.currency, x.currency)::text AS currency,
       COALESCE(b.balance, 0)::bigint AS stored_amount, COALESCE(x.amount, 0)::bigint AS logged_amount,
       COALESCE(b.owed, 0)::bigint AS stored_owed, COALESCE(x.owed, 0)::bigint AS logged_owed,
       (b.customer_id IS NOT NULL)::boolean AS kept
FROM (SELECT * FROM billing.money_accounts WHERE merchant_id = sqlc.arg(merchant_id)::uuid) b
FULL JOIN (SELECT customer_id, currency, sum(amount) AS amount, sum(owed) AS owed FROM billing.wallet_transactions
    WHERE merchant_id = sqlc.arg(merchant_id)::uuid GROUP BY customer_id, currency) x
  ON x.customer_id = b.customer_id AND x.currency = b.currency
WHERE b.customer_id IS NULL OR COALESCE(x.amount, 0) <> b.balance OR COALESCE(x.owed, 0) <> b.owed
ORDER BY 2, 1;

-- name: GetGrantUnitScale :one
-- The scale a unit's grants were written at, once it has one.
SELECT unit_scale::int AS scale FROM billing.wallet_grants
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND unit = sqlc.arg(unit)::text
LIMIT 1;
