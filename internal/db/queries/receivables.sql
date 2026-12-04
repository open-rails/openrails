-- billing.receivables: per (merchant, customer, registry currency) what is
-- owed (amount_due), the terms it is billed on, the trust tier and the
-- arrears schedule; billing.wallets: what a unit holds; billing.usage_accounts:
-- whether usage awaits posting. Admission reads them in one row. Any writer opens a receivable; a NULL billing_mode is one no
-- settings write has chosen a mode for, read as prepaid.

-- name: GetReceivable :one
SELECT * FROM billing.receivables
WHERE merchant_id = $1 AND customer_id = $2 AND currency = sqlc.arg(currency)
LIMIT 1;

-- name: ListReceivablesByCustomer :many
-- The customer's receivables a settings write chose a billing mode for, or
-- that usage billing anchored.
SELECT * FROM billing.receivables
WHERE merchant_id = $1 AND customer_id = $2 AND (billing_mode IS NOT NULL OR usage_billing_anchor IS NOT NULL)
ORDER BY currency;

-- name: GetAdmissionCapacity :one
-- Affordability snapshot in one point lookup: the customer's wallet balance
-- and what it owes, whether usage awaits posting, and its settings (no
-- billing mode = prepaid, no own credit line); pending usage is the event
-- store's, the running charges' accrual balance.Accrued's. No row when the
-- customer has neither a wallet nor a receivable in the currency.
SELECT
    COALESCE(w.balance, 0)::bigint AS balance,
    (u.post_due_at IS NOT NULL)::boolean AS queued,
    -- A revoked collection agreement leaves only the wallet to spend.
    CASE WHEN c.collection_revoked_at IS NULL THEN COALESCE(r.billing_mode, 'prepaid') ELSE 'prepaid' END::text AS billing_mode,
    COALESCE(r.credit_limit, 0)::bigint AS credit_limit,
    COALESCE(r.amount_due, 0)::bigint AS amount_due
FROM billing.customers c
LEFT JOIN billing.wallets w ON w.merchant_id = c.merchant_id AND w.customer_id = c.id AND w.currency = sqlc.arg(currency)::text
LEFT JOIN billing.usage_accounts u ON u.merchant_id = c.merchant_id AND u.customer_id = c.id AND u.currency = sqlc.arg(currency)::text
LEFT JOIN billing.receivables r ON r.merchant_id = c.merchant_id AND r.customer_id = c.id AND r.currency = sqlc.arg(currency)::text
WHERE c.merchant_id = sqlc.arg(merchant_id)::uuid AND c.id = sqlc.arg(customer_id)::uuid
  AND (w.customer_id IS NOT NULL OR u.customer_id IS NOT NULL OR r.customer_id IS NOT NULL);

-- name: ListViewCapacities :many
-- GetAdmissionCapacity for many customers in one currency, as gates' views
-- start from. A customer with neither has none.
SELECT
    c.id::uuid AS customer_id,
    COALESCE(w.balance, 0)::bigint AS balance,
    (u.post_due_at IS NOT NULL)::boolean AS queued,
    CASE WHEN cu.collection_revoked_at IS NULL THEN COALESCE(r.billing_mode, 'prepaid') ELSE 'prepaid' END::text AS billing_mode,
    COALESCE(r.credit_limit, 0)::bigint AS credit_limit,
    COALESCE(r.amount_due, 0)::bigint AS amount_due
FROM unnest(sqlc.arg(customer_ids)::uuid[]) AS c(id)
LEFT JOIN billing.wallets w
  ON w.merchant_id = sqlc.arg(merchant_id)::uuid AND w.customer_id = c.id AND w.currency = sqlc.arg(currency)::text
LEFT JOIN billing.usage_accounts u
  ON u.merchant_id = sqlc.arg(merchant_id)::uuid AND u.customer_id = c.id AND u.currency = sqlc.arg(currency)::text
