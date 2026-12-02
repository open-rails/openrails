-- Derived entitlements: a customer holds a key at an instant when a live
-- product_access window of theirs covers it and the window's product grants
-- the key now (products.entitlements). Nothing per customer stores keys.

-- name: CheckDerivedEntitlements :many
-- Which of the keys each customer holds, with the most seats a live window
-- gives (0: none per seat): one row per (customer, key) held, at most
-- row_limit (customers x keys). Key-first: for each pair, the products
-- granting the key, then the customer's live windows of each. Each level
-- aggregates, so neither is flattened into a join the planner could start
-- from every window the customer holds instead.
SELECT c.customer_id::uuid AS customer_id, k.key::text AS entitlement, COALESCE(held.quantity, 0)::int AS quantity
FROM unnest(sqlc.arg(customer_ids)::uuid[]) AS c(customer_id)
CROSS JOIN unnest(sqlc.arg(entitlements)::text[]) AS k(key)
CROSS JOIN LATERAL (
    SELECT count(*) AS products, max(w.quantity) AS quantity
    FROM billing.products p
    CROSS JOIN LATERAL (
        SELECT count(*) AS windows, max(pa.quantity) AS quantity FROM billing.product_access pa
        WHERE pa.merchant_id = p.merchant_id AND pa.customer_id = c.customer_id AND pa.product_id = p.id
          AND pa.revoked_at IS NULL AND pa.deleted_at IS NULL
          AND pa.starts_at <= sqlc.arg(at_time)::timestamptz
          AND (pa.ends_at IS NULL OR pa.ends_at > sqlc.arg(at_time)::timestamptz)
    ) w
    WHERE p.merchant_id = sqlc.arg(merchant_id)::uuid AND p.entitlements @> ARRAY[k.key]::text[]
      AND w.windows > 0
) held
WHERE held.products > 0
LIMIT sqlc.arg(row_limit)::int;

-- name: CheckDerivedEntitlementsWithBoundary :many
-- For each exact key, answer access, seats, and the next possible change in
-- one snapshot: the earliest start or end among the customer's windows of
-- the products granting the key. A boundary equal to at_time means that no
-- future boundary exists. Key-first, as CheckDerivedEntitlements.
SELECT k.key::text AS entitlement, held.allowed, held.quantity, held.valid_until
FROM unnest(sqlc.arg(entitlements)::text[]) AS k(key)
CROSS JOIN LATERAL (
    SELECT COALESCE(bool_or(w.allowed), false)::boolean AS allowed,
           COALESCE(max(w.quantity), 0)::int AS quantity,
           COALESCE(min(w.valid_until), sqlc.arg(at_time)::timestamptz) AS valid_until
    FROM billing.products p
    CROSS JOIN LATERAL (
        SELECT count(*) FILTER (WHERE pa.starts_at <= sqlc.arg(at_time)::timestamptz) > 0 AS allowed,
               max(pa.quantity) FILTER (WHERE pa.starts_at <= sqlc.arg(at_time)::timestamptz) AS quantity,
               min(CASE WHEN pa.starts_at > sqlc.arg(at_time)::timestamptz THEN pa.starts_at ELSE pa.ends_at END) AS valid_until
        FROM billing.product_access pa
        WHERE pa.merchant_id = p.merchant_id AND pa.customer_id = sqlc.arg(customer_id)::uuid AND pa.product_id = p.id
          AND pa.revoked_at IS NULL AND pa.deleted_at IS NULL
          AND (pa.ends_at IS NULL OR (pa.ends_at > sqlc.arg(at_time)::timestamptz AND pa.ends_at > pa.starts_at))
    ) w
    WHERE p.merchant_id = sqlc.arg(merchant_id)::uuid AND p.entitlements @> ARRAY[k.key]::text[]
) held;

-- name: ListDerivedEntitlementsPage :many
-- One keyset page of the keys customers hold at at_time, with the most seats
-- a live window gives (0: none per seat), in (customer, key) byte order: after (after_customer, after_key), from low_key and below
-- before_key ('' is unbounded). Customer-first, one probe per held product:
-- its row by primary key, then its keys in range. Callers plan it for their
-- parameters (a generic plan prices a 3-product and a 50,000-product
-- customer alike).
WITH owned AS MATERIALIZED (
    SELECT pa.customer_id, pa.product_id, max(pa.quantity) AS quantity FROM billing.product_access pa
    WHERE pa.merchant_id = sqlc.arg(merchant_id)::uuid AND pa.customer_id = ANY (sqlc.arg(customer_ids)::uuid[])
      AND pa.customer_id >= sqlc.arg(after_customer)::uuid
      AND pa.revoked_at IS NULL AND pa.deleted_at IS NULL
      AND pa.starts_at <= sqlc.arg(at_time)::timestamptz
      AND (pa.ends_at IS NULL OR pa.ends_at > sqlc.arg(at_time)::timestamptz)
    GROUP BY pa.customer_id, pa.product_id
)
SELECT o.customer_id::uuid AS customer_id, k.entitlement::text AS entitlement, COALESCE(max(o.quantity), 0)::int AS quantity FROM owned o
CROSS JOIN LATERAL (
    SELECT e.key COLLATE "C" AS entitlement FROM billing.products p
    CROSS JOIN LATERAL unnest(p.entitlements) AS e(key)
    WHERE p.merchant_id = sqlc.arg(merchant_id)::uuid AND p.id = o.product_id
      AND e.key COLLATE "C" >= sqlc.arg(low_key)::text
      AND e.key COLLATE "C" > CASE WHEN o.customer_id = sqlc.arg(after_customer)::uuid THEN sqlc.arg(after_key)::text ELSE '' END
      AND (sqlc.arg(before_key)::text = '' OR e.key COLLATE "C" < sqlc.arg(before_key)::text)
    ORDER BY 1
    LIMIT sqlc.arg(row_limit)::int
) k
GROUP BY 1, 2
ORDER BY 1, 2
LIMIT sqlc.arg(row_limit)::int;

