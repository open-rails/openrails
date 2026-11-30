-- name: RecoverSubscriptionStart :execrows
-- A start its source did not record, as its provider's record or a later
-- book states it: never after the evidence that it had begun (its
-- first_seen_at, a paid bill of it).
UPDATE billing.subscriptions s
SET started_at = sqlc.arg(started_at)::timestamptz, lifecycle_rev = s.lifecycle_rev + 1, updated_at = sqlc.arg(now)::timestamptz
WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid AND s.id = sqlc.arg(id)::uuid AND s.started_at IS NULL AND s.deleted_at IS NULL
  AND s.first_seen_at >= sqlc.arg(started_at)::timestamptz
  AND NOT EXISTS (SELECT 1 FROM billing.invoices b WHERE b.merchant_id = s.merchant_id AND b.subscription_id = s.id
                    AND b.origin = 'subscription' AND b.status = 'complete' AND b.period_starts_at < sqlc.arg(started_at)::timestamptz);

-- name: BoundSubscriptionStart :execrows
-- A date its provider states the subscription had begun by, which is not its
-- start: an unknown start's bound moves no later than it.
UPDATE billing.subscriptions s
SET first_seen_at = sqlc.arg(at)::timestamptz, lifecycle_rev = s.lifecycle_rev + 1, updated_at = sqlc.arg(now)::timestamptz
WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid AND s.id = sqlc.arg(id)::uuid AND s.started_at IS NULL AND s.deleted_at IS NULL
  AND s.first_seen_at > sqlc.arg(at)::timestamptz;

-- name: ListSubscriptionUnknowns :many
-- The named subscriptions whose price, start or end is still unknown.
SELECT id, customer_id, product_id, price_id, psp_id, rail, rail_subscription_id, status, started_at, first_seen_at, ended_at, last_seen_at
FROM billing.subscriptions
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = ANY(sqlc.arg(ids)::uuid[]) AND deleted_at IS NULL
  AND (price_id IS NULL OR started_at IS NULL OR last_seen_at IS NOT NULL)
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
