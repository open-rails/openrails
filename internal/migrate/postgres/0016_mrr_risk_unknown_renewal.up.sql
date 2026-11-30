-- A subscription whose charge for its current engine renewal is unknown is at
-- risk as unverified, since the period end it was due at. Like card_expiring and
-- delinquent, it is read from state, with no case or episodes.

CREATE OR REPLACE FUNCTION billing.mrr_risk_now(p_merchant uuid, p_at timestamptz)
RETURNS TABLE(merchant_id uuid, subscription_id uuid, customer_id uuid, currency text, mrr bigint, reasons text[], since timestamptz)
LANGUAGE sql STABLE AS $$
SELECT m.merchant_id, m.subscription_id, m.customer_id, m.currency, m.mrr, r.reasons,
       COALESCE(least(CASE WHEN c.expiring THEN s.current_period_starts_at END, d.entered_at, CASE WHEN u.unknown THEN s.current_period_ends_at END), m.risk_changed_at, s.started_at, s.first_seen_at)
  FROM billing.subscription_mrr m
  JOIN billing.subscriptions s ON s.merchant_id = m.merchant_id AND s.id = m.subscription_id
  LEFT JOIN billing.money_settings ms ON ms.merchant_id = s.merchant_id AND ms.customer_id = s.customer_id AND ms.currency = m.currency
   AND s.collection_policy = 'engine' AND s.payment_method_id IS NULL AND s.rail IN ('nmi', 'stripe')
  LEFT JOIN billing.payment_methods pm ON pm.merchant_id = s.merchant_id
   AND pm.id = CASE WHEN s.collection_policy IN ('engine', 'nmi_schedule') THEN COALESCE(s.payment_method_id, ms.default_payment_method_id) END
  LEFT JOIN billing.customer_delinquency d ON d.merchant_id = m.merchant_id AND d.customer_id = m.customer_id AND d.currency = m.currency
   AND d.state = 'delinquent'
 LEFT JOIN LATERAL (SELECT true AS unknown FROM billing.provider_intents i
                     WHERE s.collection_policy = 'engine' AND i.merchant_id = m.merchant_id AND i.subscription_id = m.subscription_id
                       AND i.intent_type = 'subscription_collection' AND i.status = 'unknown_needs_verify'
                       AND (i.payload ->> 'previous_period_end')::timestamptz = s.current_period_ends_at
                     LIMIT 1) u ON true
 CROSS JOIN LATERAL (SELECT (make_date(pm.card_exp_year, pm.card_exp_month, 1) + interval '1 month') AT TIME ZONE 'UTC' <= s.current_period_ends_at
                            AND NOT (s.status = 'unverified' AND s.collection_policy IN ('nmi_schedule', 'provider')) AS expiring) c
 CROSS JOIN LATERAL (SELECT m.risk || CASE WHEN c.expiring THEN '{card_expiring}'::text[] ELSE '{}'::text[] END
                            || CASE WHEN d.customer_id IS NOT NULL THEN '{delinquent}'::text[] ELSE '{}'::text[] END
                            || CASE WHEN u.unknown AND NOT ('unverified' = ANY(m.risk)) THEN '{unverified}'::text[] ELSE '{}'::text[] END AS reasons) r
 WHERE m.merchant_id = p_merchant AND m.mrr > 0 AND (m.ends_at IS NULL OR m.ends_at > p_at) AND s.deleted_at IS NULL
   AND r.reasons <> '{}'
$$;
COMMENT ON FUNCTION billing.mrr_risk_now(p_merchant uuid, p_at timestamptz) IS 'The merchant''s subscriptions whose MRR is at risk at p_at, from state: status reasons (subscription_mrr.risk), card_expiring (the card expires by the renewal its period end dates; an unverified provider-run subscription''s period end is its source''s claim and dates none), delinquent and unverified for its current engine renewal whose charge is unknown; since is when the state reasons began (the delinquency''s entered_at, the current period''s start for the card, the period end its unknown renewal was due at), else when the status reasons last changed.';
