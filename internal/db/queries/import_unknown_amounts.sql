-- name: MarkSubscriptionStartUnknown :exec
-- Its source recorded no start: started_at is the earliest evidence of it.
UPDATE billing.subscriptions SET start_known = false
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid;

-- name: RecoverSubscriptionStart :execrows
-- A start its source did not record, as its provider's record or a later
-- book states it.
UPDATE billing.subscriptions
SET started_at = sqlc.arg(started_at)::timestamptz, start_known = true, lifecycle_rev = lifecycle_rev + 1, updated_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid AND NOT start_known AND deleted_at IS NULL
  AND (ended_at IS NULL OR ended_at >= sqlc.arg(started_at)::timestamptz);

-- name: ListSubscriptionUnknowns :many
-- The named subscriptions whose price, start or end is still unknown.
SELECT id, customer_id, product_id, price_id, psp_id, rail, rail_subscription_id, status, start_known, started_at, end_known, ended_at
FROM billing.subscriptions
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = ANY(sqlc.arg(ids)::uuid[]) AND deleted_at IS NULL
  AND (price_id IS NULL OR NOT start_known OR NOT end_known)
ORDER BY id;

-- name: RestateMRRHistory :exec
-- The MRR history of subscriptions whose start or price became known,
-- written again from their start.
SELECT billing.restate_mrr_history(sqlc.arg(merchant_id)::uuid, sqlc.arg(subscription_ids)::uuid[], sqlc.arg(as_of)::timestamptz);

-- name: InsertUnpricedPurchase :one
INSERT INTO billing.unpriced_purchases (merchant_id, source_id, customer_id, psp_id, rail, transaction_id, currency, paid_at, lines, settlement, evidence)
VALUES (sqlc.arg(merchant_id)::uuid, sqlc.arg(source_id)::text, sqlc.arg(customer_id)::uuid, sqlc.arg(psp_id)::uuid, sqlc.arg(rail)::text,
        sqlc.arg(transaction_id)::text, sqlc.arg(currency)::text, sqlc.arg(paid_at)::timestamptz, sqlc.arg(lines)::jsonb,
        sqlc.narg(settlement)::jsonb, sqlc.narg(evidence)::jsonb)
ON CONFLICT DO NOTHING
RETURNING *;

-- name: GetUnpricedPurchase :one
-- The unpriced sale a source id or its rail transaction names.
SELECT * FROM billing.unpriced_purchases
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND (source_id = sqlc.arg(source_id)::text OR psp_id = sqlc.arg(psp_id)::uuid AND transaction_id = sqlc.arg(transaction_id)::text)
ORDER BY (source_id = sqlc.arg(source_id)::text) DESC
LIMIT 1;

-- name: PriceUnpricedPurchase :execrows
-- A later book stated the sale's amount: the payment that records it.
UPDATE billing.unpriced_purchases
SET payment_id = sqlc.arg(payment_id)::uuid, priced_at = sqlc.arg(now)::timestamptz, updated_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid AND payment_id IS NULL;

-- name: ListUnpricedPurchases :many
-- The named sales still without their amount.
SELECT * FROM billing.unpriced_purchases
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = ANY(sqlc.arg(ids)::uuid[]) AND payment_id IS NULL
ORDER BY id;
