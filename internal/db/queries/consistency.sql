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
-- payment is refunded (status, or a linked refund row) drops out. Purchases are
-- a jsonb array, oldest first: the last is the default cancel/refund target.
-- name: ConDuplicateOwnershipGrants :many
WITH live_ownership AS (
    SELECT g.id, g.customer_id, g.product_id, g.source_type, g.source_id,
           g.payment_id, g.starts_at, g.created_at,
           pay.amount AS payment_amount, pay.currency AS payment_currency,
           pay.purchased_at
    FROM billing.product_access g
    LEFT JOIN billing.payments pay ON pay.merchant_id = sqlc.arg(merchant_id)::uuid AND pay.id = g.payment_id AND pay.deleted_at IS NULL
    WHERE g.merchant_id = sqlc.arg(merchant_id)::uuid
      AND g.source_type = 'purchase'
      AND g.revoked_at IS NULL AND g.deleted_at IS NULL
      AND (g.source_id IS NULL OR g.source_id NOT LIKE 'include:%')
      AND g.starts_at <= sqlc.arg(now)::timestamptz
      AND (g.ends_at IS NULL OR g.ends_at > sqlc.arg(now)::timestamptz)
      AND (sqlc.narg(customer_id)::uuid IS NULL OR g.customer_id = sqlc.narg(customer_id)::uuid)
      AND (pay.id IS NULL OR (pay.status <> 'refunded' AND NOT EXISTS (
          SELECT 1 FROM billing.payments r WHERE r.merchant_id = sqlc.arg(merchant_id)::uuid AND r.refunded_payment_id = pay.id AND r.deleted_at IS NULL
      )))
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
           'purchased_at', COALESCE(lo.purchased_at, lo.starts_at)
       ) ORDER BY COALESCE(lo.purchased_at, lo.starts_at), lo.created_at) AS purchases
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
WITH charges AS (
    SELECT p.id, p.customer_id, p.subscription_id, p.invoice_id, p.amount, p.currency, p.purchased_at, p.transaction_id, p.rail,
           o.total,
           p.amount + COALESCE((SELECT SUM(r.amount) FROM billing.payments r
             WHERE r.merchant_id=p.merchant_id AND r.refunded_payment_id=p.id
               AND r.status IN ('succeeded','pending') AND r.deleted_at IS NULL),0) AS net_amount
    FROM billing.payments p
    JOIN billing.invoices o ON o.merchant_id=p.merchant_id AND o.id=p.invoice_id
    WHERE p.merchant_id=sqlc.arg(merchant_id)::uuid AND p.deleted_at IS NULL
      AND p.subscription_id IS NOT NULL AND p.status IN ('succeeded','refunded')
      AND p.money_movement='rail' AND p.amount>0 AND p.refunded_payment_id IS NULL
      AND (sqlc.narg(customer_id)::uuid IS NULL OR p.customer_id=sqlc.narg(customer_id)::uuid)
), excess AS (
    SELECT subscription_id, invoice_id, MIN(customer_id::text)::text AS user_id, MAX(total)::bigint AS total,
           MIN(currency)::text AS currency,
           jsonb_agg(jsonb_build_object('id', id, 'amount', amount, 'net', net_amount, 'purchased_at', purchased_at,
               'transaction_id', transaction_id, 'rail', rail) ORDER BY purchased_at, id) AS charges
    FROM charges GROUP BY subscription_id, invoice_id HAVING SUM(net_amount)>MAX(total)
)
SELECT e.subscription_id, e.invoice_id::text AS period_key, e.user_id, s.psp_id,
       l.product_id, l.product_key, e.total, e.currency, e.charges
FROM excess e
JOIN billing.subscriptions s ON s.merchant_id=sqlc.arg(merchant_id)::uuid AND s.id=e.subscription_id
JOIN LATERAL (SELECT line.product_id, prod.key::text AS product_key
    FROM billing.invoice_lines line JOIN billing.products prod ON prod.merchant_id=line.merchant_id AND prod.id=line.product_id
    WHERE line.merchant_id=sqlc.arg(merchant_id)::uuid AND line.invoice_id=e.invoice_id
    ORDER BY line.position LIMIT 1) l ON true
