-- billing.money_accounts: per-(merchant, customer, currency) balance, spend
-- policy, trust tier and usage schedule. Amounts use the currency's registry
-- scale; currency is a system code. Any writer opens the row; a NULL
-- billing_mode is an account no settings write has chosen a mode for, read
-- as prepaid.

-- name: GetMoneyAccount :one
SELECT * FROM billing.money_accounts
WHERE merchant_id = $1 AND customer_id = $2 AND currency = sqlc.arg(currency)
LIMIT 1;

-- name: ListMoneyAccountsByCustomer :many
-- The customer's accounts a settings write chose a billing mode for.
SELECT * FROM billing.money_accounts
WHERE merchant_id = $1 AND customer_id = $2 AND billing_mode IS NOT NULL
ORDER BY currency;

-- name: GetAdmissionCapacity :one
-- Affordability snapshot in one point lookup: the customer's balance and
-- what it owes, pending usage, and its settings (no billing mode = prepaid,
-- no own credit line); the running charges' accrual is balance.Accrued's.
SELECT
    a.balance,
    COALESCE((SELECT SUM(p.amount) FROM billing.usage_totals p
              WHERE p.merchant_id = a.merchant_id AND p.customer_id = a.customer_id AND p.currency = a.currency), 0)::bigint AS pending,
    -- A revoked collection agreement leaves only the balance to spend.
    CASE WHEN a.collection_revoked_at IS NULL THEN COALESCE(a.billing_mode, 'prepaid') ELSE 'prepaid' END::text AS billing_mode,
    COALESCE(a.credit_limit_amount, 0)::bigint AS credit_limit_amount,
    GREATEST(a.owed, 0)::bigint AS outstanding_owed
FROM billing.money_accounts a
WHERE a.merchant_id = sqlc.arg(merchant_id)::uuid
  AND a.customer_id = sqlc.arg(customer_id)::uuid
  AND a.currency = sqlc.arg(currency)::text;

-- name: ListViewCapacities :many
-- GetAdmissionCapacity for many customers in one currency, as gates' views
-- start from. A customer with no account has none.
SELECT
    c.id::uuid AS customer_id,
    COALESCE(a.balance, 0)::bigint AS balance,
    COALESCE((SELECT SUM(p.amount) FROM billing.usage_totals p
              WHERE p.merchant_id = sqlc.arg(merchant_id)::uuid AND p.customer_id = c.id AND p.currency = sqlc.arg(currency)::text), 0)::bigint AS pending,
    CASE WHEN a.collection_revoked_at IS NULL THEN COALESCE(a.billing_mode, 'prepaid') ELSE 'prepaid' END::text AS billing_mode,
    COALESCE(a.credit_limit_amount, 0)::bigint AS credit_limit_amount,
    GREATEST(COALESCE(a.owed, 0), 0)::bigint AS outstanding_owed
FROM unnest(sqlc.arg(customer_ids)::uuid[]) AS c(id)
LEFT JOIN billing.money_accounts a
  ON a.merchant_id = sqlc.arg(merchant_id)::uuid AND a.customer_id = c.id AND a.currency = sqlc.arg(currency)::text;

-- name: LockMoneyAccount :one
-- Never FOR UPDATE: that would wait on the intakes holding the row by key
-- share.
SELECT * FROM billing.money_accounts
WHERE merchant_id = $1 AND customer_id = $2 AND currency = sqlc.arg(currency)
FOR NO KEY UPDATE;

-- name: ChooseMoneyAccountBillingMode :execrows
-- Opens the account in the given billing mode, or gives an open one without
-- a mode that mode; no-op when it has one.
INSERT INTO billing.money_accounts AS a (
    merchant_id, customer_id, currency, billing_mode, created_at, updated_at
) VALUES (sqlc.arg(merchant_id)::uuid, sqlc.arg(customer_id)::uuid, sqlc.arg(currency)::text, sqlc.arg(billing_mode)::text,
    sqlc.arg(now)::timestamptz, sqlc.arg(now)::timestamptz)
ON CONFLICT (merchant_id, customer_id, currency) DO UPDATE SET
    billing_mode = EXCLUDED.billing_mode, updated_at = EXCLUDED.updated_at
WHERE a.billing_mode IS NULL;

-- name: SetMoneyAccountBillingMode :exec
INSERT INTO billing.money_accounts AS a (
    merchant_id, customer_id, currency, billing_mode, created_at, updated_at
) VALUES (sqlc.arg(merchant_id)::uuid, sqlc.arg(customer_id)::uuid, sqlc.arg(currency)::text, sqlc.arg(billing_mode)::text,
    sqlc.arg(now)::timestamptz, sqlc.arg(now)::timestamptz)
ON CONFLICT (merchant_id, customer_id, currency) DO UPDATE SET
    billing_mode = EXCLUDED.billing_mode,
    updated_at = EXCLUDED.updated_at;

-- name: SetMoneyAccountCreditLimit :exec
-- Admin-only credit-line setter, not part of SetMoneyAccountBillingMode.
-- The account must already exist.
UPDATE billing.money_accounts
SET credit_limit_amount = sqlc.arg(credit_limit)::bigint, updated_at = sqlc.arg(now)
WHERE merchant_id = $1 AND customer_id = $2 AND currency = sqlc.arg(currency);

