-- CON plane (conPass) queries, all merchant-scoped. A non-NULL customer_id
-- restricts the scan to that customer (inline Converge); NULL scans the merchant.

-- A live window with a dangling subscription source is derive.access.unjustified's;
-- this reports only non-live dangling references (revoked/expired rows).
-- name: ConOrphanAccessSubscriptionSource :many
SELECT pa.id AS access_id, pa.customer_id::text AS user_id, pa.product_id, pa.source_type, pa.source_id, pa.payment_id
FROM billing.product_access pa
LEFT JOIN billing.subscriptions sub ON sub.merchant_id = sqlc.arg(merchant_id)::uuid AND pa.source_id = sub.id::text AND sub.deleted_at IS NULL
WHERE pa.merchant_id = sqlc.arg(merchant_id)::uuid AND pa.source_type = 'subscription'
  AND pa.deleted_at IS NULL
  AND sub.id IS NULL
  AND NOT (pa.revoked_at IS NULL
           AND pa.starts_at <= sqlc.arg(now)::timestamptz
           AND (pa.ends_at IS NULL OR pa.ends_at > sqlc.arg(now)::timestamptz))
  AND (sqlc.narg(customer_id)::uuid IS NULL OR pa.customer_id = sqlc.narg(customer_id)::uuid)
ORDER BY pa.id
LIMIT sqlc.arg(row_limit)::int;

-- name: ConOrphanAccessPaymentSource :many
SELECT pa.id AS access_id, pa.customer_id::text AS user_id, pa.product_id, pa.source_type, pa.source_id, pa.payment_id
FROM billing.product_access pa
LEFT JOIN billing.payments purch ON purch.merchant_id = sqlc.arg(merchant_id)::uuid AND purch.id = pa.payment_id AND purch.deleted_at IS NULL
WHERE pa.merchant_id = sqlc.arg(merchant_id)::uuid AND pa.source_type = 'purchase'
  AND pa.deleted_at IS NULL
  AND purch.id IS NULL
  AND (sqlc.narg(customer_id)::uuid IS NULL OR pa.customer_id = sqlc.narg(customer_id)::uuid)
ORDER BY pa.id
LIMIT sqlc.arg(row_limit)::int;


-- consistency.duplicate.ownership: more than one live purchased access window
-- for one (customer, product), which the per-period charge check cannot see.
-- Bundle-included windows (source_id 'include:%') are excluded; a window whose
-- payment has a reversal drops out. Purchases are
-- a jsonb array, oldest first: the last is the default cancel/refund target.
-- name: ConDuplicateOwnershipGrants :many
WITH live_ownership AS (
    SELECT g.id, g.customer_id, g.product_id, g.source_type, g.source_id,
           g.payment_id, g.starts_at, g.created_at,
           pay.amount AS payment_amount, pay.currency AS payment_currency,
           pay.occurred_at
    FROM billing.product_access g
    LEFT JOIN billing.payments pay ON pay.merchant_id = sqlc.arg(merchant_id)::uuid AND pay.id = g.payment_id AND pay.deleted_at IS NULL
    WHERE g.merchant_id = sqlc.arg(merchant_id)::uuid
      AND g.source_type = 'purchase'
      AND g.revoked_at IS NULL AND g.deleted_at IS NULL
      AND (g.source_id IS NULL OR g.source_id NOT LIKE 'include:%')
      AND g.starts_at <= sqlc.arg(now)::timestamptz
      AND (g.ends_at IS NULL OR g.ends_at > sqlc.arg(now)::timestamptz)
      AND (sqlc.narg(customer_id)::uuid IS NULL OR g.customer_id = sqlc.narg(customer_id)::uuid)
      AND (pay.id IS NULL OR NOT EXISTS (
          SELECT 1 FROM billing.payments r WHERE r.merchant_id = sqlc.arg(merchant_id)::uuid AND r.refunded_payment_id = pay.id AND r.deleted_at IS NULL
      ))
)
SELECT lo.customer_id, lo.product_id, prod.key AS product_key,
       COUNT(*)::int AS count,
       jsonb_agg(jsonb_build_object(
           'access_id', lo.id,
           'source_type', lo.source_type,
           'source_id', lo.source_id,
           'payment_id', lo.payment_id,
           'amount', lo.payment_amount,
           'currency', lo.payment_currency,
           'purchased_at', COALESCE(lo.occurred_at, lo.starts_at)
       ) ORDER BY COALESCE(lo.occurred_at, lo.starts_at), lo.created_at) AS purchases
