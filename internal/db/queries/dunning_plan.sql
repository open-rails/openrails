-- name: ListRecoverableDunning :many
-- Live past_due subscriptions whose latest renewal decline is not
-- non_recoverable, returning the open renewal invoice, latest decline, last
-- settled payment, earliest missed renewal attempt, cadence, and monthly MRR
-- so Go applies shared collection, NMI cutoff, and aging rules consistently.
SELECT s.id,
       s.collection_policy,
       s.dunning_state,
       s.current_period_starts_at,
       s.current_period_ends_at,
       s.updated_at,
       open_inv.overdue_since,
       open_inv.opened_at,
       COALESCE(open_inv.waiting_method, false)::boolean AS waiting_method,
       COALESCE(open_inv.resumed_unattempted, false)::boolean AS resumed_unattempted,
       current_inv.dunning_wait,
       current_inv.next_collection_attempt_at,
       current_inv.period_ends_at,
       last_decline.action AS last_decline_action,
       last_pay.occurred_at AS last_paid_at,
       earliest_missed.due_at AS earliest_missed_at,
       COALESCE(cy.months, 0)::int AS cadence_months,
       COALESCE(cy.hours, 0)::int AS cadence_hours,
       terms.currency,
       mrr.monthly_mrr
FROM billing.subscriptions s
LEFT JOIN billing.prices pr ON pr.merchant_id = s.merchant_id AND pr.id = s.price_id
LEFT JOIN LATERAL (
    SELECT min(COALESCE(i.due_at, i.period_starts_at))::timestamptz AS overdue_since,
           min(i.created_at)::timestamptz AS opened_at,
           bool_or(i.dunning_wait = 'payment_method') AS waiting_method,
           bool_or(i.dunning_resumed_at IS NOT NULL AND i.dunning_declines + i.dunning_transient_declines = 0) AS resumed_unattempted
    FROM billing.invoices i
    WHERE i.merchant_id = s.merchant_id
      AND i.subscription_id = s.id
      AND i.origin = 'subscription'
      AND i.subscription_bill_kind = 'renewal'
      AND i.status = 'open'
) open_inv ON true
LEFT JOIN LATERAL (
    SELECT i.dunning_wait,
           i.next_collection_attempt_at,
           i.period_ends_at
    FROM billing.invoices i
    WHERE i.merchant_id = s.merchant_id
      AND i.subscription_id = s.id
      AND i.origin = 'subscription'
      AND i.subscription_bill_kind = 'renewal'
      AND i.collection_owner = s.collection_policy
      AND i.period_starts_at = s.current_period_ends_at
      AND i.status = 'open'
    ORDER BY i.created_at, i.id
    LIMIT 1
) current_inv ON true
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
LEFT JOIN LATERAL (
    SELECT max(pay.occurred_at)::timestamptz AS occurred_at
    FROM billing.payments pay
    WHERE pay.merchant_id = s.merchant_id
      AND pay.subscription_id = s.id
      AND pay.deleted_at IS NULL
      AND pay.amount > 0
      AND pay.reversal_kind IS NULL
) last_pay ON true
LEFT JOIN LATERAL (
    SELECT min(COALESCE(pa.renewal_due_at, pa.attempted_at))::timestamptz AS due_at
    FROM billing.payment_attempts pa
    WHERE pa.merchant_id = s.merchant_id
      AND pa.subscription_id = s.id
      AND pa.outcome <> 'approved'
      AND pa.kind NOT IN ('initial', 'verify')
      AND (last_pay.occurred_at IS NULL OR pa.attempted_at > last_pay.occurred_at)
) earliest_missed ON true
CROSS JOIN LATERAL (
    SELECT (s.terms_price_id IS NOT NULL AND s.terms_price_id = s.price_id AND s.terms_amount IS NOT NULL AND s.terms_currency IS NOT NULL) AS use_terms,
           GREATEST(COALESCE(s.quantity, 1), 1)::numeric AS seats
) m_sel
CROSS JOIN LATERAL (
    SELECT CASE WHEN m_sel.use_terms THEN s.terms_currency ELSE pr.currency END AS currency,
           CASE WHEN m_sel.use_terms THEN round(s.terms_amount::numeric / m_sel.seats) ELSE COALESCE(pr.amount, 0)::numeric END AS per_seat,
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
               WHEN pr.kind IS DISTINCT FROM 'fixed' THEN 0::numeric
               WHEN cy.months > 0 THEN round(terms.per_seat / cy.months)
               WHEN cy.hours = 168 THEN round(terms.per_seat * 52 / 12)
               WHEN cy.hours > 0 THEN round(terms.per_seat * 730.485 / cy.hours)
               ELSE 0::numeric
           END AS unit_mrr
) unit
CROSS JOIN LATERAL (
    SELECT least(least(unit.unit_mrr, 1000000000000000) * m_sel.seats, 1000000000000000)::bigint AS monthly_mrr
) mrr
WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid
  AND s.deleted_at IS NULL
  AND s.status = 'past_due'
  AND COALESCE(last_decline.action, '') <> 'non_recoverable'
