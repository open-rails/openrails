-- billing.money_settings: per-(merchant, customer, currency) spend policy and
-- money-in state. Amounts use the currency's registry scale; currency is a
-- system code.

-- name: GetMoneyAccountSettings :one
SELECT * FROM billing.money_settings
WHERE merchant_id = $1 AND customer_id = $2 AND currency = sqlc.arg(currency)
LIMIT 1;

-- name: ListMoneyAccountSettingsByCustomer :many
SELECT * FROM billing.money_settings
WHERE merchant_id = $1 AND customer_id = $2
ORDER BY currency;

-- name: GetAdmissionCapacity :one
-- Affordability snapshot in one point lookup: the customer's balance and
-- what it owes, pending usage, and money_settings (missing = prepaid, no
-- credit line); the running charges' accrual is balance.Accrued's.
SELECT
    b.amount AS balance,
    COALESCE((SELECT SUM(p.amount) FROM billing.usage_totals p
              WHERE p.merchant_id = b.merchant_id AND p.customer_id = b.customer_id AND p.currency = b.currency), 0)::bigint AS pending,
    -- A revoked collection agreement leaves only the balance to spend.
    CASE WHEN s.collection_revoked_at IS NULL THEN COALESCE(s.billing_mode, 'prepaid') ELSE 'prepaid' END::text AS billing_mode,
    COALESCE(s.credit_limit_amount, 0)::bigint AS credit_limit_amount,
    COALESCE(s.credit_limit_override, false)::boolean AS credit_limit_override,
    GREATEST(b.owed, 0)::bigint AS outstanding_owed
FROM billing.balances b
LEFT JOIN billing.money_settings s
  ON s.merchant_id = b.merchant_id
 AND s.customer_id = b.customer_id
 AND s.currency = b.currency
WHERE b.merchant_id = sqlc.arg(merchant_id)::uuid
  AND b.customer_id = sqlc.arg(customer_id)::uuid
  AND b.currency = sqlc.arg(currency)::text;

-- name: ListViewCapacities :many
-- GetAdmissionCapacity for many customers in one currency, as gates' views
-- start from. A customer with no balance row has none.
SELECT
    c.id::uuid AS customer_id,
    COALESCE(b.amount, 0)::bigint AS balance,
    COALESCE((SELECT SUM(p.amount) FROM billing.usage_totals p
              WHERE p.merchant_id = sqlc.arg(merchant_id)::uuid AND p.customer_id = c.id AND p.currency = sqlc.arg(currency)::text), 0)::bigint AS pending,
    CASE WHEN s.collection_revoked_at IS NULL THEN COALESCE(s.billing_mode, 'prepaid') ELSE 'prepaid' END::text AS billing_mode,
    COALESCE(s.credit_limit_amount, 0)::bigint AS credit_limit_amount,
    COALESCE(s.credit_limit_override, false)::boolean AS credit_limit_override,
    GREATEST(COALESCE(b.owed, 0), 0)::bigint AS outstanding_owed
FROM unnest(sqlc.arg(customer_ids)::uuid[]) AS c(id)
LEFT JOIN billing.balances b
  ON b.merchant_id = sqlc.arg(merchant_id)::uuid AND b.customer_id = c.id AND b.currency = sqlc.arg(currency)::text
LEFT JOIN billing.money_settings s
  ON s.merchant_id = sqlc.arg(merchant_id)::uuid AND s.customer_id = c.id AND s.currency = sqlc.arg(currency)::text;

-- name: LockMoneyAccountSettings :one
SELECT * FROM billing.money_settings
WHERE merchant_id = $1 AND customer_id = $2 AND currency = sqlc.arg(currency)
FOR UPDATE;

-- name: InsertMoneyAccountSettingsIfAbsent :execrows
-- Default settings row in the given billing mode; no-op when the row exists.
INSERT INTO billing.money_settings (
    merchant_id, customer_id, currency, billing_mode, created_at, updated_at
) VALUES ($1, $2, sqlc.arg(currency), $3, sqlc.arg(now), sqlc.arg(now))
ON CONFLICT (merchant_id, customer_id, currency) DO NOTHING;

-- name: UpsertMoneyAccountSettings :exec
INSERT INTO billing.money_settings (
    merchant_id, customer_id, currency, billing_mode,
    created_at, updated_at
) VALUES ($1, $2, sqlc.arg(currency), $3, $4, $5)
ON CONFLICT (merchant_id, customer_id, currency) DO UPDATE SET
    billing_mode = EXCLUDED.billing_mode,
    updated_at = EXCLUDED.updated_at;

