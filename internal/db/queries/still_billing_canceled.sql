-- Still-billing canceled subscriptions (non-terminal cancel_type with confirmed
-- provider rail payments after ended_at): active duplicate provider schedules
-- and solo schedules missing verification/access. All queries are merchant-scoped
-- and compare against engine-clock timestamps passed in.

-- name: ConStillBillingCanceledSchedules :many
-- Canceled subscriptions with non-terminal cancel_type ('unknown', 'expired',
-- 'failed_payment', or NULL) that received confirmed positive unrefunded
-- provider rail payment(s) after COALESCE(ended_at, canceled_at) within
-- active_since (60d), and have not been confirmed stopped at the provider since
-- their latest such charge.
WITH recent_charges AS (
    SELECT p.subscription_id,
           p.id AS payment_id,
           p.amount,
           p.currency,
           p.occurred_at,
           p.amount + COALESCE((
               SELECT SUM(r.amount)
               FROM billing.payments r
               WHERE r.merchant_id = p.merchant_id
                 AND r.refunded_payment_id = p.id
                 AND r.status IN ('succeeded', 'pending')
                 AND r.deleted_at IS NULL
           ), 0) AS net_amount
    FROM billing.payments p
    JOIN billing.subscriptions s
      ON s.merchant_id = p.merchant_id
     AND s.id = p.subscription_id
    WHERE p.merchant_id = sqlc.arg(merchant_id)::uuid
      AND p.deleted_at IS NULL
      AND p.subscription_id IS NOT NULL
      AND p.channel = 'rail'
      AND p.amount > 0
      AND p.reversal_kind IS NULL
      AND p.refunded_payment_id IS NULL
      AND p.occurred_at >= sqlc.arg(refund_since)::timestamptz
      AND (sqlc.narg(customer_id)::uuid IS NULL OR p.customer_id = sqlc.narg(customer_id)::uuid)
      AND s.deleted_at IS NULL
      AND s.status = 'canceled'
      AND (s.cancel_type IS NULL OR s.cancel_type IN ('unknown', 'expired', 'failed_payment'))
      AND COALESCE(s.ended_at, s.canceled_at) IS NOT NULL
      AND p.occurred_at > COALESCE(s.ended_at, s.canceled_at)
), unrefunded AS (
    SELECT subscription_id, payment_id, amount, currency, occurred_at
    FROM recent_charges
    WHERE net_amount > 0
), summary AS (
    SELECT DISTINCT ON (subscription_id)
           subscription_id,
           payment_id AS latest_payment_id,
           amount AS latest_amount,
           currency AS latest_currency,
           occurred_at AS latest_charged_at,
           COUNT(*) OVER (PARTITION BY subscription_id)::int AS recent_charge_count
    FROM unrefunded
    ORDER BY subscription_id, occurred_at DESC, payment_id DESC
)
SELECT s.id,
       s.customer_id,
       s.product_id,
       prod.key AS product_key,
       s.tier_group,
       COALESCE(prod.entitlements, '{}')::text[] AS entitlements,
       s.psp_id,
       s.rail,
       s.rail_subscription_id,
       s.cancel_type,
       COALESCE(s.started_at, s.created_at)::timestamptz AS started_at,
       COALESCE(s.ended_at, s.canceled_at)::timestamptz AS ended_at,
       s.provider_read_at,
       CASE WHEN s.terms_price_id = s.price_id THEN s.terms_amount END AS terms_amount,
       CASE WHEN s.terms_price_id = s.price_id THEN s.terms_currency END AS terms_currency,
       CASE WHEN s.terms_price_id = s.price_id THEN s.terms_cadence_hours END AS terms_cadence_hours,
       CASE WHEN s.terms_price_id = s.price_id THEN s.terms_cadence_months END AS terms_cadence_months,
       pr.amount AS price_amount,
       pr.currency AS price_currency,
       pr.billing_interval_hours AS price_cadence_hours,
       pr.billing_interval_months AS price_cadence_months,
       sm.latest_payment_id,
       sm.latest_amount,
       sm.latest_currency,
       sm.latest_charged_at::timestamptz AS latest_charged_at,
       sm.recent_charge_count,
       EXISTS (
           SELECT 1
           FROM billing.product_access pa
           WHERE pa.merchant_id = s.merchant_id
             AND pa.customer_id = s.customer_id
             AND pa.product_id = s.product_id
             AND pa.deleted_at IS NULL
             AND pa.revoked_at IS NULL
             AND pa.starts_at <= sqlc.arg(now)::timestamptz
             AND (pa.ends_at IS NULL OR pa.ends_at > sqlc.arg(now)::timestamptz)
       )::boolean AS has_active_access,
       EXISTS (
           SELECT 1
           FROM billing.psp_reads r
           WHERE r.merchant_id = s.merchant_id
             AND r.subscription_id = s.id
       )::boolean AS read_queued
FROM summary sm
JOIN billing.subscriptions s
  ON s.merchant_id = sqlc.arg(merchant_id)::uuid
 AND s.id = sm.subscription_id
JOIN billing.products prod
  ON prod.merchant_id = s.merchant_id
 AND prod.id = s.product_id
