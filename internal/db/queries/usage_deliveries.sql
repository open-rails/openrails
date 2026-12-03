-- name: CreateUsageDelivery :one
INSERT INTO billing.usage_deliveries (merchant_id, stream_id, customer_ids, events)
VALUES ($1, $2, $3, $4)
RETURNING id;

-- name: ListStreamUsageDeliveries :many
SELECT id FROM billing.usage_deliveries
WHERE merchant_id = $1 AND stream_id = $2 AND parked_at IS NULL
ORDER BY id
LIMIT sqlc.arg(row_limit)::int;

-- name: LockUsageDelivery :one
SELECT * FROM billing.usage_deliveries WHERE merchant_id = $1 AND id = $2 FOR UPDATE;

-- name: DeleteUsageDelivery :exec
DELETE FROM billing.usage_deliveries WHERE merchant_id = $1 AND id = $2;

-- name: MarkUsageDeliveryAmbiguous :exec
-- An attempt that may reach ClickHouse marks the envelope before it sends,
-- in a transaction of its own, so a crash mid-insert still leaves the mark.
UPDATE billing.usage_deliveries SET ambiguous_since = now()
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid AND ambiguous_since IS NULL AND parked_at IS NULL;

-- name: ParkUsageDelivery :exec
-- An envelope past the resend horizon is parked: never inserted or resent.
UPDATE billing.usage_deliveries SET parked_at = now() WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid AND parked_at IS NULL;

-- name: PendingUsageDeliveryCustomers :many
SELECT DISTINCT ids.customer_id::uuid AS customer_id
FROM billing.usage_deliveries d
CROSS JOIN LATERAL unnest(d.customer_ids) AS ids(customer_id)
WHERE d.merchant_id = $1 AND d.customer_ids && sqlc.arg(customer_ids)::uuid[] AND d.parked_at IS NULL
  AND ids.customer_id = ANY(sqlc.arg(customer_ids)::uuid[]);

-- name: ListUsageAwaitingDelivery :many
-- The envelopes awaiting delivery (not parked) that carry any of these
-- customers' usage: balance and spend reads count it until the store takes
-- it.
SELECT events FROM billing.usage_deliveries
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_ids && sqlc.arg(customer_ids)::uuid[] AND parked_at IS NULL;

-- name: HasPendingUsageDeliveries :one
SELECT EXISTS (SELECT 1 FROM billing.usage_deliveries WHERE merchant_id = $1 AND parked_at IS NULL);

-- name: ListDueUsageDeliveries :many
SELECT merchant_id, id, created_at FROM billing.usage_deliveries
WHERE created_at < sqlc.arg(before)::timestamptz AND parked_at IS NULL
  AND (sqlc.narg(after_at)::timestamptz IS NULL OR (created_at, merchant_id, id) >
       (sqlc.narg(after_at)::timestamptz, sqlc.narg(after_merchant_id)::uuid, sqlc.narg(after_id)::uuid))
ORDER BY created_at, merchant_id, id
LIMIT sqlc.arg(row_limit)::int;

-- name: UsageDeliveriesDueBefore :one
SELECT EXISTS (SELECT 1 FROM billing.usage_deliveries WHERE created_at < sqlc.arg(before)::timestamptz AND parked_at IS NULL);

-- name: LockCustomerUsageDeliveries :many
SELECT id, events FROM billing.usage_deliveries
WHERE merchant_id = $1 AND customer_ids @> ARRAY[sqlc.arg(customer_id)::uuid]
ORDER BY id FOR UPDATE;

-- name: UpdateUsageDeliveryEvents :exec
UPDATE billing.usage_deliveries SET events = $3 WHERE merchant_id = $1 AND id = $2;

-- name: CountMerchantUsageDeliveries :one
SELECT count(*)::bigint FROM billing.usage_deliveries WHERE merchant_id = $1;

-- name: PurgeMerchantUsageDeliveries :exec
DELETE FROM billing.usage_deliveries WHERE merchant_id = $1;

-- name: ShareUsageDeliveryCustomers :exec
SELECT pg_advisory_xact_lock_shared(hashtextextended('usage-delivery:' || sqlc.arg(merchant_id)::uuid::text || ':' || customer_id::text, 0))
FROM (SELECT DISTINCT unnest(sqlc.arg(customer_ids)::uuid[]) AS customer_id ORDER BY customer_id) customers;

-- name: LockUsageDeliveryCustomer :exec
SELECT pg_advisory_xact_lock(hashtextextended('usage-delivery:' || sqlc.arg(merchant_id)::uuid::text || ':' || sqlc.arg(customer_id)::uuid::text, 0));
