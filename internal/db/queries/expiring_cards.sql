-- name: SummarizeExpiringCards :many
-- Active and past_due non-canceling priced subscriptions whose effective saved
-- card is already expired (with no settled positive payment on or after its
-- recorded expiry) or expires within 60 days, grouped by expiry window,
-- subscription status, and currency.
SELECT w.expiry_window::text AS expiry_window,
       s.status,
       terms.currency,
       count(*)::int AS subscription_count,
       COALESCE(sum(mrr.monthly_mrr), 0)::bigint AS monthly_mrr
FROM billing.subscriptions s
JOIN billing.customers cu ON cu.merchant_id = s.merchant_id AND cu.id = s.customer_id
JOIN billing.payment_methods pm
  ON pm.merchant_id = s.merchant_id
 AND pm.id = COALESCE(s.payment_method_id, CASE WHEN s.collection_policy = 'engine' AND s.card_subscription THEN cu.default_payment_method_id END)
LEFT JOIN billing.prices pr ON pr.merchant_id = s.merchant_id AND pr.id = s.price_id
LEFT JOIN billing.provider_schedules ps
  ON ps.merchant_id = s.merchant_id
 AND ps.psp_id = s.psp_id
 AND ps.rail_subscription_key = s.rail_subscription_key
CROSS JOIN LATERAL (
    SELECT (make_date(pm.card_exp_year::int, pm.card_exp_month::int, 1) + interval '1 month') AT TIME ZONE 'UTC' AS card_expires_at
) exp
CROSS JOIN LATERAL (
    SELECT CASE
               WHEN exp.card_expires_at <= sqlc.arg(now)::timestamptz THEN 'expired'
               WHEN exp.card_expires_at <= (date_trunc('month', sqlc.arg(now)::timestamptz AT TIME ZONE 'UTC') + interval '1 month') AT TIME ZONE 'UTC' THEN 'this_month'
               ELSE 'next_60_days'
           END AS expiry_window
) w
CROSS JOIN LATERAL (
    SELECT (s.terms_price_id IS NOT NULL AND s.terms_price_id = s.price_id AND s.terms_amount IS NOT NULL AND s.terms_currency IS NOT NULL) AS use_terms,
           GREATEST(COALESCE(s.quantity, 1), 1)::numeric AS seats
) m_sel
CROSS JOIN LATERAL (
    SELECT CASE WHEN m_sel.use_terms THEN s.terms_currency ELSE pr.currency END AS currency,
           CASE WHEN m_sel.use_terms THEN s.terms_amount::numeric ELSE COALESCE(pr.amount, 0)::numeric * m_sel.seats END AS cycle_amount,
           CASE WHEN m_sel.use_terms THEN COALESCE(s.terms_cadence_months, 0)
                WHEN pr.provider_snapshot ? 'provider_billing_interval_months' THEN substring(pr.provider_snapshot->>'provider_billing_interval_months' FROM '^[0-9]{1,4}$')::integer
                ELSE COALESCE(pr.billing_interval_months, 0) END AS raw_months,
           CASE WHEN m_sel.use_terms THEN COALESCE(s.terms_cadence_hours, 0)
                WHEN pr.provider_snapshot ? 'provider_billing_interval_hours' THEN substring(pr.provider_snapshot->>'provider_billing_interval_hours' FROM '^[0-9]{1,9}$')::integer
                ELSE COALESCE(pr.billing_interval_hours, 0) END AS raw_hours
) terms
CROSS JOIN LATERAL (
    SELECT COALESCE(NULLIF(terms.raw_months, 0),
                    CASE terms.raw_hours WHEN 720 THEN 1 WHEN 2160 THEN 3 WHEN 4320 THEN 6 WHEN 8760 THEN 12 END) AS months,
           terms.raw_hours AS hours
) cy
CROSS JOIN LATERAL (
    SELECT CASE
               WHEN cy.months > 0 THEN make_interval(months => cy.months)
               WHEN cy.hours > 0 THEN make_interval(hours => cy.hours)
               WHEN ps.interval_months > 0 THEN make_interval(months => ps.interval_months)
               WHEN ps.interval_days > 0 THEN make_interval(days => ps.interval_days)
               ELSE interval '1 month'
           END AS cadence
) cad
CROSS JOIN LATERAL (
    SELECT least(round(
        CASE
            WHEN cy.months > 0 THEN terms.cycle_amount / cy.months
            WHEN cy.hours = 168 THEN terms.cycle_amount * 52 / 12
            WHEN cy.hours > 0 THEN terms.cycle_amount * 730.485 / cy.hours
            ELSE 0
        END
    ), 1000000000000000)::bigint AS monthly_mrr
) mrr
WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid
  AND s.deleted_at IS NULL
  AND s.status IN ('active', 'past_due')
  AND NOT s.cancel_at_period_end
  AND (s.terms_amount IS NOT NULL OR s.price_id IS NOT NULL)
  AND pm.status NOT IN ('requires_action', 'removed', 'replaced')
  AND pm.card_exp_month IS NOT NULL
  AND pm.card_exp_year IS NOT NULL
  AND exp.card_expires_at <= sqlc.arg(now)::timestamptz + interval '60 days'
  AND NOT (
      s.status = 'active'
      AND (
          (s.current_period_starts_at IS NOT NULL AND s.current_period_starts_at >= exp.card_expires_at)
          OR (COALESCE(s.current_period_ends_at, ps.next_billing_at) IS NOT NULL
              AND COALESCE(s.current_period_ends_at, ps.next_billing_at) >= exp.card_expires_at + cad.cadence)
      )
  )
  AND NOT EXISTS (
      SELECT 1
      FROM billing.payments pay
      WHERE pay.merchant_id = s.merchant_id
        AND pay.subscription_id = s.id
        AND pay.deleted_at IS NULL
        AND pay.amount > 0
        AND pay.reversal_kind IS NULL
        AND pay.occurred_at >= exp.card_expires_at
  )
  AND NOT EXISTS (
      SELECT 1
      FROM billing.payments pay
      WHERE pay.merchant_id = s.merchant_id
        AND pay.payment_method_id = pm.id
        AND pay.deleted_at IS NULL
        AND pay.amount > 0
        AND pay.reversal_kind IS NULL
        AND pay.occurred_at >= exp.card_expires_at
  )
  AND NOT EXISTS (
      SELECT 1
      FROM billing.payment_attempts pa
      WHERE pa.merchant_id = s.merchant_id
        AND pa.subscription_id = s.id
        AND pa.outcome = 'approved'
        AND pa.kind <> 'verify'
        AND pa.attempted_at >= exp.card_expires_at
  )
  AND NOT EXISTS (
      SELECT 1
      FROM billing.payment_attempts pa
      WHERE pa.merchant_id = s.merchant_id
        AND pa.payment_method_id = pm.id
        AND pa.outcome = 'approved'
        AND pa.kind <> 'verify'
        AND pa.attempted_at >= exp.card_expires_at
  )
  AND (ps.last_billed_at IS NULL OR ps.last_billed_at < exp.card_expires_at)