FROM live_ownership lo
JOIN billing.products prod ON prod.id = lo.product_id

WHERE prod.merchant_id = sqlc.arg(merchant_id)::uuid
  AND prod.ownership IS DISTINCT FROM 'consumable'
GROUP BY lo.customer_id, lo.product_id, prod.key
HAVING COUNT(*) > 1
ORDER BY lo.customer_id, lo.product_id
LIMIT sqlc.arg(row_limit)::int;

-- name: ConDuplicateChargesSamePeriod :many
-- A subscription bill whose captured money, less what its refunds gave back
-- (settled or pending), exceeds its frozen total: its period was charged
-- twice. Genuine partial payments are not duplicates, so each charge carries
-- its net and the caller names only those past the total. Charges oldest
-- first.
WITH reversals AS (
    SELECT r.refunded_payment_id AS payment_id, SUM(r.amount)::bigint AS reversed_amount
    FROM billing.payments r
    WHERE r.merchant_id = sqlc.arg(merchant_id)::uuid
      AND r.refunded_payment_id IS NOT NULL
      AND r.status IN ('succeeded', 'pending')
      AND r.deleted_at IS NULL
      AND (sqlc.narg(customer_id)::uuid IS NULL OR r.customer_id = sqlc.narg(customer_id)::uuid)
    GROUP BY r.refunded_payment_id
), excess_ids AS (
    SELECT p.subscription_id, p.invoice_id, MAX(o.total)::bigint AS total
    FROM billing.payments p
    JOIN billing.invoices o ON o.merchant_id = p.merchant_id AND o.id = p.invoice_id
    LEFT JOIN reversals r ON r.payment_id = p.id
    WHERE p.merchant_id = sqlc.arg(merchant_id)::uuid AND p.deleted_at IS NULL
      AND p.subscription_id IS NOT NULL AND p.reversal_kind IS NULL
      AND p.channel = 'rail' AND p.amount > 0 AND p.refunded_payment_id IS NULL
      AND (sqlc.narg(customer_id)::uuid IS NULL OR p.customer_id = sqlc.narg(customer_id)::uuid)
    GROUP BY p.subscription_id, p.invoice_id
    HAVING SUM(p.amount + COALESCE(r.reversed_amount, 0)) > MAX(o.total)
), excess AS (
    SELECT e.subscription_id, e.invoice_id, MIN(p.customer_id::text)::text AS user_id, e.total,
           MIN(p.currency)::text AS currency,
           jsonb_agg(jsonb_build_object('id', p.id, 'amount', p.amount, 'net', p.amount + COALESCE(r.reversed_amount, 0), 'purchased_at', p.occurred_at,
               'transaction_id', p.transaction_id, 'rail', p.rail) ORDER BY p.occurred_at, p.id) AS charges
    FROM excess_ids e
    JOIN billing.payments p ON p.merchant_id = sqlc.arg(merchant_id)::uuid AND p.invoice_id = e.invoice_id
      AND p.subscription_id = e.subscription_id AND p.deleted_at IS NULL
      AND p.reversal_kind IS NULL AND p.channel = 'rail' AND p.amount > 0 AND p.refunded_payment_id IS NULL
      AND (sqlc.narg(customer_id)::uuid IS NULL OR p.customer_id = sqlc.narg(customer_id)::uuid)
    LEFT JOIN reversals r ON r.payment_id = p.id
    GROUP BY e.subscription_id, e.invoice_id, e.total
)
SELECT e.subscription_id, e.invoice_id::text AS period_key, e.user_id, s.psp_id,
       l.product_id, l.product_key, e.total, e.currency, e.charges
FROM excess e
JOIN billing.subscriptions s ON s.merchant_id = sqlc.arg(merchant_id)::uuid AND s.id = e.subscription_id
JOIN LATERAL (SELECT line.product_id, prod.key::text AS product_key
    FROM billing.invoice_lines line JOIN billing.products prod ON prod.merchant_id = line.merchant_id AND prod.id = line.product_id
    WHERE line.merchant_id = sqlc.arg(merchant_id)::uuid AND line.invoice_id = e.invoice_id
    ORDER BY line.position LIMIT 1) l ON true
ORDER BY e.invoice_id
LIMIT sqlc.arg(row_limit)::int;

