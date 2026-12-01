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
SELECT LEAST(
    (SELECT MIN(lt.created_at) FROM billing.ledger_transfers lt
     WHERE lt.merchant_id = sqlc.arg(merchant_id)::uuid AND lt.customer_id = sqlc.arg(customer_id)::uuid
       AND lt.currency = sqlc.arg(currency)::text AND lt.book = 'units'),
    (SELECT a.created_at FROM billing.ledger_accounts a
     WHERE a.merchant_id = sqlc.arg(merchant_id)::uuid AND a.customer_id = sqlc.arg(customer_id)::uuid
       AND a.currency = sqlc.arg(currency)::text AND a.account_type = 'customer_units'))::timestamptz AS period_anchor;

-- name: ListCustomerPeriodAnchors :many
-- GetCustomerPeriodAnchor for many customers in one currency.
SELECT c.customer_id::uuid AS customer_id, LEAST(
    (SELECT MIN(lt.created_at) FROM billing.ledger_transfers lt
     WHERE lt.merchant_id = sqlc.arg(merchant_id)::uuid AND lt.customer_id = c.customer_id
       AND lt.currency = sqlc.arg(currency)::text AND lt.book = 'units'),
    (SELECT a.created_at FROM billing.ledger_accounts a
     WHERE a.merchant_id = sqlc.arg(merchant_id)::uuid AND a.customer_id = c.customer_id
       AND a.currency = sqlc.arg(currency)::text AND a.account_type = 'customer_units'))::timestamptz AS period_anchor
FROM unnest(sqlc.arg(customer_ids)::uuid[]) AS c(customer_id);