GROUP BY w.expiry_window, s.status, terms.currency
ORDER BY w.expiry_window, s.status, terms.currency NULLS LAST;

-- name: ListExpiringCards :many
-- Active and past_due non-canceling priced subscriptions whose effective saved
-- card is already expired (with no settled positive payment on or after its
-- recorded expiry) or expires within 60 days, ordered earliest expiry first.
SELECT s.id AS subscription_id,
       s.customer_id,
       s.status,
       p.id AS product_id,
       p.display_name AS product_name,
       terms.currency,
       CASE WHEN terms.currency IS NOT NULL THEN mrr.monthly_mrr END AS monthly_mrr,
       pm.card_brand,
       pm.card_last4,
       pm.card_exp_month,
       pm.card_exp_year,
       w.expiry_window::text AS expiry_window,
       COALESCE(s.current_period_ends_at, ps.next_billing_at) AS next_billing_at
FROM billing.subscriptions s
JOIN billing.customers cu ON cu.merchant_id = s.merchant_id AND cu.id = s.customer_id
JOIN billing.products p ON p.merchant_id = s.merchant_id AND p.id = s.product_id
JOIN billing.payment_methods pm
  ON pm.merchant_id = s.merchant_id
 AND pm.id = COALESCE(s.payment_method_id, CASE WHEN s.collection_policy = 'engine' AND s.card_subscription THEN cu.default_payment_method_id END)
LEFT JOIN billing.prices pr ON pr.merchant_id = s.merchant_id AND pr.id = s.price_id
LEFT JOIN billing.provider_schedules ps
  ON ps.merchant_id = s.merchant_id
 AND ps.psp_id = s.psp_id
 AND ps.rail_subscription_key = s.rail_subscription_key