-- name: SetMoneyAccountCreditLimit :exec
-- Admin-only credit-line setter, not part of UpsertMoneyAccountSettings. The
-- settings row must already exist.
UPDATE billing.money_settings
SET credit_limit_amount = sqlc.arg(credit_limit)::bigint, credit_limit_override = true, updated_at = sqlc.arg(now)
WHERE merchant_id = $1 AND customer_id = $2 AND currency = sqlc.arg(currency);

-- name: SetMoneyAccountDefaultPaymentMethod :many
-- The customer's default card in the currency; returns the one it replaced.
WITH prior AS (
    SELECT default_payment_method_id FROM billing.money_settings
    WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = sqlc.arg(customer_id)::uuid AND currency = sqlc.arg(currency)::text
    FOR UPDATE
)
UPDATE billing.money_settings ms
SET default_payment_method_id = sqlc.narg(payment_method_id)::uuid,
    updated_at = sqlc.arg(now)
FROM prior
WHERE ms.merchant_id = sqlc.arg(merchant_id)::uuid
  AND ms.customer_id = sqlc.arg(customer_id)::uuid
  AND ms.currency = sqlc.arg(currency)::text
RETURNING prior.default_payment_method_id AS prior_payment_method_id;

-- name: RevokeMoneyCollection :exec
-- The customer revoked its collection agreement in the currency.
UPDATE billing.money_settings
SET collection_revoked_at = sqlc.arg(now)::timestamptz, updated_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = sqlc.arg(customer_id)::uuid AND currency = sqlc.arg(currency)::text;

-- name: RestoreMoneyCollection :execrows
-- A new collection agreement in the currency: the merchant's billing mode
-- applies again.
UPDATE billing.money_settings
SET collection_revoked_at = NULL, updated_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = sqlc.arg(customer_id)::uuid AND currency = sqlc.arg(currency)::text
  AND collection_revoked_at IS NOT NULL;

-- name: SetMoneyAccountTier :exec
-- Sets the host-assigned account tier.
UPDATE billing.money_settings
SET tier = NULLIF(sqlc.arg(tier)::text, ''), updated_at = sqlc.arg(now)
WHERE merchant_id = $1 AND customer_id = $2 AND currency = sqlc.arg(currency);


-- name: ListCustomersBalanceCurrencies :many
-- Every currency each customer holds a balance, settings, pending charges or
-- an unpaid usage invoice in: at most one row per customer and registered
-- currency, which bounds row_limit.
SELECT DISTINCT customer_id::uuid AS customer_id, currency::text AS currency
FROM (
    SELECT customer_id, currency FROM billing.balances
    WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = ANY(sqlc.arg(customer_ids)::uuid[])
    UNION ALL
    SELECT customer_id, currency FROM billing.money_settings
    WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = ANY(sqlc.arg(customer_ids)::uuid[])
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

-- name: ListCustomersMoneyAccounts :many
-- The named customers' balances and what they owe, one row per customer and
-- currency.
SELECT b.customer_id::uuid AS customer_id, b.currency, b.amount, b.owed
FROM billing.balances b
WHERE b.merchant_id = sqlc.arg(merchant_id)::uuid AND b.customer_id = ANY(sqlc.arg(customer_ids)::uuid[])
ORDER BY b.customer_id, b.currency
LIMIT sqlc.arg(row_limit)::int;

-- name: ListCustomersMoneySettings :many
-- At most one row per customer and registered currency.
SELECT * FROM billing.money_settings
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = ANY(sqlc.arg(customer_ids)::uuid[])
ORDER BY customer_id, currency
LIMIT sqlc.arg(row_limit)::int;

-- name: ListCustomerSettingsAccounts :many
-- The customers' credit limits and trust levels, by currency. A customer has
-- at most one row per registered currency, which bounds row_limit.
SELECT customer_id, currency, credit_limit_amount, credit_limit_override, tier FROM billing.money_settings
WHERE merchant_id = sqlc.arg(merchant_id) AND customer_id = ANY(sqlc.arg(customer_ids)::uuid[])
  AND (credit_limit_override OR tier IS NOT NULL)
ORDER BY customer_id, currency
LIMIT sqlc.arg(row_limit)::int;

-- name: ListDefaultPaymentMethodsByCustomers :many
-- Each customer's default card per currency.
SELECT customer_id, currency, default_payment_method_id::uuid AS default_payment_method_id
FROM billing.money_settings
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
