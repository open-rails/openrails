-- name: GetAccessTenure :many
-- One row per requested key. A key's valid-time history intersects every
-- product-access window; range_agg unions overlaps before time is counted.
-- Historical keys remain countable after retirement. Future access, removed
-- windows and other customers or merchants cannot contribute. A held span
-- that opens on a grant whose start no source recorded (and not on the key's
-- own addition) makes the key's tenure unknown.
WITH windows AS (
    SELECT pe.entitlement,
           greatest(pa.starts_at, pe.added_at) AS starts_at,
           least(pa.ends_at, pa.revoked_at, pe.removed_at, sqlc.arg(at_time)::timestamptz) AS ends_at,
           g.starts_at IS NULL AND pa.starts_at > pe.added_at AS start_unknown
    FROM billing.product_access pa
    JOIN billing.grants g ON g.merchant_id = pa.merchant_id AND g.customer_id = pa.customer_id AND g.id = pa.grant_id
    JOIN billing.product_entitlements pe ON pe.merchant_id = pa.merchant_id AND pe.product_id = pa.product_id
    WHERE pa.merchant_id = sqlc.arg(merchant_id)::uuid
      AND pa.customer_id = sqlc.arg(customer_id)::uuid
      AND pa.deleted_at IS NULL
      AND pe.entitlement = ANY(sqlc.arg(entitlements)::text[])
), merged AS (
    SELECT entitlement, range_agg(tstzrange(starts_at, ends_at, '[)')) AS held
    FROM windows WHERE starts_at < ends_at
    GROUP BY entitlement
), durations AS (
    SELECT merged.entitlement,
           floor(sum(extract(epoch FROM (upper(w.span) - lower(w.span)))))::bigint AS seconds
    FROM merged CROSS JOIN LATERAL unnest(merged.held) AS w(span)
    GROUP BY merged.entitlement
), unknown_start AS (
    SELECT DISTINCT merged.entitlement
    FROM merged CROSS JOIN LATERAL unnest(merged.held) AS w(span)
    JOIN windows u ON u.entitlement = merged.entitlement AND u.start_unknown
     AND u.starts_at < u.ends_at AND u.starts_at = lower(w.span)
)
SELECT requested.entitlement::text AS entitlement, coalesce(durations.seconds, 0)::bigint AS seconds,
       (unknown_start.entitlement IS NOT NULL)::boolean AS start_unknown
FROM unnest(sqlc.arg(entitlements)::text[]) AS requested(entitlement)
LEFT JOIN durations ON durations.entitlement = requested.entitlement
LEFT JOIN unknown_start ON unknown_start.entitlement = requested.entitlement
ORDER BY requested.entitlement
LIMIT cardinality(sqlc.arg(entitlements)::text[]);
