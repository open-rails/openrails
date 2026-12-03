-- Stored cards a vault must be asked about (basis_theory and platform custody).
-- The ahead-of-renewal pass reads only billing.stored_card_checks, which
-- subscription and default-card changes fill; cards whose holder updates them
-- in place never appear.

-- CROSS-MERCHANT: a page of the cards marked for a look (due at -infinity),
-- leaving out merchants this pass already failed. A look moves every card it
-- reads, so the next page is new cards.
-- name: ListMarkedStoredCardChecks :many
SELECT merchant_id, payment_method_id
FROM billing.stored_card_checks
WHERE due_at = '-infinity' AND merchant_id <> ALL(sqlc.arg(skip_merchant_ids)::uuid[])
LIMIT sqlc.arg(row_limit)::int;

-- CROSS-MERCHANT: a page of the planned checks due by now, oldest first,
-- after the (due_at, merchant, card) cursor.
-- name: ListPlannedStoredCardChecks :many
SELECT merchant_id, payment_method_id, due_at
FROM billing.stored_card_checks
WHERE due_at > '-infinity' AND due_at <= sqlc.arg(now)::timestamptz
  AND (due_at, merchant_id, payment_method_id) > (sqlc.arg(after_due_at)::timestamptz, sqlc.arg(after_merchant_id)::uuid, sqlc.arg(after_payment_method_id)::uuid)
ORDER BY due_at, merchant_id, payment_method_id
LIMIT sqlc.arg(row_limit)::int;

-- A vault's card settings changed: a page, after the cursor, of its active
-- cards a live subscription renews on, each due for a look by due_at, when
-- every replica serves the change.
-- name: MarkVaultStoredCardChecks :many
INSERT INTO billing.stored_card_checks (merchant_id, payment_method_id, due_at)
SELECT pm.merchant_id, pm.id, sqlc.arg(due_at)::timestamptz
FROM billing.custodians v
JOIN billing.payment_methods pm ON pm.merchant_id = v.merchant_id AND pm.custodian_id = v.id
WHERE v.merchant_id = sqlc.arg(merchant_id)::uuid AND v.key = sqlc.arg(custodian_key)::text
  AND pm.custodian IN ('basis_theory', 'platform') AND pm.status = 'active'
  AND pm.id > sqlc.arg(after_payment_method_id)::uuid
  AND EXISTS (SELECT 1 FROM billing.subscriptions s
      LEFT JOIN billing.customers cu ON cu.merchant_id = s.merchant_id AND cu.id = s.customer_id AND s.payment_method_id IS NULL AND s.price_id IS NOT NULL AND s.card_subscription
      WHERE s.merchant_id = pm.merchant_id AND s.customer_id = pm.customer_id
        AND COALESCE(s.payment_method_id, cu.default_payment_method_id) = pm.id
        AND s.deleted_at IS NULL AND s.status IN ('active', 'past_due', 'awaiting_method')
        AND s.current_period_ends_at IS NOT NULL)
ORDER BY pm.id
LIMIT sqlc.arg(row_limit)::int
ON CONFLICT (merchant_id, payment_method_id) DO UPDATE SET due_at = LEAST(stored_card_checks.due_at, EXCLUDED.due_at)
RETURNING payment_method_id;

-- name: PlanStoredCardCheck :execrows
UPDATE billing.stored_card_checks SET due_at = sqlc.arg(due_at)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id) AND payment_method_id = sqlc.arg(payment_method_id);

-- name: DeleteStoredCardCheck :execrows
DELETE FROM billing.stored_card_checks
WHERE merchant_id = sqlc.arg(merchant_id) AND payment_method_id = sqlc.arg(payment_method_id);

-- The next renewal a card pays, as a subscription's own card or the default
-- it follows; none when no live subscription renews on it.
-- name: StoredCardNextRenewal :many
SELECT s.current_period_ends_at::timestamptz AS renews_at
FROM billing.payment_methods pm
JOIN billing.subscriptions s ON s.merchant_id = pm.merchant_id AND s.customer_id = pm.customer_id
LEFT JOIN billing.customers cu ON cu.merchant_id = s.merchant_id AND cu.id = s.customer_id AND s.payment_method_id IS NULL AND s.price_id IS NOT NULL AND s.card_subscription
WHERE pm.merchant_id = sqlc.arg(merchant_id)::uuid AND pm.id = sqlc.arg(payment_method_id)::uuid
  AND COALESCE(s.payment_method_id, cu.default_payment_method_id) = pm.id
  AND s.deleted_at IS NULL AND s.status IN ('active', 'past_due', 'awaiting_method')
  AND s.current_period_ends_at IS NOT NULL
