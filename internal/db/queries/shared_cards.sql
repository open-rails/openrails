-- name: ListSharedCards :many
-- Cards two or more customers hold on file (neither being saved nor removed),
-- each customer with a live subscription: one group per card, known by its
-- fingerprint, else by its brand, last four and expiry. A group's customers
-- are most recently subscribed first, its face the most recently updated
-- copy; groups newest shared subscription first. customer_id keeps the groups
-- it is in.
WITH live AS (
    SELECT s.customer_id, max(COALESCE(s.started_at, s.created_at)) AS started_at
    FROM billing.subscriptions s
    WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid AND s.deleted_at IS NULL
      AND s.status IN ('active', 'past_due', 'awaiting_method', 'unverified')
    GROUP BY s.customer_id
), held AS (
    SELECT DISTINCT ON (k.card_key, pm.customer_id) k.card_key, pm.customer_id, l.started_at, pm.id AS payment_method_id, pm.updated_at
    FROM billing.payment_methods pm
    JOIN live l ON l.customer_id = pm.customer_id
    CROSS JOIN LATERAL (SELECT md5(COALESCE('fingerprint:' || pm.fingerprint,
        'card:' || lower(pm.card_brand) || ':' || pm.card_last4 || ':' || pm.card_exp_month || ':' || pm.card_exp_year)) AS card_key) k
    WHERE pm.merchant_id = sqlc.arg(merchant_id)::uuid AND pm.status NOT IN ('requires_action', 'removed')
      AND (pm.fingerprint IS NOT NULL OR (pm.card_brand IS NOT NULL AND pm.card_last4 IS NOT NULL AND pm.card_exp_year IS NOT NULL))
    ORDER BY k.card_key, pm.customer_id, pm.updated_at DESC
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
       CASE WHEN t.price_id IS NOT NULL THEN t.amount END AS provider_amount, CASE WHEN t.price_id IS NOT NULL THEN t.currency END AS provider_currency,
       p.id AS product_id, p.display_name AS product_name, pr.amount AS price_amount, pr.currency AS price_currency
FROM billing.subscriptions s
JOIN billing.products p ON p.merchant_id = s.merchant_id AND p.id = s.product_id
LEFT JOIN billing.prices pr ON pr.merchant_id = s.merchant_id AND pr.id = s.price_id
LEFT JOIN LATERAL (
    (SELECT (ps.accepted_bill->>'Total')::bigint AS amount, (ps.accepted_bill->>'Currency')::text AS currency,
            (ps.accepted_bill->'Lines'->0->>'PriceID')::uuid AS price_id, ps.cadence_months, ps.cadence_hours, 0 AS pick
     FROM billing.provider_schedules ps
     WHERE ps.merchant_id = s.merchant_id AND ps.subscription_id = s.id AND ps.first_due_at <= sqlc.arg(at)::timestamptz
     ORDER BY ps.first_due_at DESC, ps.accepted_version DESC LIMIT 1)
    UNION ALL
    (SELECT (ps.accepted_bill->>'Total')::bigint AS amount, (ps.accepted_bill->>'Currency')::text AS currency,
            (ps.accepted_bill->'Lines'->0->>'PriceID')::uuid AS price_id, ps.cadence_months, ps.cadence_hours, 1 AS pick
     FROM billing.provider_schedules ps
     WHERE ps.merchant_id = s.merchant_id AND ps.subscription_id = s.id
     ORDER BY ps.first_due_at, ps.accepted_version LIMIT 1)
    ORDER BY pick LIMIT 1
) t ON t.price_id = s.price_id
WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid AND s.customer_id = ANY(sqlc.arg(customer_ids)::uuid[])
  AND s.deleted_at IS NULL AND s.status IN ('active', 'past_due', 'awaiting_method', 'unverified')
ORDER BY s.customer_id, COALESCE(s.started_at, s.created_at), s.id;
