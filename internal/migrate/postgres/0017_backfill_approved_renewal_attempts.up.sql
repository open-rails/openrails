-- Backfill approved renewal payment_attempts rows for settled historical
-- renewal payments recorded prior to #2074, so expected_rebill_rate and
-- expected_renewal_revenue compute the true renewal success rate on upgraded
-- databases instead of counting only declined attempts.

INSERT INTO billing.payment_attempts (
    merchant_id,
    customer_id,
    psp_id,
    rail,
    kind,
    owner,
    card_entry,
    source,
    observed_via,
    transaction_id,
    card_brand,
    card_last4,
    token_type,
    amount,
    currency,
    attempted_at,
    subscription_id,
    payment_method_id,
    payment_id,
    step,
    renewal_due_at,
    invoice_id,
    outcome
)
SELECT DISTINCT ON (p.merchant_id, i.id)
    p.merchant_id,
    p.customer_id,
    p.psp_id,
    p.rail,
    CASE WHEN prior_decline.renewal_due_at IS NOT NULL THEN 'dunning_retry' ELSE 'rebill' END,
    s.collection_policy,
    'saved',
    CASE WHEN s.collection_policy = 'engine' THEN 'openrails' ELSE 'provider_schedule' END,
    'pull',
    NULLIF(p.transaction_id, ''),
    NULLIF(p.card_brand, ''),
    CASE WHEN p.card_last4 ~ '^[0-9]{4}$' THEN p.card_last4 ELSE NULL END,
    CASE
        WHEN p.token_type IN ('network_token', 'pan_via_proxy', 'psp_token') THEN p.token_type
        WHEN s.collection_policy = 'nmi_schedule' THEN 'psp_token'
        ELSE NULL
    END,
    p.amount,
    p.currency,
    p.occurred_at,
    s.id,
    p.payment_method_id,
    p.id,
    '',
    COALESCE(prior_decline.renewal_due_at, i.period_starts_at, i.due_at, p.occurred_at),
    i.id,
    'approved'
FROM billing.payments p
JOIN billing.invoices i
    ON i.merchant_id = p.merchant_id
   AND i.id = p.invoice_id
JOIN billing.subscriptions s
    ON s.merchant_id = p.merchant_id
   AND s.id = COALESCE(i.subscription_id, p.subscription_id)
LEFT JOIN billing.prices pr
    ON pr.merchant_id = s.merchant_id
   AND pr.id = s.price_id
LEFT JOIN LATERAL (
    SELECT a.renewal_due_at
    FROM billing.payment_attempts a
    WHERE i.source_kind = 'provider_pre_schedule'
      AND a.merchant_id = p.merchant_id
      AND a.subscription_id = s.id
      AND a.renewal_due_at IS NOT NULL
      AND a.outcome <> 'approved'
      AND a.attempted_at <= p.occurred_at
      AND a.renewal_due_at >= p.occurred_at - LEAST(
          interval '14 days',
          (CASE
              WHEN COALESCE(pr.billing_interval_months, 0) > 0 THEN make_interval(months => pr.billing_interval_months)
              WHEN COALESCE(pr.billing_interval_hours, 0) > 0 THEN make_interval(hours => pr.billing_interval_hours)
              WHEN COALESCE(s.terms_cadence_months, 0) > 0 THEN make_interval(months => s.terms_cadence_months)
              WHEN COALESCE(s.terms_cadence_hours, 0) > 0 THEN make_interval(hours => s.terms_cadence_hours)
              ELSE interval '30 days'
          END) / 2
      )
      AND a.renewal_due_at <= p.occurred_at + interval '1 day'
      AND NOT EXISTS (
          SELECT 1
          FROM billing.payment_attempts ok
          WHERE ok.merchant_id = a.merchant_id
            AND ok.subscription_id = a.subscription_id
            AND ok.renewal_due_at = a.renewal_due_at
            AND ok.outcome = 'approved'
      )
    ORDER BY a.renewal_due_at DESC
    LIMIT 1
) prior_decline ON true
WHERE p.deleted_at IS NULL
  AND p.reversal_kind IS NULL
  AND p.amount >= 0
  AND p.channel = 'rail'
  AND p.psp_id IS NOT NULL
  AND p.rail IS NOT NULL
  AND i.subscription_bill_kind = 'renewal'
  AND p.occurred_at >= now() - interval '761 days'
  AND NOT EXISTS (
      SELECT 1
      FROM billing.payment_attempts existing
      WHERE existing.merchant_id = p.merchant_id
        AND (
            existing.payment_id = p.id
            OR (NULLIF(p.transaction_id, '') IS NOT NULL AND existing.psp_id = p.psp_id AND existing.transaction_id = p.transaction_id)
            OR (existing.invoice_id = i.id AND existing.outcome = 'approved' AND existing.renewal_due_at IS NOT NULL)
        )
  )
ORDER BY p.merchant_id, i.id, p.occurred_at, p.id
ON CONFLICT DO NOTHING;
