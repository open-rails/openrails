-- Fleet dashboard: cross-merchant aggregates only, never merchant rows. A NULL
-- exclude_merchant_id excludes nothing. Money counts when it moved on a live
-- PSP or on none: a test PSP's sale is never fleet revenue.

-- name: FleetMerchantFunnel :one
SELECT count(*)::bigint AS total,
       (count(*) FILTER (WHERE EXISTS (
           SELECT 1 FROM billing.psps p
            WHERE p.merchant_id = m.id AND p.superseded_at IS NULL)))::bigint AS armed,
       (count(*) FILTER (WHERE EXISTS (
           SELECT 1 FROM billing.payments pay
            WHERE pay.merchant_id = m.id AND pay.reversal_kind IS NULL AND pay.deleted_at IS NULL
              AND (pay.psp_id IS NULL OR EXISTS (SELECT 1 FROM billing.psps lp WHERE lp.merchant_id = pay.merchant_id AND lp.id = pay.psp_id AND lp.live))
              AND pay.occurred_at <= sqlc.arg(as_of)::timestamptz)))::bigint AS first_revenue,
       (count(*) FILTER (WHERE EXISTS (
           SELECT 1 FROM billing.payments pay
            WHERE pay.merchant_id = m.id AND pay.reversal_kind IS NULL AND pay.deleted_at IS NULL
              AND (pay.psp_id IS NULL OR EXISTS (SELECT 1 FROM billing.psps lp WHERE lp.merchant_id = pay.merchant_id AND lp.id = pay.psp_id AND lp.live))
              AND pay.occurred_at >= sqlc.arg(since)::timestamptz
              AND pay.occurred_at <= sqlc.arg(as_of)::timestamptz)))::bigint AS active_revenue
FROM billing.merchants m
WHERE m.deleted_at IS NULL AND m.status = 'active' AND m.environment = 'live'
  AND (sqlc.narg(exclude_merchant_id)::uuid IS NULL OR m.id <> sqlc.narg(exclude_merchant_id)::uuid);

-- Settled sale volume per currency in the window. Sale rows only.
-- name: FleetRevenueByCurrency :many
SELECT p.currency::text AS currency, count(*)::bigint AS payments, COALESCE(sum(p.amount), 0)::bigint AS settled_amount
FROM billing.payments p
JOIN billing.merchants m ON m.id = p.merchant_id AND m.environment = 'live'
WHERE p.reversal_kind IS NULL AND p.deleted_at IS NULL
  AND (p.psp_id IS NULL OR EXISTS (SELECT 1 FROM billing.psps lp WHERE lp.merchant_id = p.merchant_id AND lp.id = p.psp_id AND lp.live))
  AND p.occurred_at >= sqlc.arg(since)::timestamptz
  AND p.occurred_at <= sqlc.arg(as_of)::timestamptz
  AND (sqlc.narg(exclude_merchant_id)::uuid IS NULL OR p.merchant_id <> sqlc.narg(exclude_merchant_id)::uuid)
GROUP BY p.currency
ORDER BY p.currency;

-- Per-rail approved and declined charge attempts and chargebacks in the window.
-- name: FleetRailHealth :many
WITH charges AS (
    SELECT a.rail AS r,
           count(*) FILTER (WHERE a.outcome = 'approved') AS ok,
           count(*) FILTER (WHERE a.outcome <> 'approved') AS refused
      FROM billing.payment_attempts a
      JOIN billing.merchants m ON m.id = a.merchant_id AND m.environment = 'live'
     WHERE a.attempted_at >= sqlc.arg(since)::timestamptz AND a.attempted_at <= sqlc.arg(as_of)::timestamptz AND a.kind <> 'verify'
       AND EXISTS (SELECT 1 FROM billing.psps lp WHERE lp.merchant_id = a.merchant_id AND lp.id = a.psp_id AND lp.live)
       AND (sqlc.narg(exclude_merchant_id)::uuid IS NULL OR a.merchant_id <> sqlc.narg(exclude_merchant_id)::uuid)
     GROUP BY a.rail
), disputes AS (
    SELECT p.rail AS r, count(*) AS n
      FROM billing.payments p
      JOIN billing.merchants m ON m.id = p.merchant_id AND m.environment = 'live'
     WHERE p.occurred_at >= sqlc.arg(since)::timestamptz AND p.occurred_at <= sqlc.arg(as_of)::timestamptz AND p.reversal_kind = 'chargeback' AND p.status = 'succeeded'
       AND p.deleted_at IS NULL
       AND EXISTS (SELECT 1 FROM billing.psps lp WHERE lp.merchant_id = p.merchant_id AND lp.id = p.psp_id AND lp.live)
       AND (sqlc.narg(exclude_merchant_id)::uuid IS NULL OR p.merchant_id <> sqlc.narg(exclude_merchant_id)::uuid)
     GROUP BY p.rail
)
SELECT COALESCE(c.r, d.r)::text AS rail, COALESCE(c.ok, 0)::bigint AS succeeded,
       COALESCE(c.refused, 0)::bigint AS failed, COALESCE(d.n, 0)::bigint AS chargebacks
FROM charges c
FULL JOIN disputes d ON d.r = c.r
ORDER BY 1;

