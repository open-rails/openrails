-- name: GetAccessTenure :many
-- One row per requested key: the union of the customer's windows of the
-- products granting it now, up to at_time; range_agg unions overlaps before
-- time is counted. A key a product gained later counts from each window's
-- start; a removed key counts nowhere. Future access, removed windows and
-- other customers or merchants cannot contribute.
WITH windows AS (
    SELECT k.key AS entitlement,
           pa.starts_at,
           least(pa.ends_at, pa.revoked_at, sqlc.arg(at_time)::timestamptz) AS ends_at
    FROM billing.product_access pa
    JOIN billing.products p ON p.merchant_id = pa.merchant_id AND p.id = pa.product_id
    CROSS JOIN LATERAL unnest(p.entitlements) AS k(key)
    WHERE pa.merchant_id = sqlc.arg(merchant_id)::uuid
      AND pa.customer_id = sqlc.arg(customer_id)::uuid
      AND pa.deleted_at IS NULL
      AND p.entitlements && sqlc.arg(entitlements)::text[]
      AND k.key = ANY(sqlc.arg(entitlements)::text[])
), merged AS (
    SELECT entitlement, range_agg(tstzrange(starts_at, ends_at, '[)')) AS held
    FROM windows WHERE starts_at < ends_at
    GROUP BY entitlement
), durations AS (
    SELECT merged.entitlement,
           floor(sum(extract(epoch FROM (upper(w.span) - lower(w.span)))))::bigint AS seconds
    FROM merged CROSS JOIN LATERAL unnest(merged.held) AS w(span)
    GROUP BY merged.entitlement
)
SELECT requested.entitlement::text AS entitlement, coalesce(durations.seconds, 0)::bigint AS seconds
FROM unnest(sqlc.arg(entitlements)::text[]) AS requested(entitlement)
LEFT JOIN durations ON durations.entitlement = requested.entitlement
ORDER BY requested.entitlement
LIMIT cardinality(sqlc.arg(entitlements)::text[]);