LEFT JOIN billing.receivables r
  ON r.merchant_id = sqlc.arg(merchant_id)::uuid AND r.customer_id = c.id AND r.currency = sqlc.arg(currency)::text
LEFT JOIN billing.customers cu ON cu.merchant_id = sqlc.arg(merchant_id)::uuid AND cu.id = c.id;

-- name: LockReceivable :one
-- Never FOR UPDATE: that would wait on the intakes holding the row by key
-- share.
SELECT * FROM billing.receivables
WHERE merchant_id = $1 AND customer_id = $2 AND currency = sqlc.arg(currency)
FOR NO KEY UPDATE;

-- name: ChooseReceivableBillingMode :execrows
-- Opens the receivable in the given billing mode, or gives an open one
-- without a mode that mode; no-op when it has one.
INSERT INTO billing.receivables AS a (
    merchant_id, customer_id, currency, billing_mode, created_at, updated_at
) VALUES (sqlc.arg(merchant_id)::uuid, sqlc.arg(customer_id)::uuid, sqlc.arg(currency)::text, sqlc.arg(billing_mode)::text,
    sqlc.arg(now)::timestamptz, sqlc.arg(now)::timestamptz)
ON CONFLICT (merchant_id, customer_id, currency) DO UPDATE SET
    billing_mode = EXCLUDED.billing_mode, updated_at = EXCLUDED.updated_at
WHERE a.billing_mode IS NULL;

-- name: SetReceivableBillingMode :exec
INSERT INTO billing.receivables AS a (
    merchant_id, customer_id, currency, billing_mode, created_at, updated_at
) VALUES (sqlc.arg(merchant_id)::uuid, sqlc.arg(customer_id)::uuid, sqlc.arg(currency)::text, sqlc.arg(billing_mode)::text,
    sqlc.arg(now)::timestamptz, sqlc.arg(now)::timestamptz)
ON CONFLICT (merchant_id, customer_id, currency) DO UPDATE SET
    billing_mode = EXCLUDED.billing_mode,
    updated_at = EXCLUDED.updated_at;

-- name: SetReceivableCreditLimit :exec
-- Admin-only credit-line setter, not part of SetReceivableBillingMode. The
-- receivable must already exist.
UPDATE billing.receivables
SET credit_limit = sqlc.arg(credit_limit)::bigint, updated_at = sqlc.arg(now)
WHERE merchant_id = $1 AND customer_id = $2 AND currency = sqlc.arg(currency);

-- name: SetReceivableAssignedTier :exec
-- Sets or, with '', clears the tier staff assigned, recording a change.
WITH prior AS (
    SELECT r.assigned_tier FROM billing.receivables r
    WHERE r.merchant_id = sqlc.arg(merchant_id)::uuid AND r.customer_id = sqlc.arg(customer_id)::uuid AND r.currency = sqlc.arg(currency)::text
), up AS (
    UPDATE billing.receivables r
    SET assigned_tier = NULLIF(sqlc.arg(tier)::text, ''), updated_at = sqlc.arg(now)::timestamptz
    WHERE r.merchant_id = sqlc.arg(merchant_id)::uuid AND r.customer_id = sqlc.arg(customer_id)::uuid AND r.currency = sqlc.arg(currency)::text
    RETURNING r.merchant_id, r.customer_id, r.currency, r.assigned_tier, r.earned_tier
)
INSERT INTO billing.tier_changes (merchant_id, customer_id, currency, changed_at, assigned_tier, earned_tier)
SELECT up.merchant_id, up.customer_id, up.currency, sqlc.arg(now)::timestamptz, up.assigned_tier, up.earned_tier
FROM up, prior WHERE prior.assigned_tier IS DISTINCT FROM up.assigned_tier
ON CONFLICT (merchant_id, customer_id, currency, changed_at) DO UPDATE SET assigned_tier = EXCLUDED.assigned_tier, earned_tier = EXCLUDED.earned_tier;