-- Fleet MRR per currency: each active subscription's level, its latest MRR
-- fact.
-- name: FleetMRRByCurrency :many
WITH active_subs AS (
    SELECT s.merchant_id, s.id AS subscription_id
    FROM billing.subscriptions s
    JOIN billing.merchants m ON m.id = s.merchant_id AND m.environment = 'live'
    JOIN billing.prices pr ON pr.merchant_id = s.merchant_id AND pr.id = s.price_id
    JOIN billing.psps lp ON lp.merchant_id = s.merchant_id AND lp.id = s.psp_id AND lp.live
    WHERE s.status = 'active' AND s.deleted_at IS NULL
      AND (pr.billing_interval_hours > 0 OR pr.billing_interval_months > 0)
      AND (sqlc.narg(exclude_merchant_id)::uuid IS NULL OR s.merchant_id <> sqlc.narg(exclude_merchant_id)::uuid)
), latest_items AS (
    SELECT DISTINCT ON (l.merchant_id, l.subscription_id, l.subscription_item_id)
           l.merchant_id, l.subscription_id, l.subscription_item_id, l.currency, l.mrr_after AS mrr
    FROM active_subs a
    JOIN billing.mrr_movement_lines l
      ON l.merchant_id = a.merchant_id AND l.subscription_id = a.subscription_id
     AND NOT l.scheduled
    ORDER BY l.merchant_id, l.subscription_id, l.subscription_item_id, l.occurred_at DESC, l.seq DESC, l.id DESC
), per_sub AS (
    SELECT x.merchant_id, x.subscription_id,
           (array_agg(x.currency ORDER BY (x.mrr > 0) DESC, x.subscription_item_id))[1] AS currency,
           sum(x.mrr)::bigint AS mrr
    FROM latest_items x
    GROUP BY x.merchant_id, x.subscription_id
)
SELECT m.currency::text AS currency, count(*)::bigint AS subscriptions, COALESCE(sum(m.mrr), 0)::bigint AS monthly_amount
FROM per_sub m
GROUP BY 1
ORDER BY 1;

-- Canonical week list so bucket alignment matches the aggregates' date_trunc:
-- UTC weeks, whatever the session's zone.
-- name: FleetWeeks :many
SELECT generate_series(date_trunc('week', sqlc.arg(since)::timestamptz, 'UTC'), date_trunc('week', sqlc.arg(as_of)::timestamptz, 'UTC'), interval '168 hours')::timestamptz AS week_start;

-- name: FleetWeeklyNewMerchants :many
SELECT date_trunc('week', created_at, 'UTC')::timestamptz AS week_start, count(*)::bigint AS merchants
FROM billing.merchants
WHERE deleted_at IS NULL AND status = 'active' AND environment = 'live'
  AND created_at >= date_trunc('week', sqlc.arg(since)::timestamptz, 'UTC')
  AND created_at <= sqlc.arg(as_of)::timestamptz
  AND (sqlc.narg(exclude_merchant_id)::uuid IS NULL OR id <> sqlc.narg(exclude_merchant_id)::uuid)
GROUP BY 1;

-- Weekly count of distinct merchants with a settled sale; a count, never the list.
-- name: FleetWeeklyActiveMerchants :many
SELECT date_trunc('week', p.occurred_at, 'UTC')::timestamptz AS week_start, count(DISTINCT p.merchant_id)::bigint AS merchants
FROM billing.payments p
JOIN billing.merchants m ON m.id = p.merchant_id AND m.environment = 'live'
WHERE p.reversal_kind IS NULL AND p.deleted_at IS NULL
  AND (p.psp_id IS NULL OR EXISTS (SELECT 1 FROM billing.psps lp WHERE lp.merchant_id = p.merchant_id AND lp.id = p.psp_id AND lp.live))
  AND p.occurred_at >= date_trunc('week', sqlc.arg(since)::timestamptz, 'UTC')
  AND p.occurred_at <= sqlc.arg(as_of)::timestamptz
  AND (sqlc.narg(exclude_merchant_id)::uuid IS NULL OR p.merchant_id <> sqlc.narg(exclude_merchant_id)::uuid)
GROUP BY 1;

-- Weekly subscription cancellations: the churn proxy on the fleet trend chart.
-- name: FleetWeeklyCanceledSubscriptions :many
SELECT date_trunc('week', s.canceled_at, 'UTC')::timestamptz AS week_start, count(*)::bigint AS cancellations
FROM billing.subscriptions s
JOIN billing.merchants m ON m.id = s.merchant_id AND m.environment = 'live'
WHERE s.canceled_at IS NOT NULL AND s.deleted_at IS NULL
  AND EXISTS (SELECT 1 FROM billing.psps lp WHERE lp.merchant_id = s.merchant_id AND lp.id = s.psp_id AND lp.live)
  AND s.canceled_at >= date_trunc('week', sqlc.arg(since)::timestamptz, 'UTC')
  AND s.canceled_at <= sqlc.arg(as_of)::timestamptz
  AND (sqlc.narg(exclude_merchant_id)::uuid IS NULL OR s.merchant_id <> sqlc.narg(exclude_merchant_id)::uuid)
GROUP BY 1;

-- Weekly settled sale volume per currency. Sale rows only.
-- name: FleetWeeklyVolume :many
SELECT date_trunc('week', p.occurred_at, 'UTC')::timestamptz AS week_start, p.currency::text AS currency,
       count(*)::bigint AS payments, COALESCE(sum(p.amount), 0)::bigint AS settled_amount
FROM billing.payments p
JOIN billing.merchants m ON m.id = p.merchant_id AND m.environment = 'live'
WHERE p.reversal_kind IS NULL AND p.deleted_at IS NULL
  AND (p.psp_id IS NULL OR EXISTS (SELECT 1 FROM billing.psps lp WHERE lp.merchant_id = p.merchant_id AND lp.id = p.psp_id AND lp.live))
  AND p.occurred_at >= date_trunc('week', sqlc.arg(since)::timestamptz, 'UTC')
  AND p.occurred_at <= sqlc.arg(as_of)::timestamptz
  AND (sqlc.narg(exclude_merchant_id)::uuid IS NULL OR p.merchant_id <> sqlc.narg(exclude_merchant_id)::uuid)
GROUP BY 1, 2
ORDER BY 1, 2;
