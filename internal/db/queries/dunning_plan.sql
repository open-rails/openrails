-- name: SummarizeRecoverableDunning :many
-- Live past_due subscriptions whose latest renewal decline is not
-- non_recoverable, grouped by recoverability action (retry vs
-- fix_payment_method), resumed-backlog state, aging bucket, and currency.
WITH past_due AS (
    SELECT s.id,
           CASE
               WHEN COALESCE(s.sub_status, '') = 'awaiting_method'
                 OR COALESCE(open_inv.waiting_method, false)
                 OR COALESCE(last_decline.action, '') = 'fix_payment_method'
               THEN 'fix_payment_method'
               ELSE 'retry'
           END AS category,
           (
               COALESCE(s.sub_status, '') <> 'awaiting_method'
               AND NOT COALESCE(open_inv.waiting_method, false)
               AND COALESCE(last_decline.action, '') <> 'fix_payment_method'
               AND (COALESCE(s.sub_status, '') = 'resumed_backlog' OR COALESCE(open_inv.resumed_unattempted, false))
           ) AS is_resumed_backlog,
           CASE
               WHEN aging.overdue_seconds < 4 * 86400 THEN '0_3d'
               WHEN aging.overdue_seconds < 8 * 86400 THEN '4_7d'
               WHEN aging.overdue_seconds < 15 * 86400 THEN '8_14d'
               ELSE '15d_plus'
           END AS age_bucket,
           terms.currency,
           mrr.monthly_mrr
    FROM billing.subscriptions s
    LEFT JOIN billing.prices pr ON pr.merchant_id = s.merchant_id AND pr.id = s.price_id
    LEFT JOIN LATERAL (
        SELECT min(COALESCE(i.due_at, i.period_starts_at)) AS overdue_since,
               min(i.created_at) AS opened_at,
               bool_or(i.dunning_wait = 'payment_method') AS waiting_method,
               bool_or(i.dunning_resumed_at IS NOT NULL AND i.dunning_declines + i.dunning_transient_declines = 0) AS resumed_unattempted
        FROM billing.invoices i
        WHERE i.merchant_id = s.merchant_id
          AND i.subscription_id = s.id
          AND i.origin = 'subscription'
          AND i.subscription_bill_kind = 'renewal'
          AND i.status = 'open'
    ) open_inv ON true
    CROSS JOIN LATERAL (
        SELECT GREATEST(
            EXTRACT(EPOCH FROM (
                sqlc.arg(now)::timestamptz - COALESCE(open_inv.overdue_since, s.current_period_ends_at, open_inv.opened_at, s.updated_at)
            )),
            0
        ) AS overdue_seconds
    ) aging
    LEFT JOIN LATERAL (
        SELECT pa.action
        FROM billing.payment_attempts pa
        WHERE pa.merchant_id = s.merchant_id
          AND pa.subscription_id = s.id
          AND pa.renewal_due_at = s.current_period_ends_at
          AND pa.outcome <> 'approved'
          AND pa.action IS NOT NULL
        ORDER BY pa.attempted_at DESC, pa.id DESC
        LIMIT 1
    ) last_decline ON true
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
      AND s.status = 'past_due'
      AND COALESCE(last_decline.action, '') <> 'non_recoverable'
)
SELECT category::text AS category,
       is_resumed_backlog::boolean AS is_resumed_backlog,
       age_bucket::text AS age_bucket,
       currency,
       count(*)::int AS subscription_count,
       COALESCE(sum(monthly_mrr), 0)::bigint AS monthly_mrr
FROM past_due
GROUP BY category, is_resumed_backlog, age_bucket, currency
ORDER BY category, is_resumed_backlog, age_bucket, currency NULLS LAST;