ORDER BY e.invoice_id
LIMIT sqlc.arg(row_limit)::int;

-- name: ConOverlappingHistoryCharges :many
-- A subscription's charges no accepted schedule cycle holds, each its own
-- bill of one cadence from the charge (provider_pre_schedule), where one was
-- made on a day the bill before it still covered: a period charged twice
-- that no single bill shows. Oldest first, each with its bill and its net of
-- settled and pending refunds; the caller walks them into periods.
WITH charges AS (
    SELECT p.id, p.customer_id, p.subscription_id, p.invoice_id, p.amount, p.currency, p.purchased_at, p.transaction_id, p.rail,
           o.total, o.period_ends_at,
           p.amount + COALESCE((SELECT SUM(r.amount) FROM billing.payments r
             WHERE r.merchant_id=p.merchant_id AND r.refunded_payment_id=p.id
               AND r.status IN ('succeeded','pending') AND r.deleted_at IS NULL),0) AS net_amount,
           lag(o.period_ends_at) OVER (PARTITION BY p.subscription_id ORDER BY p.purchased_at, p.id) AS prior_ends_at
    FROM billing.payments p
    JOIN billing.invoices o ON o.merchant_id=p.merchant_id AND o.id=p.invoice_id
    WHERE p.merchant_id=sqlc.arg(merchant_id)::uuid AND p.deleted_at IS NULL
      AND p.subscription_id IS NOT NULL AND p.status IN ('succeeded','refunded')
      AND p.money_movement='rail' AND p.amount>0 AND p.refunded_payment_id IS NULL
      AND o.period_ends_at IS NOT NULL
      AND EXISTS (SELECT 1 FROM billing.provider_bills b WHERE b.merchant_id=o.merchant_id AND b.invoice_id=o.id AND b.source_kind='provider_pre_schedule')
      AND (sqlc.narg(customer_id)::uuid IS NULL OR p.customer_id=sqlc.narg(customer_id)::uuid)
), overlapping AS (
    SELECT DISTINCT subscription_id FROM charges
    WHERE (purchased_at AT TIME ZONE 'UTC')::date < (prior_ends_at AT TIME ZONE 'UTC')::date
)
SELECT c.subscription_id, MIN(c.customer_id::text)::text AS user_id, s.psp_id, s.product_id, prod.key::text AS product_key,
       jsonb_agg(jsonb_build_object('id', c.id, 'amount', c.amount, 'net', c.net_amount, 'purchased_at', c.purchased_at,
           'transaction_id', c.transaction_id, 'rail', c.rail, 'invoice_id', c.invoice_id, 'total', c.total, 'currency', c.currency,
           'period_ends_at', c.period_ends_at) ORDER BY c.purchased_at, c.id) AS charges
FROM charges c
JOIN overlapping ov ON ov.subscription_id=c.subscription_id
JOIN billing.subscriptions s ON s.merchant_id=sqlc.arg(merchant_id)::uuid AND s.id=c.subscription_id
JOIN billing.products prod ON prod.merchant_id=s.merchant_id AND prod.id=s.product_id
GROUP BY c.subscription_id, s.psp_id, s.product_id, prod.key
ORDER BY c.subscription_id
LIMIT sqlc.arg(row_limit)::int;