-- name: ConOverlappingHistoryCharges :many
-- A subscription's charges no accepted schedule cycle holds, each its own
-- bill of one cadence from the charge (provider_pre_schedule). A charge in
-- the first half of the bill before it is a duplicate. A renewal days early
-- after a late one, or on a 30-day schedule with a monthly price, falls in
-- the second half and pays its own period. Oldest first, each with its bill
-- and its net of settled and pending refunds; the caller walks them into periods.
WITH charges AS (
    SELECT p.id, p.customer_id, p.subscription_id, p.invoice_id, p.amount, p.currency, p.occurred_at, p.transaction_id, p.rail,
           o.total, o.period_ends_at,
           lag(o.period_ends_at) OVER (PARTITION BY p.subscription_id ORDER BY p.occurred_at, p.id) AS prior_ends_at,
           lag(p.occurred_at) OVER (PARTITION BY p.subscription_id ORDER BY p.occurred_at, p.id) AS prior_at
    FROM billing.payments p
    JOIN billing.invoices o ON o.merchant_id = p.merchant_id AND o.id = p.invoice_id
    WHERE p.merchant_id = sqlc.arg(merchant_id)::uuid AND p.deleted_at IS NULL
      AND p.subscription_id IS NOT NULL AND p.reversal_kind IS NULL
      AND p.channel = 'rail' AND p.amount > 0 AND p.refunded_payment_id IS NULL
      AND o.period_ends_at IS NOT NULL
      AND o.source_kind = 'provider_pre_schedule'
      AND (sqlc.narg(customer_id)::uuid IS NULL OR p.customer_id = sqlc.narg(customer_id)::uuid)
), overlapping AS (
    SELECT DISTINCT subscription_id FROM charges
    WHERE occurred_at < prior_at + (prior_ends_at - prior_at) / 2
), matched AS (
    SELECT c.id, c.customer_id, c.subscription_id, c.invoice_id, c.amount, c.currency, c.occurred_at, c.transaction_id, c.rail,
           c.total, c.period_ends_at
    FROM charges c
    JOIN overlapping ov ON ov.subscription_id = c.subscription_id
), reversals AS (
    SELECT r.refunded_payment_id AS payment_id, SUM(r.amount)::bigint AS reversed_amount
    FROM billing.payments r
    WHERE r.merchant_id = sqlc.arg(merchant_id)::uuid
      AND r.refunded_payment_id IN (SELECT id FROM matched)
      AND r.status IN ('succeeded', 'pending')
      AND r.deleted_at IS NULL
    GROUP BY r.refunded_payment_id
)
SELECT c.subscription_id, MIN(c.customer_id::text)::text AS user_id, s.psp_id, s.product_id, prod.key::text AS product_key,
       jsonb_agg(jsonb_build_object('id', c.id, 'amount', c.amount, 'net', c.amount + COALESCE(r.reversed_amount, 0), 'purchased_at', c.occurred_at,
           'transaction_id', c.transaction_id, 'rail', c.rail, 'invoice_id', c.invoice_id, 'total', c.total, 'currency', c.currency,
           'period_ends_at', c.period_ends_at) ORDER BY c.occurred_at, c.id) AS charges
FROM matched c
LEFT JOIN reversals r ON r.payment_id = c.id
JOIN billing.subscriptions s ON s.merchant_id = sqlc.arg(merchant_id)::uuid AND s.id = c.subscription_id
JOIN billing.products prod ON prod.merchant_id = s.merchant_id AND prod.id = s.product_id
GROUP BY c.subscription_id, s.psp_id, s.product_id, prod.key
ORDER BY c.subscription_id
LIMIT sqlc.arg(row_limit)::int;

