-- Per-price subscriber counts and monthly-normalized MRR rollups.

-- name: SummarizePriceSubscribers :many
-- Active and past-due distinct customer counts and monthly-normalized recurring
-- revenue for the requested prices, archived prices included, excluding test
-- PSPs once the merchant has a live PSP.
SELECT s.price_id::uuid AS price_id,
       count(DISTINCT s.customer_id) FILTER (WHERE s.status = 'active')::bigint AS active_subscribers,
       count(DISTINCT s.customer_id) FILTER (WHERE s.status = 'past_due')::bigint AS past_due_subscribers,
       COALESCE(sum(mrr.monthly_mrr), 0)::bigint AS mrr
FROM billing.subscriptions s
JOIN billing.prices pr ON pr.merchant_id = s.merchant_id AND pr.id = s.price_id
CROSS JOIN LATERAL (
    SELECT (s.terms_price_id IS NOT NULL AND s.terms_price_id = s.price_id AND s.terms_amount IS NOT NULL AND s.terms_currency = pr.currency) AS use_terms,
           GREATEST(COALESCE(s.quantity, 1), 1)::numeric AS seats
) m_sel
CROSS JOIN LATERAL (
    SELECT CASE WHEN m_sel.use_terms THEN round(s.terms_amount::numeric / m_sel.seats) ELSE COALESCE(pr.amount, 0)::numeric END AS per_seat,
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
               WHEN pr.kind <> 'fixed' THEN 0::numeric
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
  AND s.price_id = ANY(sqlc.arg(price_ids)::uuid[])
  AND s.deleted_at IS NULL
  AND s.status IN ('active', 'past_due')
  AND NOT EXISTS (
      SELECT 1 FROM billing.psps lm_t
      WHERE lm_t.merchant_id = s.merchant_id AND lm_t.id = s.psp_id AND NOT lm_t.live
        AND EXISTS (SELECT 1 FROM billing.psps lm_l WHERE lm_l.merchant_id = lm_t.merchant_id AND lm_l.live)
  )
GROUP BY s.price_id;