-- name: SummarizeNonRecoverableChurn30d :many
-- Distinct subscriptions with a non_recoverable decline (stolen_card,
-- fraudulent, stop_recurring) in [since, now] that did not return to active,
-- grouped by currency.
WITH latest_nr AS (
    SELECT DISTINCT ON (pa.subscription_id)
           pa.subscription_id,
           pa.amount AS attempt_amount,
           pa.currency AS attempt_currency
    FROM billing.payment_attempts pa
    WHERE pa.merchant_id = sqlc.arg(merchant_id)::uuid
      AND pa.action = 'non_recoverable'
      AND pa.subscription_id IS NOT NULL
      AND pa.attempted_at >= sqlc.arg(since)::timestamptz
      AND pa.attempted_at <= sqlc.arg(now)::timestamptz
    ORDER BY pa.subscription_id, pa.attempted_at DESC, pa.id DESC
)
SELECT CASE WHEN terms.currency IS NOT NULL THEN terms.currency ELSE nr.attempt_currency END AS currency,
       count(*)::int AS subscription_count,
       COALESCE(sum(
           CASE
               WHEN terms.currency IS NOT NULL THEN mrr.monthly_mrr
               WHEN nr.attempt_currency IS NOT NULL THEN nr.attempt_amount
               ELSE 0
           END
       ), 0)::bigint AS monthly_mrr
FROM latest_nr nr
JOIN billing.subscriptions s ON s.merchant_id = sqlc.arg(merchant_id)::uuid AND s.id = nr.subscription_id
LEFT JOIN billing.prices pr ON pr.merchant_id = s.merchant_id AND pr.id = s.price_id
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
    SELECT least(round(
        CASE
            WHEN cy.months > 0 THEN terms.cycle_amount / cy.months
            WHEN cy.hours = 168 THEN terms.cycle_amount * 52 / 12
            WHEN cy.hours > 0 THEN terms.cycle_amount * 730.485 / cy.hours
            ELSE 0
        END
    ), 1000000000000000)::bigint AS monthly_mrr
) mrr
WHERE s.deleted_at IS NULL
  AND s.status IN ('ended', 'past_due')
GROUP BY 1
ORDER BY 1 NULLS LAST;

-- name: ListResumedAutoRetryBacklog :many
-- A merchant's auto-retrying resumed cases still waiting for their first
-- attempt, in the order its daily budget takes them. Excludes cases waiting on
-- a new payment method or classified non_recoverable so the collection plan
-- matches SummarizeRecoverableDunning's auto-retrying resumed backlog.
SELECT sub.* FROM billing.subscriptions sub
JOIN billing.invoices i ON i.merchant_id = sub.merchant_id AND i.subscription_id = sub.id AND i.origin = 'subscription'
  AND i.subscription_bill_kind = 'renewal' AND i.collection_owner = 'nmi_schedule'
  AND i.period_starts_at = sub.current_period_ends_at AND i.status = 'open' AND i.dunning_resumed_at IS NOT NULL
LEFT JOIN billing.customers cu ON cu.merchant_id = sub.merchant_id AND cu.id = sub.customer_id AND sub.payment_method_id IS NULL AND sub.price_id IS NOT NULL AND sub.card_subscription
LEFT JOIN LATERAL (
    SELECT pa.action
    FROM billing.payment_attempts pa
    WHERE pa.merchant_id = sub.merchant_id
      AND pa.subscription_id = sub.id
      AND pa.renewal_due_at = sub.current_period_ends_at
      AND pa.outcome <> 'approved'
      AND pa.action IS NOT NULL
    ORDER BY pa.attempted_at DESC, pa.id DESC
    LIMIT 1
) last_decline ON true
WHERE sub.merchant_id = sqlc.arg(merchant_id)::uuid AND sub.deleted_at IS NULL
  AND sub.status = 'past_due' AND i.dunning_declines + i.dunning_transient_declines = 0
  AND COALESCE(sub.sub_status, '') <> 'awaiting_method'
  AND COALESCE(i.dunning_wait, '') <> 'payment_method'
  AND COALESCE(last_decline.action, '') NOT IN ('fix_payment_method', 'non_recoverable')
ORDER BY NOT COALESCE((SELECT pm.account_updater_checked_at >= sub.current_period_ends_at FROM billing.payment_methods pm
                        WHERE pm.merchant_id = sub.merchant_id
                          AND pm.id = COALESCE(sub.payment_method_id, cu.default_payment_method_id)), false),
         sub.current_period_starts_at DESC NULLS LAST, sub.id
LIMIT sqlc.arg(row_limit)::int;
