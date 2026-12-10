-- name: ListSharedCards :many
-- Cards two or more customers hold on file (neither being saved nor removed),
-- each customer with a live subscription: one group per card, known by its
-- fingerprint, else by its brand, last four, expiry, and (when known on
-- payment attempts) 6-digit BIN so different-BIN cards never collide. A group's
-- customers are most recently subscribed first, its face the most recently
-- updated copy; groups newest shared subscription first. customer_id keeps the
-- groups it is in, short-circuiting through that customer's own cards first.
WITH seed_cards AS MATERIALIZED (
    SELECT pm.fingerprint, lower(pm.card_brand) AS card_brand, pm.card_last4, pm.card_exp_month, pm.card_exp_year
    FROM billing.payment_methods pm
    WHERE sqlc.narg(customer_id)::uuid IS NOT NULL
      AND pm.merchant_id = sqlc.arg(merchant_id)::uuid
      AND pm.customer_id = sqlc.narg(customer_id)::uuid
      AND pm.status NOT IN ('requires_action', 'removed')
      AND (pm.fingerprint IS NOT NULL OR (pm.card_brand IS NOT NULL AND pm.card_last4 IS NOT NULL AND pm.card_exp_year IS NOT NULL))
      AND EXISTS (
          SELECT 1 FROM billing.subscriptions s
          WHERE s.merchant_id = pm.merchant_id AND s.customer_id = pm.customer_id
            AND s.deleted_at IS NULL AND s.status IN ('active', 'past_due')
      )
), candidate_pms AS (
    SELECT pm.id, pm.customer_id, pm.fingerprint, pm.card_brand, pm.card_last4, pm.card_exp_month, pm.card_exp_year, pm.updated_at
    FROM billing.payment_methods pm
    WHERE sqlc.narg(customer_id)::uuid IS NOT NULL
      AND pm.merchant_id = sqlc.arg(merchant_id)::uuid
      AND pm.status NOT IN ('requires_action', 'removed')
      AND pm.fingerprint IS NOT NULL
      AND pm.fingerprint IN (SELECT sc.fingerprint FROM seed_cards sc WHERE sc.fingerprint IS NOT NULL)
    UNION ALL
    SELECT pm.id, pm.customer_id, pm.fingerprint, pm.card_brand, pm.card_last4, pm.card_exp_month, pm.card_exp_year, pm.updated_at
    FROM billing.payment_methods pm
    WHERE sqlc.narg(customer_id)::uuid IS NOT NULL
      AND pm.merchant_id = sqlc.arg(merchant_id)::uuid
      AND pm.status NOT IN ('requires_action', 'removed')
      AND pm.fingerprint IS NULL
      AND pm.card_brand IS NOT NULL AND pm.card_last4 IS NOT NULL AND pm.card_exp_year IS NOT NULL
      AND EXISTS (
          SELECT 1 FROM seed_cards sc
          WHERE sc.fingerprint IS NULL
            AND sc.card_brand = lower(pm.card_brand)
            AND sc.card_last4 = pm.card_last4
            AND sc.card_exp_month = pm.card_exp_month
            AND sc.card_exp_year = pm.card_exp_year
      )
    UNION ALL
    SELECT pm.id, pm.customer_id, pm.fingerprint, pm.card_brand, pm.card_last4, pm.card_exp_month, pm.card_exp_year, pm.updated_at
    FROM billing.payment_methods pm
    WHERE sqlc.narg(customer_id)::uuid IS NULL
      AND pm.merchant_id = sqlc.arg(merchant_id)::uuid
      AND pm.status NOT IN ('requires_action', 'removed')
      AND (pm.fingerprint IS NOT NULL OR (pm.card_brand IS NOT NULL AND pm.card_last4 IS NOT NULL AND pm.card_exp_year IS NOT NULL))
), live AS (
    SELECT s.customer_id, max(COALESCE(s.started_at, s.created_at)) AS started_at
    FROM billing.subscriptions s
    WHERE sqlc.narg(customer_id)::uuid IS NULL
      AND s.merchant_id = sqlc.arg(merchant_id)::uuid AND s.deleted_at IS NULL
      AND s.status IN ('active', 'past_due')
    GROUP BY s.customer_id
    UNION ALL
    SELECT s.customer_id, max(COALESCE(s.started_at, s.created_at)) AS started_at
    FROM billing.subscriptions s
    WHERE sqlc.narg(customer_id)::uuid IS NOT NULL
      AND s.merchant_id = sqlc.arg(merchant_id)::uuid AND s.deleted_at IS NULL
      AND s.status IN ('active', 'past_due')
      AND s.customer_id IN (SELECT pm.customer_id FROM candidate_pms pm)
    GROUP BY s.customer_id
), base_held AS (
    SELECT DISTINCT ON (k.base_key, pm.customer_id)
           k.base_key, pm.customer_id, l.started_at, pm.id AS payment_method_id, pm.updated_at,
           (pm.fingerprint IS NULL) AS is_fallback, lower(pm.card_brand) AS card_brand, pm.card_last4
    FROM candidate_pms pm
    JOIN live l ON l.customer_id = pm.customer_id
    CROSS JOIN LATERAL (SELECT COALESCE('fingerprint:' || pm.fingerprint,
        'card:' || lower(pm.card_brand) || ':' || pm.card_last4 || ':' || pm.card_exp_month || ':' || pm.card_exp_year) AS base_key) k
    ORDER BY k.base_key, pm.customer_id, pm.updated_at DESC
), shared_bases AS (
    SELECT base_key
    FROM base_held
    GROUP BY base_key
    HAVING count(*) >= 2
), fallback_bins AS (
    SELECT h.base_key, h.customer_id,
           COALESCE(
               (SELECT left(pa.card_bin, 6)
                FROM billing.payment_attempts pa
                WHERE pa.merchant_id = sqlc.arg(merchant_id)::uuid
                  AND pa.payment_method_id = h.payment_method_id
                  AND pa.card_bin IS NOT NULL
                ORDER BY pa.attempted_at DESC, pa.id DESC
                LIMIT 1),
               (SELECT left(pa.card_bin, 6)
                FROM billing.payment_attempts pa
                WHERE pa.merchant_id = sqlc.arg(merchant_id)::uuid
                  AND pa.customer_id = h.customer_id
                  AND pa.card_last4 = h.card_last4
                  AND (pa.card_brand IS NULL OR lower(pa.card_brand) = h.card_brand)
                  AND pa.card_bin IS NOT NULL
                ORDER BY pa.attempted_at DESC, pa.id DESC
                LIMIT 1)
           ) AS card_bin
    FROM base_held h
    JOIN shared_bases sb ON sb.base_key = h.base_key
    WHERE h.is_fallback
), base_bin_counts AS (
    SELECT base_key, count(DISTINCT card_bin) FILTER (WHERE card_bin IS NOT NULL) AS distinct_bins
    FROM fallback_bins
    GROUP BY base_key
), held AS (
    SELECT md5(
               CASE
                   WHEN h.is_fallback AND COALESCE(bbc.distinct_bins, 0) > 1
                   THEN h.base_key || ':bin:' || COALESCE(fb.card_bin, 'unknown:' || h.customer_id::text)
                   ELSE h.base_key
               END
           ) AS card_key,
           h.customer_id, h.started_at, h.payment_method_id, h.updated_at
    FROM base_held h
    JOIN shared_bases sb ON sb.base_key = h.base_key
    LEFT JOIN fallback_bins fb ON fb.base_key = h.base_key AND fb.customer_id = h.customer_id
    LEFT JOIN base_bin_counts bbc ON bbc.base_key = h.base_key
), groups AS (
    SELECT h.card_key, max(h.started_at) AS last_started_at,
           array_agg(h.customer_id ORDER BY h.started_at DESC, h.customer_id DESC)::uuid[] AS customer_ids,
           ((array_agg(h.payment_method_id ORDER BY h.updated_at DESC))[1])::uuid AS face_id
    FROM held h
    GROUP BY h.card_key
    HAVING count(*) >= 2
)
SELECT g.card_key::text AS card_key, g.last_started_at::timestamptz AS last_started_at, g.customer_ids,
       face.card_brand, face.card_last4, face.card_exp_month, face.card_exp_year, (face.fingerprint IS NOT NULL)::boolean AS by_fingerprint