-- name: ListDerivedEntitlementHolders :many
-- The reverse lookup: customers holding a key at at_time, with the most seats
-- a live window gives (0: none per seat), keyset by customer id after
-- after_id. Key-first: the products granting it, then each product's first
-- row_limit holders in customer order. The cursor bounds (product, customer)
-- rows, so only the per-product index serves the probe.
SELECT x.customer_id, COALESCE(max(x.quantity), 0)::int AS quantity FROM billing.products p
CROSS JOIN LATERAL (
    SELECT pa.customer_id, max(pa.quantity) AS quantity FROM billing.product_access pa
    WHERE pa.merchant_id = sqlc.arg(merchant_id)::uuid AND pa.product_id = p.id
      AND (pa.product_id, pa.customer_id) > (p.id, sqlc.arg(after_id)::uuid)
      AND pa.revoked_at IS NULL AND pa.deleted_at IS NULL
      AND pa.starts_at <= sqlc.arg(at_time)::timestamptz
      AND (pa.ends_at IS NULL OR pa.ends_at > sqlc.arg(at_time)::timestamptz)
    GROUP BY pa.customer_id
    ORDER BY pa.customer_id
    LIMIT sqlc.arg(row_limit)::int
) x
WHERE p.merchant_id = sqlc.arg(merchant_id)::uuid AND p.entitlements @> ARRAY[sqlc.arg(entitlement)::text]
GROUP BY 1
ORDER BY 1
LIMIT sqlc.arg(row_limit)::int;

-- name: ListEntitlementSources :many
-- Why a customer holds each key at at_time: every live window of a product
-- granting it, with the window's source.
SELECT k.key::text AS entitlement, pa.id AS access_id, pa.product_id, p.key AS product_key,
       pa.source_type, pa.source_id, pa.payment_id, pa.starts_at, pa.ends_at,
       pa.grant_reason, pa.actor
FROM unnest(sqlc.arg(entitlements)::text[]) AS k(key)
JOIN billing.products p ON p.merchant_id = sqlc.arg(merchant_id)::uuid AND p.entitlements @> ARRAY[k.key]::text[]
JOIN billing.product_access pa ON pa.merchant_id = p.merchant_id AND pa.product_id = p.id
WHERE pa.customer_id = sqlc.arg(customer_id)::uuid
  AND pa.revoked_at IS NULL AND pa.deleted_at IS NULL
  AND pa.starts_at <= sqlc.arg(at_time)::timestamptz
  AND (pa.ends_at IS NULL OR pa.ends_at > sqlc.arg(at_time)::timestamptz)
ORDER BY k.key COLLATE "C", pa.starts_at, pa.id;

-- name: ListGrantedEntitlements :many
-- The keys catalog_grants give the customers: every customer's, and those
-- of each one's trust tiers in any currency (an explicit tier over an earned
-- one), the default tier always. keys narrows to exact keys when not empty;
-- low_key and before_key ('' none) to a prefix's range.
WITH customers AS (
    SELECT DISTINCT c.customer_id FROM unnest(sqlc.arg(customer_ids)::uuid[]) AS c(customer_id)
), tiers AS (
    SELECT c.customer_id, ''::text AS tier FROM customers c
    UNION SELECT c.customer_id, sqlc.arg(default_tier)::text FROM customers c
    UNION SELECT ms.customer_id, ms.tier FROM billing.money_settings ms
    WHERE ms.merchant_id = sqlc.arg(merchant_id)::uuid AND ms.customer_id = ANY(sqlc.arg(customer_ids)::uuid[]) AND ms.tier IS NOT NULL
    UNION SELECT t.customer_id, t.earned_tier FROM billing.customer_tiers t
    WHERE t.merchant_id = sqlc.arg(merchant_id)::uuid AND t.customer_id = ANY(sqlc.arg(customer_ids)::uuid[]) AND t.earned_tier IS NOT NULL
      AND NOT EXISTS (SELECT 1 FROM billing.money_settings ms
          WHERE ms.merchant_id = t.merchant_id AND ms.customer_id = t.customer_id AND ms.currency = t.currency AND ms.tier IS NOT NULL)
)
SELECT DISTINCT tr.customer_id::uuid AS customer_id, k.key::text AS entitlement
FROM tiers tr
JOIN billing.catalog_grants g ON g.merchant_id = sqlc.arg(merchant_id)::uuid AND g.tier = tr.tier
CROSS JOIN LATERAL unnest(g.entitlements) AS k(key)
WHERE (cardinality(sqlc.arg(keys)::text[]) = 0 OR k.key = ANY(sqlc.arg(keys)::text[]))
  AND k.key COLLATE "C" >= sqlc.arg(low_key)::text
  AND (sqlc.arg(before_key)::text = '' OR k.key COLLATE "C" < sqlc.arg(before_key)::text)
ORDER BY 1, 2;