-- consistency.subscription.duplicate: subscriptions a read confirmed live
-- (active, past_due or awaiting_method; neither unverified nor pending) and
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
    SELECT c.id AS customer_id FROM billing.customers c
    WHERE c.merchant_id = sqlc.arg(merchant_id)::uuid
      AND (sqlc.narg(customer_id)::uuid IS NULL OR c.id = sqlc.narg(customer_id)::uuid)
    UNION
    SELECT o.customer_id FROM billing.customer_contacts me
    JOIN billing.customer_contacts o ON o.merchant_id = me.merchant_id AND lower(o.email) = lower(me.email)
    WHERE me.merchant_id = sqlc.arg(merchant_id)::uuid AND me.customer_id = sqlc.narg(customer_id)::uuid AND me.email IS NOT NULL
), live AS (
    SELECT s.id, s.customer_id, s.product_id, s.tier_group, s.psp_id, s.rail, s.rail_subscription_id, s.status, s.price_id,
           CASE WHEN t.price_id IS NOT NULL THEN t.amount END AS provider_amount, CASE WHEN t.price_id IS NOT NULL THEN t.currency END AS provider_currency, COALESCE(s.started_at, s.created_at) AS started_at, COALESCE(lower(cc.email), '') AS email,
           ARRAY(SELECT pe.entitlement::text FROM billing.product_entitlements pe
                 WHERE pe.merchant_id = s.merchant_id AND pe.product_id = s.product_id AND pe.removed_at IS NULL)::text[] AS entitlements
    FROM billing.subscriptions s
    JOIN scope ON scope.customer_id = s.customer_id
    LEFT JOIN billing.customer_contacts cc ON cc.merchant_id = s.merchant_id AND cc.customer_id = s.customer_id
    -- Its terms at at: the version of its provider schedule in force then.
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
    WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid AND s.deleted_at IS NULL
      AND s.status IN ('active', 'past_due', 'awaiting_method') AND s.canceled_at IS NULL
      AND NOT EXISTS (SELECT 1 FROM billing.psp_reads r WHERE r.merchant_id = s.merchant_id AND r.subscription_id = s.id
                      AND r.reason IN ('import', 'resolve_schedule', 'roster'))
)
SELECT l.id, l.customer_id, l.product_id, l.tier_group, l.psp_id, l.rail, l.rail_subscription_id, l.status, l.price_id,
       l.provider_amount, l.provider_currency, l.started_at::timestamptz AS started_at, l.email, l.entitlements, p.key AS product_key,
       COALESCE(lc.last_charge_at, '0001-01-01 00:00:00+00'::timestamptz)::timestamptz AS last_charge_at
FROM live l
JOIN billing.products p ON p.merchant_id = sqlc.arg(merchant_id)::uuid AND p.id = l.product_id
LEFT JOIN LATERAL (
    SELECT pay.purchased_at AS last_charge_at FROM billing.payments pay
    WHERE pay.merchant_id = sqlc.arg(merchant_id)::uuid AND pay.subscription_id = l.id AND pay.amount > 0
      AND pay.reversal_kind IS NULL AND pay.status IN ('succeeded', 'refunded') AND pay.deleted_at IS NULL
    ORDER BY pay.purchased_at DESC LIMIT 1
) lc ON true
WHERE EXISTS (
    SELECT 1 FROM live o
    WHERE o.id <> l.id AND (o.customer_id = l.customer_id OR (l.email <> '' AND o.email = l.email))
      AND (o.product_id = l.product_id OR o.tier_group = l.tier_group OR o.entitlements && l.entitlements))
ORDER BY l.started_at, l.id
LIMIT sqlc.arg(row_limit)::int;

-- name: DuplicateSubscriptionCharges :many
-- A duplicate subscription's charges from since, when the subscription it
-- duplicates had begun: what its customer paid twice. Returned is what its
-- refunds and chargebacks already gave back, settled or pending.
SELECT pay.id, pay.amount, pay.currency, pay.purchased_at, pay.rail, pay.transaction_id,
       COALESCE((SELECT -sum(r.amount) FROM billing.payments r
                 WHERE r.merchant_id = pay.merchant_id AND r.refunded_payment_id = pay.id
                   AND r.status IN ('succeeded', 'pending') AND r.deleted_at IS NULL), 0)::bigint AS returned
FROM billing.payments pay
WHERE pay.merchant_id = sqlc.arg(merchant_id)::uuid AND pay.subscription_id = sqlc.arg(subscription_id)::uuid
  AND pay.amount > 0 AND pay.reversal_kind IS NULL AND pay.status IN ('succeeded', 'refunded') AND pay.deleted_at IS NULL
  AND pay.purchased_at >= sqlc.arg(since)::timestamptz
ORDER BY pay.purchased_at, pay.id;