LEFT JOIN billing.prices pr
  ON pr.merchant_id = s.merchant_id
 AND pr.id = s.price_id
WHERE sm.latest_charged_at >= sqlc.arg(active_since)::timestamptz
  AND (s.provider_ended_at IS NULL OR s.provider_ended_at < sm.latest_charged_at)
  AND NOT EXISTS (
      SELECT 1
      FROM billing.actions a
      WHERE a.merchant_id = s.merchant_id
        AND a.subscription_id = s.id
        AND a.intent_type = 'provider_cancel'
        AND a.status = 'succeeded'
        AND COALESCE(a.executed_at, a.updated_at) >= sm.latest_charged_at
  )
ORDER BY s.customer_id, s.id
LIMIT sqlc.arg(row_limit)::int;

-- name: ListCustomerPeerLiveSubscriptions :many
-- All live (active, past_due, awaiting_method, unverified) subscriptions for
-- the named customers, with their recurring price/terms and latest confirmed
-- rail payment within refund_since (180d).
SELECT s.id,
       s.customer_id,
       s.product_id,
       prod.key AS product_key,
       s.tier_group,
       COALESCE(prod.entitlements, '{}')::text[] AS entitlements,
       s.psp_id,
       s.rail,
       s.rail_subscription_id,
       s.status,
       COALESCE(s.started_at, s.created_at)::timestamptz AS started_at,
       CASE WHEN s.terms_price_id = s.price_id THEN s.terms_amount END AS terms_amount,
       CASE WHEN s.terms_price_id = s.price_id THEN s.terms_currency END AS terms_currency,
       CASE WHEN s.terms_price_id = s.price_id THEN s.terms_cadence_hours END AS terms_cadence_hours,
       CASE WHEN s.terms_price_id = s.price_id THEN s.terms_cadence_months END AS terms_cadence_months,
       pr.amount AS price_amount,
       pr.currency AS price_currency,
       pr.billing_interval_hours AS price_cadence_hours,
       pr.billing_interval_months AS price_cadence_months,
       COALESCE(lc.latest_payment_id, '00000000-0000-0000-0000-000000000000'::uuid)::uuid AS latest_payment_id,
       COALESCE(lc.latest_amount, 0)::bigint AS latest_amount,
       COALESCE(lc.latest_currency, '')::text AS latest_currency,
       COALESCE(lc.latest_charged_at, '0001-01-01 00:00:00+00'::timestamptz)::timestamptz AS latest_charged_at,
       COALESCE(lc.recent_charge_count, 0)::int AS recent_charge_count
FROM billing.subscriptions s
JOIN billing.products prod
  ON prod.merchant_id = s.merchant_id
 AND prod.id = s.product_id
LEFT JOIN billing.prices pr
  ON pr.merchant_id = s.merchant_id
 AND pr.id = s.price_id
LEFT JOIN LATERAL (
    SELECT pay.id AS latest_payment_id,
           pay.amount AS latest_amount,
           pay.currency AS latest_currency,
           pay.occurred_at AS latest_charged_at,
           COUNT(*) OVER ()::int AS recent_charge_count
    FROM billing.payments pay
    WHERE pay.merchant_id = s.merchant_id
      AND pay.subscription_id = s.id
      AND pay.channel = 'rail'
      AND pay.amount > 0
      AND pay.reversal_kind IS NULL
      AND pay.refunded_payment_id IS NULL
      AND pay.deleted_at IS NULL
      AND pay.occurred_at >= sqlc.arg(refund_since)::timestamptz
      AND pay.amount + COALESCE((
          SELECT SUM(r.amount)
          FROM billing.payments r
          WHERE r.merchant_id = pay.merchant_id
            AND r.refunded_payment_id = pay.id
            AND r.status IN ('succeeded', 'pending')
            AND r.deleted_at IS NULL
      ), 0) > 0
    ORDER BY pay.occurred_at DESC, pay.id DESC
    LIMIT 1
) lc ON true
WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid
  AND s.customer_id = ANY(sqlc.arg(customer_ids)::uuid[])
  AND s.deleted_at IS NULL
  AND s.status IN ('active', 'past_due', 'awaiting_method', 'unverified')
ORDER BY s.customer_id, COALESCE(s.started_at, s.created_at), s.id;

-- name: ListSubscriptionRecentRefundableCharges :many
-- Confirmed positive rail charges of subscription_id within since (180d) and
-- strictly after optional after_at, ordered newest first, with returned totals.
SELECT pay.id,
       pay.amount,
       pay.currency,
       pay.occurred_at,
       pay.rail,
       pay.transaction_id,
       COALESCE((
           SELECT -SUM(r.amount)
           FROM billing.payments r
           WHERE r.merchant_id = pay.merchant_id
             AND r.refunded_payment_id = pay.id
             AND r.status IN ('succeeded', 'pending')
             AND r.deleted_at IS NULL
       ), 0)::bigint AS returned
