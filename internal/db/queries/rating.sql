-- Rating at intake: the metered prices an event type uses, and the
-- period anchor.

-- Every meter of an event type that has a metered price, with its terms.
-- name: ListUsageRatingCards :many
SELECT cm.key AS meter_key,
       COALESCE(NULLIF(cm.value_property, ''), cm.key)::text AS value_property,
       COALESCE(NULLIF(cm.aggregation, ''), 'sum')::text AS aggregation,
       cm.group_by,
       price.public_id AS price_id,
       price.currency,
       price.metered_terms
FROM billing.catalog_meters cm
JOIN billing.prices price
  ON price.merchant_id = cm.merchant_id AND price.meter_key = cm.key
 AND price.kind = 'metered' AND NOT price.archived
WHERE cm.merchant_id = sqlc.arg(merchant_id)::uuid
  AND COALESCE(NULLIF(cm.event_type, ''), cm.key) = sqlc.arg(event_type)::text
ORDER BY cm.key;

-- A customer's first recorded activity in a currency: its first units-book transfer or
-- the opening of its balance account. Anniversary periods are anchored on it.
-- name: GetCustomerPeriodAnchor :one
-- The anchor of a customer's anniversary usage periods: when its balance in
-- the currency opened, else when it was created.
SELECT COALESCE((SELECT b.created_at FROM billing.balances b
    WHERE b.merchant_id = sqlc.arg(merchant_id)::uuid AND b.customer_id = sqlc.arg(customer_id)::uuid
      AND b.currency = sqlc.arg(currency)::text),
    (SELECT c.created_at FROM billing.customers c
    WHERE c.merchant_id = sqlc.arg(merchant_id)::uuid AND c.id = sqlc.arg(customer_id)::uuid))::timestamptz AS period_anchor;

-- name: ListCustomerPeriodAnchors :many
-- GetCustomerPeriodAnchor for many customers in one currency.
SELECT c.customer_id::uuid AS customer_id, COALESCE(b.created_at, k.created_at)::timestamptz AS period_anchor
FROM unnest(sqlc.arg(customer_ids)::uuid[]) AS c(customer_id)
LEFT JOIN billing.balances b
  ON b.merchant_id = sqlc.arg(merchant_id)::uuid AND b.customer_id = c.customer_id AND b.currency = sqlc.arg(currency)::text
LEFT JOIN billing.customers k ON k.merchant_id = sqlc.arg(merchant_id)::uuid AND k.id = c.customer_id;
