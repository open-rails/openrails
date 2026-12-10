-- Backfill missing approved billing.payment_attempts rows for settled card
-- charges within attempt retention, repair historical import_payment invoice
-- origin and timestamps, and clear erroneous service_ended_at truncation on
-- still-billing ended|legacy_unknown renewal lines.

-- 1a. Link payment_id (and invoice_id when absent) on existing approved
-- payment_attempts rows that match a settled card payment by gateway tx id.
UPDATE billing.payment_attempts a
SET payment_id = p.id,
    invoice_id = COALESCE(a.invoice_id, p.invoice_id)
FROM billing.payments p
WHERE a.merchant_id = p.merchant_id
  AND a.psp_id = p.psp_id
  AND a.transaction_id = p.transaction_id
  AND a.outcome = 'approved'
  AND a.payment_id IS NULL
  AND p.deleted_at IS NULL
  AND p.amount > 0
  AND p.reversal_kind IS NULL
  AND p.rail IN ('nmi', 'stripe', 'ccbill')
  AND p.psp_id IS NOT NULL
  AND p.transaction_id <> '';

-- 1b. Backfill missing approved payment_attempts rows for settled card charges
-- within attempt retention (761 days).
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
    outcome,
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
    invoice_id,
    step,
    renewal_due_at
)
SELECT p.merchant_id,
       p.customer_id,
       p.psp_id,
       p.rail,
       CASE
           WHEN p.subscription_id IS NOT NULL AND i.subscription_bill_kind = 'renewal' THEN 'rebill'
           ELSE 'initial'
       END AS kind,
       CASE
           WHEN p.subscription_id IS NOT NULL THEN COALESCE(s.collection_policy, CASE WHEN p.rail = 'nmi' THEN 'nmi_schedule' ELSE 'provider' END)
           ELSE 'none'
       END AS owner,
       CASE
           WHEN p.subscription_id IS NOT NULL AND i.subscription_bill_kind = 'renewal' THEN 'saved'
           ELSE 'new'
       END AS card_entry,
       CASE
           WHEN p.subscription_id IS NOT NULL AND s.collection_policy = 'engine' THEN 'openrails'
           ELSE 'provider_schedule'
       END AS source,
       'pull' AS observed_via,
       'approved' AS outcome,
       NULLIF(p.transaction_id, '') AS transaction_id,
       NULLIF(lower(btrim(p.card_brand)), '') AS card_brand,
       CASE WHEN p.card_last4 ~ '^[0-9]{4}$' THEN p.card_last4 END AS card_last4,
       CASE
           WHEN p.token_type IN ('network_token', 'pan_via_proxy', 'psp_token') THEN p.token_type
           WHEN p.subscription_id IS NOT NULL AND i.subscription_bill_kind = 'renewal' AND COALESCE(s.collection_policy, '') = 'nmi_schedule' THEN 'psp_token'
       END AS token_type,
       p.amount,
       upper(p.currency) AS currency,
       p.occurred_at AS attempted_at,
       p.subscription_id,
       p.payment_method_id,
       p.id AS payment_id,
       p.invoice_id,
       '' AS step,
       CASE
           WHEN p.subscription_id IS NOT NULL AND i.subscription_bill_kind = 'renewal' THEN COALESCE(i.period_starts_at, p.occurred_at)
       END AS renewal_due_at
FROM billing.payments p
LEFT JOIN billing.invoices i
  ON i.merchant_id = p.merchant_id
 AND i.id = p.invoice_id
LEFT JOIN billing.subscriptions s
  ON s.merchant_id = p.merchant_id
 AND s.id = p.subscription_id
WHERE p.deleted_at IS NULL
  AND p.amount > 0
  AND p.reversal_kind IS NULL
  AND p.rail IN ('nmi', 'stripe', 'ccbill')
  AND p.psp_id IS NOT NULL
  AND p.occurred_at >= now() - interval '761 days'
  AND NOT EXISTS (
      SELECT 1
      FROM billing.payment_attempts a
      WHERE a.merchant_id = p.merchant_id
        AND (
            a.payment_id = p.id
            OR (a.psp_id = p.psp_id AND a.transaction_id = p.transaction_id AND p.transaction_id <> '')
        )
  )
ON CONFLICT DO NOTHING;

-- 2. Repair historical import_payment invoices: mark provider-collected
-- purchases as origin='checkout' (Purchase, not merchant-created) and restore
-- created_at / finalized_at / completed_at to the payment's occurred_at.
ALTER TABLE billing.invoices DISABLE TRIGGER guard_finalized_invoice_facts;

UPDATE billing.invoices i
SET origin = 'checkout',
    created_at = p.occurred_at,
    finalized_at = p.occurred_at,
    completed_at = CASE WHEN i.completed_at IS NOT NULL THEN p.occurred_at ELSE NULL END
FROM billing.payments p
WHERE i.merchant_id = p.merchant_id
  AND i.payment_id = p.id
  AND p.deleted_at IS NULL
  AND i.source_kind = 'import_payment'
  AND i.collection_owner = 'provider'
  AND (
      i.origin IS DISTINCT FROM 'checkout'
      OR i.created_at IS DISTINCT FROM p.occurred_at
      OR i.finalized_at IS DISTINCT FROM p.occurred_at
      OR (i.completed_at IS NOT NULL AND i.completed_at IS DISTINCT FROM p.occurred_at)
  );

ALTER TABLE billing.invoices ENABLE TRIGGER guard_finalized_invoice_facts;

-- 3. Clear erroneous service_ended_at = service_starts_at truncation on
-- still-billing ended|legacy_unknown subscription renewals whose service
-- started after the legacy ended_at timestamp.
ALTER TABLE billing.invoice_lines DISABLE TRIGGER guard_invoice_line_service;

UPDATE billing.invoice_lines l
SET service_ended_at = NULL
FROM billing.invoices i
JOIN billing.subscriptions s
  ON s.merchant_id = i.merchant_id
 AND s.id = i.subscription_id
WHERE l.merchant_id = i.merchant_id
  AND l.invoice_id = i.id
  AND s.status = 'ended'
  AND s.sub_status = 'legacy_unknown'
  AND s.ended_at IS NOT NULL
  AND l.service_starts_at IS NOT NULL
  AND l.service_ended_at = l.service_starts_at
  AND l.service_ends_at > l.service_starts_at
  AND l.service_starts_at > s.ended_at;

ALTER TABLE billing.invoice_lines ENABLE TRIGGER guard_invoice_line_service;