FROM billing.payments pay
WHERE pay.merchant_id = sqlc.arg(merchant_id)::uuid
  AND pay.subscription_id = sqlc.arg(subscription_id)::uuid
  AND pay.channel = 'rail'
  AND pay.amount > 0
  AND pay.reversal_kind IS NULL
  AND pay.refunded_payment_id IS NULL
  AND pay.deleted_at IS NULL
  AND pay.occurred_at >= sqlc.arg(since)::timestamptz
  AND (sqlc.narg(after_at)::timestamptz IS NULL OR pay.occurred_at > sqlc.narg(after_at)::timestamptz)
ORDER BY pay.occurred_at DESC, pay.id DESC;

-- name: GetLatestStillBillingCharge :one
-- The single most recent confirmed unrefunded positive rail charge of
-- subscription_id occurring after after_at and within since (60d).
SELECT pay.id,
       pay.amount,
       pay.currency,
       pay.occurred_at,
       pay.invoice_id
FROM billing.payments pay
WHERE pay.merchant_id = sqlc.arg(merchant_id)::uuid
  AND pay.subscription_id = sqlc.arg(subscription_id)::uuid
  AND pay.channel = 'rail'
  AND pay.amount > 0
  AND pay.reversal_kind IS NULL
  AND pay.refunded_payment_id IS NULL
  AND pay.deleted_at IS NULL
  AND pay.occurred_at > sqlc.arg(after_at)::timestamptz
  AND pay.occurred_at >= sqlc.arg(since)::timestamptz
  AND pay.amount + COALESCE((
      SELECT SUM(r.amount)
      FROM billing.payments r
      WHERE r.merchant_id = pay.merchant_id
        AND r.refunded_payment_id = pay.id
        AND r.status IN ('succeeded', 'pending')
        AND r.deleted_at IS NULL
  ), 0) > 0
ORDER BY pay.occurred_at DESC, pay.id DESC
LIMIT 1;

-- name: HasOtherLivePeerSubscription :one
-- Reports whether customer_id holds another live subscription on the same
-- product, tier group, or overlapping entitlement (excluding exclude_id).
SELECT EXISTS (
    SELECT 1
    FROM billing.subscriptions s
    JOIN billing.products p
      ON p.merchant_id = s.merchant_id
     AND p.id = s.product_id
    WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid
      AND s.customer_id = sqlc.arg(customer_id)::uuid
      AND s.id <> sqlc.arg(exclude_id)::uuid
      AND s.deleted_at IS NULL
      AND s.status IN ('active', 'past_due', 'awaiting_method', 'unverified')
      AND (
          s.product_id = sqlc.arg(product_id)::uuid
          OR (sqlc.narg(tier_group)::text IS NOT NULL AND s.tier_group = sqlc.narg(tier_group)::text)
          OR (COALESCE(p.entitlements, '{}') && sqlc.arg(entitlements)::text[])
      )
)::boolean AS has_peer;

-- name: HasProviderCancelSucceededSince :one
-- Reports whether a provider_cancel action succeeded for subscription_id at or
-- after since.
SELECT EXISTS (
    SELECT 1
    FROM billing.actions a
    WHERE a.merchant_id = sqlc.arg(merchant_id)::uuid
      AND a.subscription_id = sqlc.arg(subscription_id)::uuid
      AND a.intent_type = 'provider_cancel'
      AND a.status = 'succeeded'
      AND COALESCE(a.executed_at, a.updated_at) >= sqlc.arg(since)::timestamptz
)::boolean AS stopped;

-- name: ListStillBillingObserveMerchants :many
-- CROSS-MERCHANT: active merchants that hold an open still-billing canceled
-- incident or have a non-terminal canceled subscription with a recent positive
-- unreversed rail payment after COALESCE(ended_at, canceled_at). Keyset-paged
-- by merchant id.
SELECT m.id
FROM billing.merchants m
WHERE m.status = 'active'
  AND m.deleted_at IS NULL
  AND m.id > sqlc.arg(after_merchant_id)::uuid
  AND (
      EXISTS (
          SELECT 1
          FROM billing.incidents f
          WHERE f.merchant_id = m.id
            AND f.type IN ('billing.duplicate', 'access.missing')
            AND f.state = 'open'
            AND left(f.subject, 23) = 'still_billing_canceled:'
      )
      OR EXISTS (
          SELECT 1
          FROM billing.payments p
          JOIN billing.subscriptions s
            ON s.merchant_id = p.merchant_id
           AND s.id = p.subscription_id
          WHERE p.merchant_id = m.id
            AND p.deleted_at IS NULL
            AND p.subscription_id IS NOT NULL
            AND p.channel = 'rail'
            AND p.amount > 0
            AND p.reversal_kind IS NULL
            AND p.refunded_payment_id IS NULL
            AND p.occurred_at >= sqlc.arg(active_since)::timestamptz
            AND s.deleted_at IS NULL
            AND s.status = 'canceled'
            AND (s.cancel_type IS NULL OR s.cancel_type IN ('unknown', 'expired', 'failed_payment'))
            AND COALESCE(s.ended_at, s.canceled_at) IS NOT NULL
            AND p.occurred_at > COALESCE(s.ended_at, s.canceled_at)
      )
  )
ORDER BY m.id
LIMIT sqlc.arg(merchant_limit)::int;