-- name: SetMoneyAccountDefaultPaymentMethod :many
-- The customer's default card in the currency; returns the one it replaced.
WITH prior AS (
    SELECT default_payment_method_id FROM billing.money_accounts
    WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = sqlc.arg(customer_id)::uuid AND currency = sqlc.arg(currency)::text
    FOR NO KEY UPDATE
)
UPDATE billing.money_accounts ms
SET default_payment_method_id = sqlc.narg(payment_method_id)::uuid,
    updated_at = sqlc.arg(now)
FROM prior
WHERE ms.merchant_id = sqlc.arg(merchant_id)::uuid
  AND ms.customer_id = sqlc.arg(customer_id)::uuid
  AND ms.currency = sqlc.arg(currency)::text
RETURNING prior.default_payment_method_id AS prior_payment_method_id;

-- name: RevokeMoneyCollection :exec
-- The customer revoked its collection agreement in the currency.
UPDATE billing.money_accounts
SET collection_revoked_at = sqlc.arg(now)::timestamptz, updated_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = sqlc.arg(customer_id)::uuid AND currency = sqlc.arg(currency)::text
  AND billing_mode IS NOT NULL;

-- name: RestoreMoneyCollection :execrows
-- A new collection agreement in the currency: the merchant's billing mode
-- applies again.
UPDATE billing.money_accounts
SET collection_revoked_at = NULL, updated_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = sqlc.arg(customer_id)::uuid AND currency = sqlc.arg(currency)::text
  AND collection_revoked_at IS NOT NULL;

-- name: SetMoneyAccountAssignedTier :exec
-- Sets or, with '', clears the tier staff assigned.
UPDATE billing.money_accounts
SET assigned_tier = NULLIF(sqlc.arg(tier)::text, ''), updated_at = sqlc.arg(now)
WHERE merchant_id = $1 AND customer_id = $2 AND currency = sqlc.arg(currency);


-- name: ListCustomersBalanceCurrencies :many
-- Every currency each customer holds a balance, settings, pending charges or
-- an unpaid usage invoice in: at most one row per customer and registered
-- currency, which bounds row_limit.
SELECT DISTINCT customer_id::uuid AS customer_id, currency::text AS currency
FROM (
    SELECT customer_id, currency FROM billing.money_accounts
    WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = ANY(sqlc.arg(customer_ids)::uuid[])
      AND (balance_opened_at IS NOT NULL OR billing_mode IS NOT NULL)
    UNION ALL
    SELECT customer_id, currency FROM billing.owed_items
    WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = ANY(sqlc.arg(customer_ids)::uuid[])
      AND invoice_id IS NULL
    UNION ALL
    SELECT customer_id, currency FROM billing.invoices
    WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = ANY(sqlc.arg(customer_ids)::uuid[])
      AND origin = 'usage' AND status IN ('open', 'processing') AND amount_paid < total
) currencies
ORDER BY customer_id, currency
LIMIT sqlc.arg(row_limit)::int;

-- name: ListCustomersBalances :many
-- The named customers' opened balances and what they owe, one row per
-- customer and currency.
SELECT a.customer_id::uuid AS customer_id, a.currency, a.balance, a.owed
FROM billing.money_accounts a
WHERE a.merchant_id = sqlc.arg(merchant_id)::uuid AND a.customer_id = ANY(sqlc.arg(customer_ids)::uuid[])
  AND a.balance_opened_at IS NOT NULL
ORDER BY a.customer_id, a.currency
LIMIT sqlc.arg(row_limit)::int;

-- name: ListCustomersMoneyAccounts :many
-- At most one row per customer and registered currency.
SELECT * FROM billing.money_accounts
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = ANY(sqlc.arg(customer_ids)::uuid[])
ORDER BY customer_id, currency
LIMIT sqlc.arg(row_limit)::int;

-- name: ListCustomerSettingsAccounts :many
-- The customers' own credit limits and assigned tiers, by currency. A
-- customer has at most one row per registered currency, which bounds
-- row_limit.
SELECT customer_id, currency, credit_limit_amount, assigned_tier FROM billing.money_accounts
WHERE merchant_id = sqlc.arg(merchant_id) AND customer_id = ANY(sqlc.arg(customer_ids)::uuid[])
  AND (credit_limit_amount IS NOT NULL OR assigned_tier IS NOT NULL)
ORDER BY customer_id, currency
LIMIT sqlc.arg(row_limit)::int;

-- name: ListDefaultPaymentMethodsByCustomers :many
-- Each customer's default card per currency.
SELECT customer_id, currency, default_payment_method_id::uuid AS default_payment_method_id
FROM billing.money_accounts
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = ANY(sqlc.arg(customer_ids)::uuid[])
  AND default_payment_method_id IS NOT NULL;

-- name: GetPendingUsage :one
-- A customer's usage not yet posted, at its provisional prices.
SELECT COALESCE(SUM(p.amount), 0)::bigint AS pending FROM billing.usage_totals p
WHERE p.merchant_id = sqlc.arg(merchant_id)::uuid AND p.customer_id = sqlc.arg(customer_id)::uuid AND p.currency = sqlc.arg(currency)::text;

-- name: ListAccruingRunningCharges :many
-- Customers' running charges in a currency with accrual not yet posted: what
-- ledger.Accrued prices.
SELECT customer_id, rate_per_hour, started_at, stopped_at, posted_amount
FROM billing.running_charges
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = ANY(sqlc.arg(customer_ids)::uuid[])
  AND currency = sqlc.arg(currency)::text AND stopped_at IS DISTINCT FROM posted_through_at
ORDER BY customer_id, id;