CROSS JOIN LATERAL (
    SELECT (make_date(pm.card_exp_year::int, pm.card_exp_month::int, 1) + interval '1 month') AT TIME ZONE 'UTC' AS card_expires_at
) exp
CROSS JOIN LATERAL (
    SELECT CASE
               WHEN exp.card_expires_at <= sqlc.arg(now)::timestamptz THEN 'expired'
               WHEN exp.card_expires_at <= (date_trunc('month', sqlc.arg(now)::timestamptz AT TIME ZONE 'UTC') + interval '1 month') AT TIME ZONE 'UTC' THEN 'this_month'
               ELSE 'next_60_days'
           END AS expiry_window
) w
CROSS JOIN LATERAL (
    SELECT (s.terms_price_id IS NOT NULL AND s.terms_price_id = s.price_id AND s.terms_amount IS NOT NULL AND s.terms_currency IS NOT NULL) AS use_terms,
           GREATEST(COALESCE(s.quantity, 1), 1)::numeric AS seats
) m_sel
CROSS JOIN LATERAL (
    SELECT CASE WHEN m_sel.use_terms THEN s.terms_currency ELSE pr.currency END AS currency,
           CASE WHEN m_sel.use_terms THEN s.terms_amount::numeric ELSE COALESCE(pr.amount, 0)::numeric * m_sel.seats END AS cycle_amount,
           CASE WHEN m_sel.use_terms THEN COALESCE(s.terms_cadence_months, 0)
                WHEN pr.provider_snapshot ? 'provider_billing_interval_months' THEN substring(pr.provider_snapshot->>'provider_billing_interval_months' FROM '^[0-9]{1,4}$')::integer
                ELSE COALESCE(pr.billing_interval_months, 0) END AS raw_months,
           CASE WHEN m_sel.use_terms THEN COALESCE(s.terms_cadence_hours, 0)
                WHEN pr.provider_snapshot ? 'provider_billing_interval_hours' THEN substring(pr.provider_snapshot->>'provider_billing_interval_hours' FROM '^[0-9]{1,9}$')::integer
                ELSE COALESCE(pr.billing_interval_hours, 0) END AS raw_hours
) terms
CROSS JOIN LATERAL (
    SELECT COALESCE(NULLIF(terms.raw_months, 0),
                    CASE terms.raw_hours WHEN 720 THEN 1 WHEN 2160 THEN 3 WHEN 4320 THEN 6 WHEN 8760 THEN 12 END) AS months,
           terms.raw_hours AS hours
) cy
CROSS JOIN LATERAL (
    SELECT CASE
               WHEN cy.months > 0 THEN make_interval(months => cy.months)
               WHEN cy.hours > 0 THEN make_interval(hours => cy.hours)
               WHEN ps.interval_months > 0 THEN make_interval(months => ps.interval_months)
               WHEN ps.interval_days > 0 THEN make_interval(days => ps.interval_days)
               ELSE interval '1 month'
           END AS cadence
) cad
CROSS JOIN LATERAL (
    SELECT least(round(
        CASE
            WHEN cy.months > 0 THEN terms.cycle_amount / cy.months
            WHEN cy.hours = 168 THEN terms.cycle_amount * 52 / 12
            WHEN cy.hours > 0 THEN terms.cycle_amount * 730.485 / cy.hours
            ELSE 0
        END
    ), 1000000000000000)::bigint AS monthly_mrr
) mrr
WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid
  AND s.deleted_at IS NULL
  AND s.status IN ('active', 'past_due')
  AND NOT s.cancel_at_period_end
  AND (s.terms_amount IS NOT NULL OR s.price_id IS NOT NULL)
  AND pm.status NOT IN ('requires_action', 'removed', 'replaced')
  AND pm.card_exp_month IS NOT NULL
  AND pm.card_exp_year IS NOT NULL
  AND exp.card_expires_at <= sqlc.arg(now)::timestamptz + interval '60 days'
  AND NOT (
      s.status = 'active'
      AND (
          (s.current_period_starts_at IS NOT NULL AND s.current_period_starts_at >= exp.card_expires_at)
          OR (COALESCE(s.current_period_ends_at, ps.next_billing_at) IS NOT NULL
              AND COALESCE(s.current_period_ends_at, ps.next_billing_at) >= exp.card_expires_at + cad.cadence)
      )
  )
  AND NOT EXISTS (
      SELECT 1
      FROM billing.payments pay
      WHERE pay.merchant_id = s.merchant_id
        AND pay.subscription_id = s.id
        AND pay.deleted_at IS NULL
        AND pay.amount > 0
        AND pay.reversal_kind IS NULL
        AND pay.occurred_at >= exp.card_expires_at
  )
  AND NOT EXISTS (
      SELECT 1
      FROM billing.payments pay
      WHERE pay.merchant_id = s.merchant_id
        AND pay.payment_method_id = pm.id
        AND pay.deleted_at IS NULL
        AND pay.amount > 0
        AND pay.reversal_kind IS NULL
        AND pay.occurred_at >= exp.card_expires_at
  )
  AND NOT EXISTS (
      SELECT 1
      FROM billing.payment_attempts pa
      WHERE pa.merchant_id = s.merchant_id
        AND pa.subscription_id = s.id
        AND pa.outcome = 'approved'
        AND pa.kind <> 'verify'
        AND pa.attempted_at >= exp.card_expires_at
  )
  AND NOT EXISTS (
      SELECT 1
      FROM billing.payment_attempts pa
      WHERE pa.merchant_id = s.merchant_id
        AND pa.payment_method_id = pm.id
        AND pa.outcome = 'approved'
        AND pa.kind <> 'verify'
        AND pa.attempted_at >= exp.card_expires_at
  )
  AND (ps.last_billed_at IS NULL OR ps.last_billed_at < exp.card_expires_at)
  AND (
      sqlc.narg(expiry_window)::text IS NULL
      OR (sqlc.narg(expiry_window)::text = 'expiring_soon' AND w.expiry_window IN ('this_month', 'next_60_days'))
      OR w.expiry_window = sqlc.narg(expiry_window)::text
  )
  AND (
      sqlc.narg(after_exp_year)::smallint IS NULL
      OR (pm.card_exp_year, pm.card_exp_month, s.id) > (
          sqlc.narg(after_exp_year)::smallint,
          sqlc.narg(after_exp_month)::smallint,
          sqlc.narg(after_id)::uuid
      )
  )
ORDER BY pm.card_exp_year ASC, pm.card_exp_month ASC, s.id ASC
LIMIT sqlc.arg(row_limit)::int;