ORDER BY s.current_period_ends_at
LIMIT 1;

-- A card is checked when its holder answered, refused it for good, or could
-- not take its answer. Every check moves the stamp forward, even on a clock
-- that has not: the next request's key names the card's last check.
-- name: StampAccountUpdaterChecked :execrows
UPDATE billing.payment_methods
SET account_updater_checked_at = GREATEST(sqlc.arg(checked_at)::timestamptz, account_updater_checked_at + interval '1 microsecond')
WHERE merchant_id = sqlc.arg(merchant_id) AND id = sqlc.arg(id);

-- Whether an open finding holds a vault's checks (its key was refused).
-- name: StoredCardVaultHeld :one
SELECT EXISTS (
    SELECT 1 FROM billing.operator_findings
    WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND finding_type = sqlc.arg(finding_type)::text
      AND psp_id IS NULL AND cause_key = sqlc.arg(subject_key)::text
      AND resolved_at IS NULL
)::bool;

-- The vault answered again: its refused-key finding is over.
-- name: ResolveStoredCardVaultHold :many
UPDATE billing.operator_findings
SET resolution = 'enforced', resolved_at = now(), updated_at = now()
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND finding_type = sqlc.arg(finding_type)::text
  AND psp_id IS NULL AND cause_key = sqlc.arg(subject_key)::text
  AND resolved_at IS NULL
RETURNING id;

-- The merchants with an active subscription renewing in (now, horizon]
-- whose card's month ends at or before the renewal: a page after the cursor.
-- name: ListExpiringCardMerchants :many
SELECT DISTINCT s.merchant_id FROM billing.subscriptions s
LEFT JOIN billing.customers cu ON cu.merchant_id = s.merchant_id AND cu.id = s.customer_id AND s.payment_method_id IS NULL AND s.price_id IS NOT NULL AND s.card_subscription
JOIN billing.payment_methods pm ON pm.merchant_id = s.merchant_id
 AND pm.id = COALESCE(s.payment_method_id, cu.default_payment_method_id)
WHERE s.status = 'active' AND s.deleted_at IS NULL
  AND s.current_period_ends_at > sqlc.arg(now)::timestamptz AND s.current_period_ends_at <= sqlc.arg(horizon)::timestamptz
  AND pm.status = 'active' AND pm.card_exp_year IS NOT NULL AND pm.card_exp_month IS NOT NULL
  AND (make_date(pm.card_exp_year, pm.card_exp_month, 1) + interval '1 month') AT TIME ZONE 'UTC' <= s.current_period_ends_at
  AND s.merchant_id > sqlc.arg(after_merchant_id)::uuid
ORDER BY s.merchant_id
LIMIT sqlc.arg(merchant_limit)::int;

-- One merchant's active subscriptions renewing in (now, horizon] whose card's
-- month ends at or before the renewal, a page after the cursor.
-- name: ListExpiringCardRenewals :many
SELECT s.id FROM billing.subscriptions s
LEFT JOIN billing.customers cu ON cu.merchant_id = s.merchant_id AND cu.id = s.customer_id AND s.payment_method_id IS NULL AND s.price_id IS NOT NULL AND s.card_subscription
JOIN billing.payment_methods pm ON pm.merchant_id = s.merchant_id
 AND pm.id = COALESCE(s.payment_method_id, cu.default_payment_method_id)
WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid AND s.status = 'active' AND s.deleted_at IS NULL
  AND s.current_period_ends_at > sqlc.arg(now)::timestamptz AND s.current_period_ends_at <= sqlc.arg(horizon)::timestamptz
  AND pm.status = 'active' AND pm.card_exp_year IS NOT NULL AND pm.card_exp_month IS NOT NULL
  AND (make_date(pm.card_exp_year, pm.card_exp_month, 1) + interval '1 month') AT TIME ZONE 'UTC' <= s.current_period_ends_at
  AND s.id > sqlc.arg(after_id)::uuid
ORDER BY s.id
LIMIT sqlc.arg(row_limit)::int;