ORDER BY s.id;

-- name: SummarizeNonRecoverableChurn30d :many
-- Distinct recurring subscriptions with a non_recoverable renewal decline
-- (stolen_card, fraudulent, stop_recurring) in [since, now] that ended in
-- [since, now] or remain past_due, grouped by currency. Excludes initial
-- signup declines and subscriptions ended before since whose stale provider
-- schedules keep attempting monthly.
WITH latest_nr AS (
    SELECT DISTINCT ON (pa.subscription_id)
           pa.subscription_id,
           pa.amount AS attempt_amount,
           pa.currency AS attempt_currency
    FROM billing.payment_attempts pa
    WHERE pa.merchant_id = sqlc.arg(merchant_id)::uuid
      AND pa.action = 'non_recoverable'
      AND pa.kind NOT IN ('initial', 'verify')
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
           CASE WHEN m_sel.use_terms THEN round(s.terms_amount::numeric / m_sel.seats) ELSE COALESCE(pr.amount, 0)::numeric END AS per_seat,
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
               WHEN pr.kind IS DISTINCT FROM 'fixed' THEN 0::numeric
               WHEN cy.months > 0 THEN round(terms.per_seat / cy.months)
               WHEN cy.hours = 168 THEN round(terms.per_seat * 52 / 12)
               WHEN cy.hours > 0 THEN round(terms.per_seat * 730.485 / cy.hours)
               ELSE 0::numeric
           END AS unit_mrr
) unit
CROSS JOIN LATERAL (
    SELECT least(least(unit.unit_mrr, 1000000000000000) * m_sel.seats, 1000000000000000)::bigint AS monthly_mrr
) mrr
WHERE s.deleted_at IS NULL
  AND (
      s.status = 'past_due'
      OR (
          s.status = 'ended'
          AND s.ended_at >= sqlc.arg(since)::timestamptz
          AND s.ended_at <= sqlc.arg(now)::timestamptz
      )
  )
  AND (
      s.started_at IS NOT NULL
      OR s.current_period_starts_at IS NOT NULL
      OR EXISTS (
          SELECT 1
          FROM billing.payments pay
          WHERE pay.merchant_id = s.merchant_id
            AND pay.subscription_id = s.id
            AND pay.deleted_at IS NULL
            AND pay.amount > 0
            AND pay.reversal_kind IS NULL
      )
  )
GROUP BY 1
ORDER BY 1 NULLS LAST;

-- name: ListResumedAutoRetryBacklog :many
-- A merchant's auto-retrying resumed cases still waiting for their first
-- attempt, in the order its daily budget takes them. Excludes cases waiting on
-- a new payment method or classified non_recoverable; Go applies the shared
-- NMI 72h cutoff rule (collection.WithinNMIDunningCutoff) so the schedule
-- matches ListRecoverableDunning's auto-retrying resumed backlog.
SELECT sub.id,
       sub.customer_id,
       sub.status,
       sub.collection_policy,
       sub.current_period_starts_at,
       i.dunning_wait,
       i.next_collection_attempt_at,
       i.period_ends_at
FROM billing.subscriptions sub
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
  AND COALESCE(sub.dunning_state, '') <> 'awaiting_method'
  AND COALESCE(i.dunning_wait, '') <> 'payment_method'
  AND COALESCE(last_decline.action, '') NOT IN ('fix_payment_method', 'non_recoverable')
ORDER BY NOT COALESCE((SELECT pm.account_updater_checked_at >= sub.current_period_ends_at FROM billing.payment_methods pm
                        WHERE pm.merchant_id = sub.merchant_id
                          AND pm.id = COALESCE(sub.payment_method_id, cu.default_payment_method_id)), false),
         sub.current_period_starts_at DESC NULLS LAST, sub.id
LIMIT sqlc.arg(row_limit)::int;