-- name: SetReceivableDueAlertAmount :exec
-- Sets (NULL: inherits the merchant's) the customer's own amount-due alert
-- line, opening the receivable, and re-arms the alert when it changes.
INSERT INTO billing.receivables AS a (merchant_id, customer_id, currency, due_alert_amount, created_at, updated_at)
VALUES (sqlc.arg(merchant_id)::uuid, sqlc.arg(customer_id)::uuid, sqlc.arg(currency)::text, sqlc.narg(amount)::bigint,
    sqlc.arg(now)::timestamptz, sqlc.arg(now)::timestamptz)
ON CONFLICT (merchant_id, customer_id, currency) DO UPDATE SET
    due_alert_amount = EXCLUDED.due_alert_amount,
    due_alerted_at = CASE WHEN a.due_alert_amount IS DISTINCT FROM EXCLUDED.due_alert_amount THEN NULL ELSE a.due_alerted_at END,
    updated_at = EXCLUDED.updated_at;

-- name: MoveReceivable :one
-- Moves what the customer owes by what a usage invoice write billed (+) or
-- settled (-); never below zero (the CHECK). No row before the receivable
-- opens.
UPDATE billing.receivables
SET amount_due = amount_due + sqlc.arg(amount)::bigint, updated_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = sqlc.arg(customer_id)::uuid AND currency = sqlc.arg(currency)::text
RETURNING amount_due;

-- name: AddReceivable :one
-- Opens the receivable at the customer's first amount due. PostgreSQL checks
-- the proposed row before ON CONFLICT, so a settlement goes through
-- MoveReceivable: here only one opened since that update is added to.
INSERT INTO billing.receivables AS r (merchant_id, customer_id, currency, amount_due, created_at, updated_at)
VALUES (sqlc.arg(merchant_id)::uuid, sqlc.arg(customer_id)::uuid, sqlc.arg(currency)::text, sqlc.arg(amount)::bigint,
    sqlc.arg(now)::timestamptz, sqlc.arg(now)::timestamptz)
ON CONFLICT (merchant_id, customer_id, currency) DO UPDATE SET
    amount_due = r.amount_due + EXCLUDED.amount_due, updated_at = EXCLUDED.updated_at
RETURNING amount_due;

-- name: GetReceivableDueAlert :one
-- A receivable's amount-due alert: its own line and when it was told in its
-- current crossing, NULL while armed.
SELECT amount_due, due_alert_amount, due_alerted_at FROM billing.receivables
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = sqlc.arg(customer_id)::uuid AND currency = sqlc.arg(currency)::text;

-- name: SetReceivableDueAlerted :execrows
-- Moves the alert from what a check read to what it decided (told: stamped
-- by the database clock, as the changes that re-arm it; armed: NULL); no row
-- when another check moved it first.
UPDATE billing.receivables
SET due_alerted_at = CASE WHEN sqlc.arg(told)::boolean THEN COALESCE(due_alerted_at, clock_timestamp()) END
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = sqlc.arg(customer_id)::uuid AND currency = sqlc.arg(currency)::text
  AND due_alerted_at IS NOT DISTINCT FROM sqlc.narg(read_due_alerted_at)::timestamptz;

-- name: ListInheritedDueLineReceivables :many
-- A page, after the cursor, of the customers whose receivable in currency
-- inherits the merchant's amount-due line and owes something or was told:
-- those a changed default line may tell or re-arm.
SELECT customer_id FROM billing.receivables
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND currency = sqlc.arg(currency)::text
  AND customer_id > sqlc.arg(after_customer_id)::uuid AND due_alert_amount IS NULL
  AND (amount_due > 0 OR due_alerted_at < sqlc.arg(changed_at)::timestamptz)
ORDER BY customer_id
LIMIT sqlc.arg(row_limit)::int;

-- name: RearmDueAlerts :exec
-- A changed default line re-arms the alerts of the receivables that inherit
-- it told before it changed: each is judged again at the new line, and one
-- told since is not told twice.
UPDATE billing.receivables SET due_alerted_at = NULL
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND currency = sqlc.arg(currency)::text
  AND customer_id = ANY(sqlc.arg(customer_ids)::uuid[]) AND due_alert_amount IS NULL
  AND due_alerted_at < sqlc.arg(changed_at)::timestamptz;

-- name: ListReceivableDrifts :many
-- Receivables whose amount due disagrees with what their customers' usage
-- invoices leave due, an invoice due with no receivable included.
SELECT COALESCE(r.customer_id, i.customer_id)::uuid AS customer_id, COALESCE(r.currency, i.currency)::text AS currency,
       COALESCE(r.amount_due, 0)::bigint AS stored, COALESCE(i.due, 0)::bigint AS billed
FROM (SELECT * FROM billing.receivables WHERE merchant_id = sqlc.arg(merchant_id)::uuid) r
FULL JOIN (SELECT customer_id, currency, sum(total - amount_paid) AS due FROM billing.invoices
    WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND origin = 'usage' AND status IN ('draft', 'open', 'uncollectible')
    GROUP BY customer_id, currency) i
  ON i.customer_id = r.customer_id AND i.currency = r.currency
WHERE COALESCE(i.due, 0) <> COALESCE(r.amount_due, 0)
ORDER BY 2, 1;

-- name: ListCustomersBalanceCurrencies :many
-- Every currency each customer holds a wallet, owes, or has settings in: at
-- most two rows per customer and registered currency, which bounds
-- row_limit.
SELECT DISTINCT customer_id::uuid AS customer_id, currency::text AS currency
FROM (
    SELECT customer_id, currency FROM billing.wallets
    WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = ANY(sqlc.arg(customer_ids)::uuid[])
      AND opened_at IS NOT NULL
    UNION ALL
    SELECT customer_id, currency FROM billing.receivables
    WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = ANY(sqlc.arg(customer_ids)::uuid[])
      AND (billing_mode IS NOT NULL OR amount_due > 0)
) currencies
ORDER BY customer_id, currency
LIMIT sqlc.arg(row_limit)::int;

-- name: ListCustomersReceivables :many
-- At most one row per customer and registered currency.
SELECT * FROM billing.receivables
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = ANY(sqlc.arg(customer_ids)::uuid[])
ORDER BY customer_id, currency
LIMIT sqlc.arg(row_limit)::int;

-- name: ListCustomerSettingsReceivables :many
-- The customers' own credit limits, assigned tiers and amount-due lines, by
-- currency. A customer has at most one row per registered currency, which
-- bounds row_limit.
SELECT customer_id, currency, credit_limit, assigned_tier, due_alert_amount FROM billing.receivables
WHERE merchant_id = sqlc.arg(merchant_id) AND customer_id = ANY(sqlc.arg(customer_ids)::uuid[])
  AND (credit_limit IS NOT NULL OR assigned_tier IS NOT NULL OR due_alert_amount IS NOT NULL)
ORDER BY customer_id, currency
LIMIT sqlc.arg(row_limit)::int;

-- name: ListCustomerMoneyCurrencies :many
-- Every currency the customer has a wallet or a receivable in.
SELECT currency FROM billing.wallets
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = sqlc.arg(customer_id)::uuid
UNION
SELECT currency FROM billing.receivables
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = sqlc.arg(customer_id)::uuid
ORDER BY currency;

-- name: ListAccruingRunningCharges :many
-- Customers' running charges in a currency with accrual not yet posted: what
-- ledger.Accrued prices.
SELECT customer_id, rate_per_hour, started_at, stopped_at, posted_amount
FROM billing.running_charges
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = ANY(sqlc.arg(customer_ids)::uuid[])
  AND currency = sqlc.arg(currency)::text AND stopped_at IS DISTINCT FROM posted_through_at
ORDER BY customer_id, id;