-- consistency.subscription.duplicate: subscriptions confirmed live
-- (active, past_due or awaiting_method; neither unread nor pending) and
-- not canceling, each beside another that gives one account the same thing:
-- the same product, the same tier group or a live entitlement in common, on
-- one customer or on customers sharing an email (lowercased). A landed row
-- awaiting the read that settles it is left out: until then its start, which
-- decides the pair's order, may still move. A customer's run reads it and the
-- customers sharing its email ("" when it has none).
-- Earliest begun first; a subscription never charged has the zero instant as
-- its last charge.
-- name: ConDuplicateSubscriptions :many
WITH scope AS (
    SELECT sqlc.narg(customer_id)::uuid AS customer_id
    WHERE sqlc.narg(customer_id)::uuid IS NOT NULL
    UNION
    SELECT o.customer_id FROM billing.customer_contacts me
    JOIN billing.customer_contacts o ON o.merchant_id = me.merchant_id AND lower(o.email) = lower(me.email)
    WHERE me.merchant_id = sqlc.arg(merchant_id)::uuid AND me.customer_id = sqlc.narg(customer_id)::uuid AND me.email IS NOT NULL
), live AS MATERIALIZED (
    SELECT s.id, s.customer_id, s.product_id, s.tier_group, s.psp_id, s.rail, s.rail_subscription_id, s.status, s.price_id,
           CASE WHEN s.terms_price_id = s.price_id THEN s.terms_amount END AS provider_amount, CASE WHEN s.terms_price_id = s.price_id THEN s.terms_currency END AS provider_currency, COALESCE(s.started_at, s.created_at) AS started_at, COALESCE(lower(cc.email), '') AS email,
           ARRAY(
               SELECT DISTINCT x.product_id
               FROM (
                   SELECT s.product_id
                   UNION ALL
                   SELECT si.product_id FROM billing.subscription_items si
                   WHERE si.merchant_id = s.merchant_id AND si.subscription_id = s.id AND si.removed_at IS NULL
               ) x
           )::uuid[] AS covered_product_ids,
           ARRAY(
               SELECT DISTINCT x.tg
               FROM (
                   SELECT COALESCE(s.tier_group, p.tier_group) AS tg
                   UNION ALL
                   SELECT COALESCE(si.tier_group, ip.tier_group) AS tg
                   FROM billing.subscription_items si
                   LEFT JOIN billing.products ip ON ip.merchant_id = si.merchant_id AND ip.id = si.product_id
                   WHERE si.merchant_id = s.merchant_id AND si.subscription_id = s.id AND si.removed_at IS NULL
               ) x
               WHERE x.tg IS NOT NULL AND x.tg <> ''
           )::text[] AS covered_tier_groups,
           ARRAY(
               SELECT DISTINCT e
               FROM (
                   SELECT unnest(COALESCE(p.entitlements, '{}')) AS e
                   UNION ALL
                   SELECT unnest(COALESCE(ip.entitlements, '{}')) AS e
                   FROM billing.subscription_items si
                   JOIN billing.products ip ON ip.merchant_id = si.merchant_id AND ip.id = si.product_id
                   WHERE si.merchant_id = s.merchant_id AND si.subscription_id = s.id AND si.removed_at IS NULL
               ) x
           )::text[] AS entitlements
    FROM billing.subscriptions s
    LEFT JOIN billing.products p ON p.merchant_id = s.merchant_id AND p.id = s.product_id
    LEFT JOIN billing.customer_contacts cc ON cc.merchant_id = s.merchant_id AND cc.customer_id = s.customer_id
    LEFT JOIN billing.provider_schedules ps
      ON ps.merchant_id = s.merchant_id
     AND ps.psp_id = s.psp_id
     AND s.rail_subscription_id IS NOT NULL
     AND ps.rail_subscription_key = billing.rail_subscription_key(s.rail, s.rail_subscription_id)
    WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid AND s.deleted_at IS NULL
      AND s.status IN ('active', 'past_due') AND (s.collection_policy = 'engine' OR s.provider_read_at IS NOT NULL OR s.current_period_ends_at IS NOT NULL) AND s.canceled_at IS NULL
      AND (s.collection_policy = 'engine' OR (s.rail_subscription_id IS NOT NULL AND COALESCE(ps.status, '') NOT IN ('paused', 'canceled', 'absent')))
      AND (sqlc.narg(customer_id)::uuid IS NULL OR s.customer_id IN (SELECT customer_id FROM scope))
      AND NOT EXISTS (SELECT 1 FROM billing.psp_reads r WHERE r.merchant_id = s.merchant_id AND r.subscription_id = s.id
                      AND r.reasons && '{import,resolve_schedule,roster,unverified}')
), multi_cust AS MATERIALIZED (
    SELECT x.id, x.customer_id, x.covered_product_ids, x.covered_tier_groups, x.entitlements
    FROM (SELECT l.id, l.customer_id, l.covered_product_ids, l.covered_tier_groups, l.entitlements,
                 count(*) OVER (PARTITION BY l.customer_id) AS cnt
          FROM live l) x
    WHERE x.cnt > 1
), multi_email AS MATERIALIZED (
    SELECT x.id, x.email, x.covered_product_ids, x.covered_tier_groups, x.entitlements
    FROM (SELECT l.id, l.email, l.covered_product_ids, l.covered_tier_groups, l.entitlements,
                 count(*) OVER (PARTITION BY l.email) AS cnt
          FROM live l
          WHERE l.email <> '') x
    WHERE x.cnt > 1
), dup_ids AS (
    SELECT l.id
    FROM multi_cust l
    JOIN multi_cust o ON o.customer_id = l.customer_id AND o.id <> l.id
    WHERE o.covered_product_ids && l.covered_product_ids OR o.covered_tier_groups && l.covered_tier_groups OR o.entitlements && l.entitlements
    UNION
    SELECT l.id
    FROM multi_email l
    JOIN multi_email o ON o.email = l.email AND o.id <> l.id
    WHERE o.covered_product_ids && l.covered_product_ids OR o.covered_tier_groups && l.covered_tier_groups OR o.entitlements && l.entitlements
), matched AS (
    SELECT l.id, l.customer_id, l.product_id, l.tier_group, l.psp_id, l.rail, l.rail_subscription_id, l.status, l.price_id,
           l.provider_amount, l.provider_currency, l.started_at, l.email, l.entitlements, l.covered_product_ids, l.covered_tier_groups, p.key AS product_key
    FROM live l
    JOIN dup_ids d ON d.id = l.id
    JOIN billing.products p ON p.merchant_id = sqlc.arg(merchant_id)::uuid AND p.id = l.product_id
    ORDER BY CASE WHEN l.status = 'active' THEN 0 ELSE 1 END, l.started_at, l.id
    LIMIT sqlc.arg(row_limit)::int
)
SELECT m.id, m.customer_id, m.product_id, m.tier_group, m.psp_id, m.rail, m.rail_subscription_id, m.status, m.price_id,
       m.provider_amount, m.provider_currency, m.started_at::timestamptz AS started_at, m.email, m.entitlements, m.covered_product_ids, m.covered_tier_groups, m.product_key,
       COALESCE(lc.last_charge_at, '0001-01-01 00:00:00+00'::timestamptz)::timestamptz AS last_charge_at,
       ps.status AS provider_status,
       ps.raw_status AS provider_raw_status,
       ps.amount AS provider_schedule_amount,
       ps.raw_amount AS provider_schedule_raw_amount,
       ps.currency AS provider_schedule_currency,
       ps.interval_days AS provider_interval_days,
       ps.interval_months AS provider_interval_months,
       ps.next_billing_at AS provider_next_billing_at,
       ps.observed_at AS provider_observed_at
