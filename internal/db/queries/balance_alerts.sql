-- name: GetBalanceAlerts :one
-- An account's alert state, unlocked: when each alert was told in its
-- current crossing, NULL while armed. SetBalanceAlerts moves it.
SELECT low_alerted_at, depleted_alerted_at FROM billing.credit_balances
WHERE merchant_id=sqlc.arg(merchant_id)::uuid AND customer_id=sqlc.arg(customer_id)::uuid
  AND currency=sqlc.arg(currency)::text;

-- A check moves an account's alert state from what it read (read_*) to what
-- it decided, or finds it moved by another check first and changes nothing:
-- only an account whose alerts change is locked, until its check commits.
-- A low alert is stamped by the database clock, as the changes that re-arm it.
-- name: SetBalanceAlerts :execrows
UPDATE billing.credit_balances
SET low_alerted_at=CASE WHEN sqlc.narg(low_alerted_at)::timestamptz IS NOT NULL THEN COALESCE(low_alerted_at, clock_timestamp()) END,
    depleted_alerted_at=sqlc.narg(depleted_alerted_at)::timestamptz
WHERE merchant_id=sqlc.arg(merchant_id)::uuid AND customer_id=sqlc.arg(customer_id)::uuid
  AND currency=sqlc.arg(currency)::text
  AND low_alerted_at IS NOT DISTINCT FROM sqlc.narg(read_low_alerted_at)::timestamptz
  AND depleted_alerted_at IS NOT DISTINCT FROM sqlc.narg(read_depleted_alerted_at)::timestamptz;

-- name: RearmLowBalanceAlerts :exec
-- A changed low line re-arms its currency's low alert.
UPDATE billing.credit_balances SET low_alerted_at=NULL
WHERE merchant_id=sqlc.arg(merchant_id)::uuid AND customer_id=sqlc.arg(customer_id)::uuid
  AND currency=ANY(sqlc.arg(currencies)::text[]) AND low_alerted_at IS NOT NULL;

-- name: ListInheritedLowLineAccounts :many
-- A page, after the cursor, of the customers with an account in currency, no
-- low line of their own in it, and a low alert told before changed_at, a
-- stored balance at or under line, or usage or running charges not yet posted
-- (the stored balance leaves them out): those a changed default line may tell.
SELECT a.customer_id FROM billing.credit_balances a
JOIN billing.customers c ON c.merchant_id = a.merchant_id AND c.id = a.customer_id
WHERE a.merchant_id=sqlc.arg(merchant_id)::uuid AND a.currency=sqlc.arg(currency)::text
  AND a.customer_id > sqlc.arg(after_customer_id)::uuid
  AND NOT COALESCE(c.low_balance_amounts ? sqlc.arg(currency)::text, false)
  AND (a.low_alerted_at < sqlc.arg(changed_at)::timestamptz OR a.balance <= sqlc.arg(line)::bigint
       OR EXISTS (SELECT 1 FROM billing.usage_accounts u WHERE u.merchant_id = a.merchant_id AND u.customer_id = a.customer_id AND u.currency = a.currency AND u.post_due_at IS NOT NULL))
ORDER BY a.customer_id
LIMIT sqlc.arg(row_limit)::int;

-- name: RearmLowBalanceAlertsBefore :exec
-- A changed default line re-arms the low alerts told before it changed.
UPDATE billing.credit_balances SET low_alerted_at=NULL
WHERE merchant_id=sqlc.arg(merchant_id)::uuid AND currency=sqlc.arg(currency)::text
  AND customer_id=ANY(sqlc.arg(customer_ids)::uuid[]) AND low_alerted_at < sqlc.arg(changed_at)::timestamptz;

-- name: LockBalanceCustomers :exec
SELECT id FROM billing.customers
WHERE merchant_id=sqlc.arg(merchant_id)::uuid AND id=ANY(sqlc.arg(customer_ids)::uuid[])
ORDER BY id FOR NO KEY UPDATE;

-- name: ListUsageBalanceAccounts :many
-- The first usage opens a zero balance. A prepaid threshold crossing needs
-- past funding or an active running charge with its own spending floor.
SELECT b.customer_id::uuid FROM billing.credit_balances b
WHERE b.merchant_id=sqlc.arg(merchant_id)::uuid AND b.customer_id=ANY(sqlc.arg(customer_ids)::uuid[])
  AND b.currency=sqlc.arg(currency)::text
  AND (EXISTS (
      SELECT 1 FROM billing.credit_transactions x
      WHERE x.merchant_id=b.merchant_id AND x.customer_id=b.customer_id AND x.currency=b.currency AND x.amount > 0
  ) OR EXISTS (
      SELECT 1 FROM billing.usage_sessions r
      WHERE r.merchant_id=b.merchant_id AND r.customer_id=b.customer_id AND r.currency=b.currency AND r.stopped_at IS NULL
  ));

-- name: NextBalanceCreditExpiry :one
SELECT expires_at FROM billing.credit_grants
WHERE merchant_id=sqlc.arg(merchant_id)::uuid AND customer_id=sqlc.arg(customer_id)::uuid
  AND currency = sqlc.arg(currency)::text AND expires_at IS NOT NULL AND remaining > 0
ORDER BY expires_at LIMIT 1;

-- name: ListBalanceDeadlineAccounts :many
SELECT customer_id, currency FROM billing.usage_sessions
WHERE merchant_id=sqlc.arg(merchant_id)::uuid AND stopped_at IS NULL
UNION
SELECT customer_id, currency FROM billing.credit_grants
WHERE merchant_id=sqlc.arg(merchant_id)::uuid AND expires_at IS NOT NULL AND remaining > 0
ORDER BY customer_id, currency;

-- name: ListUsageBalanceAlertState :many
-- Bulk alert state, customer low line, active running charges and expiring
-- grants for screening usage balance checks outside a write transaction.
SELECT
    w.customer_id::uuid AS customer_id,
    w.low_alerted_at,
    w.depleted_alerted_at,
    COALESCE(c.low_balance_amounts ->> sqlc.arg(currency)::text, '')::text AS own_low_amount,
    EXISTS (
        SELECT 1 FROM billing.usage_sessions r
        WHERE r.merchant_id = w.merchant_id AND r.customer_id = w.customer_id
          AND r.currency = w.currency AND r.stopped_at IS NULL
    )::boolean AS has_running_charge,
    EXISTS (
        SELECT 1 FROM billing.credit_grants g
        WHERE g.merchant_id = w.merchant_id AND g.customer_id = w.customer_id
          AND g.currency = w.currency AND g.expires_at IS NOT NULL AND g.remaining > 0
    )::boolean AS has_expiring_grant
FROM billing.credit_balances w
LEFT JOIN billing.customers c ON c.merchant_id = w.merchant_id AND c.id = w.customer_id
WHERE w.merchant_id = sqlc.arg(merchant_id)::uuid
  AND w.currency = sqlc.arg(currency)::text
  AND w.customer_id = ANY(sqlc.arg(customer_ids)::uuid[]);
