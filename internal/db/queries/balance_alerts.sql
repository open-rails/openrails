-- name: OpenBalanceAlert :execrows
INSERT INTO billing.notification_issue_revisions AS r (merchant_id, customer_id, issue_key, revision, withdrawn, source_event)
VALUES (sqlc.arg(merchant_id)::uuid, sqlc.arg(customer_id)::uuid, sqlc.arg(issue_key)::text, 1, false, sqlc.arg(source_event)::uuid)
ON CONFLICT (merchant_id, customer_id, issue_key) DO UPDATE
SET revision=r.revision+1, withdrawn=false, source_event=EXCLUDED.source_event
WHERE r.withdrawn;

-- name: CloseBalanceAlerts :exec
UPDATE billing.notification_issue_revisions SET revision=revision+1, withdrawn=true, source_event=NULL
WHERE merchant_id=sqlc.arg(merchant_id)::uuid AND customer_id=sqlc.arg(customer_id)::uuid
  AND issue_key=ANY(sqlc.arg(issue_keys)::text[]) AND NOT withdrawn;

-- name: ListOpenBalanceAlerts :many
SELECT issue_key FROM billing.notification_issue_revisions
WHERE merchant_id=sqlc.arg(merchant_id)::uuid AND customer_id=sqlc.arg(customer_id)::uuid
  AND issue_key=ANY(sqlc.arg(issue_keys)::text[]) AND NOT withdrawn;

-- name: LockBalanceCustomers :exec
SELECT id FROM billing.customers
WHERE merchant_id=sqlc.arg(merchant_id)::uuid AND id=ANY(sqlc.arg(customer_ids)::uuid[])
ORDER BY id FOR NO KEY UPDATE;

-- name: ListUsageBalanceAccounts :many
-- The first usage opens a zero balance. A prepaid threshold crossing needs
-- past funding or an active running charge with its own spending floor.
SELECT b.customer_id::uuid FROM billing.money_accounts b
WHERE b.merchant_id=sqlc.arg(merchant_id)::uuid AND b.customer_id=ANY(sqlc.arg(customer_ids)::uuid[])
  AND b.currency=sqlc.arg(currency)::text
  AND (EXISTS (
      SELECT 1 FROM billing.balance_transactions x
      WHERE x.merchant_id=b.merchant_id AND x.customer_id=b.customer_id AND x.currency=b.currency AND x.amount > 0
  ) OR EXISTS (
      SELECT 1 FROM billing.running_charges r
      WHERE r.merchant_id=b.merchant_id AND r.customer_id=b.customer_id AND r.currency=b.currency AND r.stopped_at IS NULL
  ));

-- name: NextBalanceCreditExpiry :one
SELECT expires_at FROM billing.credit_lots
WHERE merchant_id=sqlc.arg(merchant_id)::uuid AND customer_id=sqlc.arg(customer_id)::uuid
  AND unit=sqlc.arg(currency)::text AND expires_at IS NOT NULL AND units_remaining > 0
ORDER BY expires_at LIMIT 1;

-- name: ListBalanceDeadlineAccounts :many
SELECT customer_id, currency FROM billing.running_charges
WHERE merchant_id=sqlc.arg(merchant_id)::uuid AND stopped_at IS NULL
UNION
SELECT customer_id, unit AS currency FROM billing.credit_lots
WHERE merchant_id=sqlc.arg(merchant_id)::uuid AND expires_at IS NOT NULL AND units_remaining > 0
ORDER BY customer_id, currency;