FROM matched m
LEFT JOIN billing.provider_schedules ps
  ON ps.merchant_id = sqlc.arg(merchant_id)::uuid
 AND ps.psp_id = m.psp_id
 AND m.rail_subscription_id IS NOT NULL
 AND ps.rail_subscription_key = billing.rail_subscription_key(m.rail, m.rail_subscription_id)
LEFT JOIN LATERAL (
    SELECT max(pay.occurred_at) AS last_charge_at FROM billing.payments pay
    WHERE pay.merchant_id = sqlc.arg(merchant_id)::uuid AND pay.subscription_id = m.id AND pay.amount > 0
      AND pay.reversal_kind IS NULL AND pay.deleted_at IS NULL
) lc ON true
ORDER BY CASE WHEN m.status = 'active' THEN 0 ELSE 1 END, m.started_at, m.id;

-- name: DuplicateSubscriptionCharges :many
-- A duplicate subscription's charges from since, when the subscription it
-- duplicates had begun: what its customer paid twice, newest first. Returned
-- is what its refunds and chargebacks already gave back, settled or pending.
SELECT pay.id, pay.amount, pay.currency, pay.occurred_at, pay.rail, pay.transaction_id,
       COALESCE((SELECT -sum(r.amount) FROM billing.payments r
                 WHERE r.merchant_id = pay.merchant_id AND r.refunded_payment_id = pay.id
                   AND r.status IN ('succeeded', 'pending') AND r.deleted_at IS NULL), 0)::bigint AS returned
FROM billing.payments pay
WHERE pay.merchant_id = sqlc.arg(merchant_id)::uuid AND pay.subscription_id = sqlc.arg(subscription_id)::uuid
  AND pay.amount > 0 AND pay.reversal_kind IS NULL AND pay.deleted_at IS NULL
  AND pay.occurred_at >= sqlc.arg(since)::timestamptz
ORDER BY pay.occurred_at DESC, pay.id DESC;
