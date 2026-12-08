-- Rating at intake: the metered prices an event type uses, and the
-- period anchor.

-- Every live metered price of the meters of event types, with its terms and
-- its product's tier group and rank: a price on a product in a tier group
-- rates its holders' usage, the one on a product outside any the rest.
-- name: ListUsageRatingCards :many
SELECT COALESCE(NULLIF(cm.event_type, ''), cm.key)::text AS event_type,
       cm.key AS meter_key,
       COALESCE(cm.value_property, '')::text AS value_property,
       COALESCE(NULLIF(cm.aggregation, ''), 'sum')::text AS aggregation,
       cm.dimensions,
       price.public_id AS price_id,
       price.id AS price_version,
       price.currency,
       price.metered_terms,
       product.id AS product_id,
       product.tier_group,
       product.tier_rank
FROM billing.catalog_meters cm
JOIN billing.prices price
  ON price.merchant_id = cm.merchant_id AND price.meter_key = cm.key
 AND price.kind = 'metered' AND NOT price.archived
JOIN billing.products product ON product.merchant_id = price.merchant_id AND product.id = price.product_id
WHERE cm.merchant_id = sqlc.arg(merchant_id)::uuid
  AND COALESCE(NULLIF(cm.event_type, ''), cm.key) = ANY(sqlc.arg(event_types)::text[])
ORDER BY cm.key, product.id;

-- When customers held products, over the windows that overlap [since, until]:
-- each held from starts_at until the earlier of ends_at and revoked_at.
-- Closed historical grace windows landed from a book import do not rate usage.
-- name: ListHeldProductWindows :many
SELECT pa.customer_id, pa.product_id, pa.starts_at, pa.ends_at, pa.revoked_at
FROM billing.product_access pa
WHERE pa.merchant_id = sqlc.arg(merchant_id)::uuid
  AND pa.customer_id = ANY(sqlc.arg(customer_ids)::uuid[])
  AND pa.product_id = ANY(sqlc.arg(product_ids)::uuid[])
  AND pa.deleted_at IS NULL
  AND (pa.source_type <> 'grace' OR pa.provisional OR pa.granted_ends_at IS NULL OR pa.granted_ends_at > pa.created_at)
  AND pa.starts_at <= sqlc.arg(until)::timestamptz
  AND LEAST(COALESCE(pa.ends_at, 'infinity'::timestamptz), COALESCE(pa.revoked_at, 'infinity'::timestamptz)) > sqlc.arg(since)::timestamptz
ORDER BY pa.customer_id, pa.product_id, pa.starts_at;

-- name: ListEventTypeCurrencies :many
-- The currencies the merchant's metered prices price each event type in, in
-- one read: a usage event naming no currency takes the one its type is
-- priced in. A null currency is a price in any money currency.
SELECT DISTINCT COALESCE(NULLIF(cm.event_type, ''), cm.key)::text AS event_type, price.currency
FROM billing.catalog_meters cm
JOIN billing.prices price
  ON price.merchant_id = cm.merchant_id AND price.meter_key = cm.key
 AND price.kind = 'metered' AND NOT price.archived
WHERE cm.merchant_id = sqlc.arg(merchant_id)::uuid
  AND COALESCE(NULLIF(cm.event_type, ''), cm.key) = ANY(sqlc.arg(event_types)::text[]);

-- name: GetCustomerPeriodAnchor :one
-- The anchor of a customer's anniversary usage periods: when its usage
-- account or wallet in the currency opened, whichever first, else when it
-- was created.
SELECT COALESCE((SELECT LEAST(
      (SELECT u.opened_at FROM billing.usage_accounts u WHERE u.merchant_id = sqlc.arg(merchant_id)::uuid AND u.customer_id = sqlc.arg(customer_id)::uuid
        AND u.currency = sqlc.arg(currency)::text),
      (SELECT b.opened_at FROM billing.credit_balances b WHERE b.merchant_id = sqlc.arg(merchant_id)::uuid AND b.customer_id = sqlc.arg(customer_id)::uuid
        AND b.currency = sqlc.arg(currency)::text))),
    (SELECT c.created_at FROM billing.customers c
    WHERE c.merchant_id = sqlc.arg(merchant_id)::uuid AND c.id = sqlc.arg(customer_id)::uuid))::timestamptz AS period_anchor;

-- name: ListCustomerPeriodAnchors :many
-- GetCustomerPeriodAnchor for many customers in one currency.
SELECT c.customer_id::uuid AS customer_id, COALESCE(LEAST(u.opened_at, b.opened_at), k.created_at)::timestamptz AS period_anchor
FROM unnest(sqlc.arg(customer_ids)::uuid[]) AS c(customer_id)
LEFT JOIN billing.usage_accounts u
  ON u.merchant_id = sqlc.arg(merchant_id)::uuid AND u.customer_id = c.customer_id AND u.currency = sqlc.arg(currency)::text
LEFT JOIN billing.credit_balances b
  ON b.merchant_id = sqlc.arg(merchant_id)::uuid AND b.customer_id = c.customer_id AND b.currency = sqlc.arg(currency)::text
LEFT JOIN billing.customers k ON k.merchant_id = sqlc.arg(merchant_id)::uuid AND k.id = c.customer_id;