FROM groups g
JOIN billing.payment_methods face ON face.merchant_id = sqlc.arg(merchant_id)::uuid AND face.id = g.face_id
WHERE (sqlc.narg(customer_id)::uuid IS NULL OR sqlc.narg(customer_id)::uuid = ANY(g.customer_ids))
  AND (sqlc.narg(after_at)::timestamptz IS NULL
   OR (g.last_started_at, g.card_key) < (sqlc.narg(after_at)::timestamptz, sqlc.narg(after_key)::text))
ORDER BY g.last_started_at DESC, g.card_key DESC
LIMIT sqlc.arg(row_limit)::int;

-- name: ListSharedCardSubscriptions :many
-- The live subscriptions of customers, earliest begun first, with the product
-- each grants and the amounts its terms read: its provider's, else its
-- price's.
SELECT s.id, s.customer_id, s.status, s.started_at, s.quantity,
       CASE WHEN s.terms_price_id = s.price_id THEN s.terms_amount END AS provider_amount, CASE WHEN s.terms_price_id = s.price_id THEN s.terms_currency END AS provider_currency,
       p.id AS product_id, p.display_name AS product_name, pr.amount AS price_amount, pr.currency AS price_currency
FROM billing.subscriptions s
JOIN billing.products p ON p.merchant_id = s.merchant_id AND p.id = s.product_id
LEFT JOIN billing.prices pr ON pr.merchant_id = s.merchant_id AND pr.id = s.price_id
WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid AND s.customer_id = ANY(sqlc.arg(customer_ids)::uuid[])
  AND s.deleted_at IS NULL AND s.status IN ('active', 'past_due')
ORDER BY s.customer_id, COALESCE(s.started_at, s.created_at), s.id;
