-- Merchant lifecycle: per-table count/purge queries for merchant export and
-- gated delete, one static query per merchant-owned table.

-- name: CountMerchantRowsMandates :one
SELECT count(*) FROM billing.mandates WHERE merchant_id = $1;

-- name: PurgeMerchantRowsMandates :exec
DELETE FROM billing.mandates WHERE merchant_id = $1;

-- name: CountMerchantRowsRetiredCredentials :one
SELECT count(*) FROM billing.retired_credentials WHERE merchant_id = $1;

-- name: PurgeMerchantRowsRetiredCredentials :exec
DELETE FROM billing.retired_credentials WHERE merchant_id = $1;

-- name: CountMerchantRowsPaymentMethods :one
SELECT count(*) FROM billing.payment_methods WHERE merchant_id = $1;

-- name: PurgeMerchantRowsPaymentMethods :exec
DELETE FROM billing.payment_methods WHERE merchant_id = $1;

-- name: CountMerchantRowsCheckoutSessions :one
SELECT count(*) FROM billing.checkout_sessions WHERE merchant_id = $1;

-- name: LockMerchantCheckoutSessionsForPurge :exec
-- Hold parent locks while counting the deleted lines and removing their sessions.
SELECT id FROM billing.checkout_sessions WHERE merchant_id = $1 ORDER BY id FOR UPDATE;

-- name: CountMerchantRowsCheckoutSessionTaxLines :one
-- The inventory counts only tax lines whose checkout will be deleted.
SELECT count(*) FROM billing.checkout_session_tax_lines l
JOIN billing.checkout_sessions s ON s.merchant_id = l.merchant_id AND s.id = l.checkout_session_id
WHERE s.merchant_id = $1 AND s.invoice_id IS NULL AND s.payment_id IS NULL
  AND NOT EXISTS (
      SELECT 1 FROM billing.invoices i WHERE i.merchant_id = s.merchant_id AND i.checkout_session_id = s.id
  )
  AND NOT EXISTS (
      SELECT 1 FROM billing.discount_redemptions dr WHERE dr.merchant_id = s.merchant_id AND dr.checkout_session_id = s.id
  );

-- name: PurgeMerchantRowsCheckoutSessionTaxLines :execrows
DELETE FROM billing.checkout_session_tax_lines l USING billing.checkout_sessions s
WHERE l.merchant_id = s.merchant_id AND l.checkout_session_id = s.id
  AND s.merchant_id = $1 AND s.invoice_id IS NULL AND s.payment_id IS NULL
  AND NOT EXISTS (
      SELECT 1 FROM billing.invoices i WHERE i.merchant_id = s.merchant_id AND i.checkout_session_id = s.id
  )
  AND NOT EXISTS (
      SELECT 1 FROM billing.discount_redemptions dr WHERE dr.merchant_id = s.merchant_id AND dr.checkout_session_id = s.id
  );

-- name: CountMerchantRowsCheckoutSessionLines :one
-- The inventory counts only lines whose checkout will be deleted.
SELECT count(*) FROM billing.checkout_session_lines l
JOIN billing.checkout_sessions s ON s.merchant_id = l.merchant_id AND s.id = l.checkout_session_id
WHERE s.merchant_id = $1 AND s.invoice_id IS NULL AND s.payment_id IS NULL
  AND NOT EXISTS (
      SELECT 1 FROM billing.invoices i WHERE i.merchant_id = s.merchant_id AND i.checkout_session_id = s.id
  )
  AND NOT EXISTS (
      SELECT 1 FROM billing.discount_redemptions dr WHERE dr.merchant_id = s.merchant_id AND dr.checkout_session_id = s.id
  );

-- name: PurgeMerchantRowsCheckoutSessionLines :execrows
DELETE FROM billing.checkout_session_lines l USING billing.checkout_sessions s
WHERE l.merchant_id = s.merchant_id AND l.checkout_session_id = s.id
  AND s.merchant_id = $1 AND s.invoice_id IS NULL AND s.payment_id IS NULL
  AND NOT EXISTS (
      SELECT 1 FROM billing.invoices i WHERE i.merchant_id = s.merchant_id AND i.checkout_session_id = s.id
  )
  AND NOT EXISTS (
      SELECT 1 FROM billing.discount_redemptions dr WHERE dr.merchant_id = s.merchant_id AND dr.checkout_session_id = s.id
  );

-- name: PurgeMerchantRowsCheckoutSessions :execrows
-- Invoice history can refer to a checkout in either direction. A checkout
-- holding captured funds keeps the payment's existing retained-history guard.
DELETE FROM billing.checkout_sessions s
WHERE s.merchant_id = $1 AND s.invoice_id IS NULL AND s.payment_id IS NULL
  AND NOT EXISTS (
      SELECT 1 FROM billing.invoices i WHERE i.merchant_id = s.merchant_id AND i.checkout_session_id = s.id
  )
  AND NOT EXISTS (
      SELECT 1 FROM billing.discount_redemptions dr WHERE dr.merchant_id = s.merchant_id AND dr.checkout_session_id = s.id
  );

-- name: ScrubMerchantCheckoutSessions :execrows
UPDATE billing.checkout_sessions
SET payment_method_id = NULL, last_payment_error = NULL,
    idempotency_key = NULL, request_digest = NULL, lines_digest = NULL,
    draft_discount_code = NULL, tax_address = NULL, customer_tax_id = NULL,
    shipping_address = NULL, billing_address = NULL,
    pay_url_secret_hash = NULL, success_url = NULL, cancel_url = NULL,
    saved_payment_methods = NULL, embedded = NULL,
    customer_type = NULL, purchase_number = NULL, opened_at = NULL, submitted_at = NULL,
    billing_country = NULL, ip_country = NULL, language = NULL, brand = NULL,
    attribution_source = NULL, attribution_medium = NULL, attribution_campaign = NULL,
    attribution_term = NULL, attribution_content = NULL, attribution_referrer = NULL,
    attribution_affiliate = NULL
WHERE merchant_id = $1;

-- name: CountMerchantRowsDuplicateResolutions :one
SELECT count(*) FROM billing.duplicate_resolutions WHERE merchant_id = $1;

-- name: PurgeMerchantRowsDuplicateResolutions :exec
DELETE FROM billing.duplicate_resolutions WHERE merchant_id = $1;

-- name: CountMerchantRowsSubscriptionDiscounts :one
SELECT count(*) FROM billing.subscription_discounts WHERE merchant_id = $1;

-- name: PurgeMerchantRowsSubscriptionDiscounts :exec
DELETE FROM billing.subscription_discounts WHERE merchant_id = $1;

-- name: CountMerchantRowsCustomerDiscounts :one
SELECT count(*) FROM billing.customer_discounts WHERE merchant_id = $1;

-- name: PurgeMerchantRowsCustomerDiscounts :exec
DELETE FROM billing.customer_discounts WHERE merchant_id = $1;

-- name: CountMerchantRowsSubscriptionItems :one
SELECT count(*) FROM billing.subscription_items WHERE merchant_id = $1;

-- name: PurgeMerchantRowsSubscriptionItems :exec
DELETE FROM billing.subscription_items WHERE merchant_id = $1;

-- name: CountMerchantRowsSubscriptions :one
SELECT count(*) FROM billing.subscriptions WHERE merchant_id = $1;

-- name: PurgeMerchantRowsSubscriptions :exec
DELETE FROM billing.subscriptions WHERE merchant_id = $1;

-- name: CountMerchantRowsProductAccess :one
SELECT count(*) FROM billing.product_access WHERE merchant_id = $1;

-- name: PurgeMerchantRowsProductAccess :exec
DELETE FROM billing.product_access WHERE merchant_id = $1;

-- name: CountMerchantRowsDisputes :one
SELECT count(*) FROM billing.disputes WHERE merchant_id = $1;

-- name: PurgeMerchantRowsDisputes :exec
DELETE FROM billing.disputes WHERE merchant_id = $1;

-- name: CountMerchantRowsAllowanceLog :one
SELECT count(*) FROM billing.allowance_log WHERE merchant_id = $1;

-- name: PurgeMerchantRowsAllowanceLog :exec
DELETE FROM billing.allowance_log WHERE merchant_id = $1;

-- name: CountMerchantRowsAllowanceBalances :one
SELECT count(*) FROM billing.allowance_balances WHERE merchant_id = $1;

-- name: PurgeMerchantRowsAllowanceBalances :exec
DELETE FROM billing.allowance_balances WHERE merchant_id = $1;

-- name: CountMerchantRowsChargeCheckpoints :one
SELECT count(*) FROM billing.allowance_charge_checkpoints WHERE merchant_id = $1;

-- name: PurgeMerchantRowsChargeCheckpoints :exec
DELETE FROM billing.allowance_charge_checkpoints WHERE merchant_id = $1;

-- name: CountMerchantRowsUsageRatingFailures :one
SELECT count(*) FROM billing.usage_rating_failures WHERE merchant_id = $1;

-- name: PurgeMerchantRowsUsageRatingFailures :exec
DELETE FROM billing.usage_rating_failures WHERE merchant_id = $1;

-- name: CountMerchantRowsUsageRatingWatermarks :one
SELECT count(*) FROM billing.usage_rating_watermarks WHERE merchant_id = $1;

-- name: PurgeMerchantRowsUsageRatingWatermarks :exec
DELETE FROM billing.usage_rating_watermarks WHERE merchant_id = $1;

-- name: CountMerchantRowsPayments :one
SELECT count(*) FROM billing.payments WHERE merchant_id = $1;

-- name: PurgeMerchantRowsPayments :exec
DELETE FROM billing.payments WHERE merchant_id = $1;

-- name: CountMerchantRowsPaymentAttempts :one
SELECT count(*) FROM billing.payment_attempts WHERE merchant_id = $1;

-- name: PurgeMerchantRowsPaymentAttempts :exec
DELETE FROM billing.payment_attempts WHERE merchant_id = $1;



-- name: CountMerchantRowsRailCustomers :one
SELECT count(*) FROM billing.psp_customers WHERE merchant_id = $1;

-- name: PurgeMerchantRowsRailCustomers :exec
DELETE FROM billing.psp_customers WHERE merchant_id = $1;

-- name: CountMerchantRowsPaymentCollections :one
SELECT count(*) FROM billing.payment_collections WHERE merchant_id = $1;

-- name: PurgeMerchantRowsPaymentCollections :exec
DELETE FROM billing.payment_collections WHERE merchant_id = $1;

-- name: CountMerchantRowsActions :one
SELECT count(*) FROM billing.actions WHERE merchant_id = $1;

-- name: PurgeMerchantRowsActions :exec
DELETE FROM billing.actions WHERE merchant_id = $1;

-- name: CountMerchantRowsReceivables :one
-- The receivables whose settings a purge clears; what they owe stays with
-- their invoices.
SELECT count(*) FROM billing.receivables WHERE merchant_id = $1
  AND (billing_mode IS NOT NULL OR due_alert_amount IS NOT NULL OR usage_collection_threshold IS NOT NULL
    OR delinquency_grace_days IS NOT NULL OR delinquency_floor IS NOT NULL);

-- name: PurgeMerchantRowsReceivables :exec
UPDATE billing.receivables SET billing_mode = NULL, credit_limit = NULL,
    usage_billing_anchor = NULL, usage_next_bill_at = NULL, usage_period_starts_at = NULL, usage_minimum_invoice_amount = NULL,
    usage_collection_threshold = NULL, delinquency_grace_days = NULL, delinquency_floor = NULL,
    usage_due_at = NULL, due_alert_amount = NULL, updated_at = now()
WHERE merchant_id = $1 AND (billing_mode IS NOT NULL OR due_alert_amount IS NOT NULL OR usage_collection_threshold IS NOT NULL
    OR delinquency_grace_days IS NOT NULL OR delinquency_floor IS NOT NULL);

-- name: CountMerchantRowsCustomerLimits :one
SELECT count(*) FROM billing.customers WHERE merchant_id = $1 AND limits <> '{}'::jsonb;

-- name: PurgeMerchantRowsCustomerLimits :exec
UPDATE billing.customers SET limits = '{}'::jsonb WHERE merchant_id = $1 AND limits <> '{}'::jsonb;

-- name: CountMerchantRowsNotifierContacts :one
SELECT count(*) FROM billing.customer_contacts WHERE merchant_id = $1;

-- name: PurgeMerchantRowsNotifierContacts :exec
DELETE FROM billing.customer_contacts WHERE merchant_id = $1;

-- name: CountMerchantRowsNoticeCircuits :one
SELECT count(*) FROM billing.notice_circuits WHERE merchant_id = $1;

-- name: PurgeMerchantRowsNoticeCircuits :exec
DELETE FROM billing.notice_circuits WHERE merchant_id = $1;

-- name: CountMerchantRowsCustomerSessions :one
SELECT count(*) FROM billing.customer_sessions WHERE merchant_id = $1;

-- name: PurgeMerchantRowsCustomerSessions :exec
DELETE FROM billing.customer_sessions WHERE merchant_id = $1;

-- name: CountMerchantRowsCustomerBillingContacts :one
SELECT count(*) FROM billing.customers WHERE merchant_id = $1 AND invoice_billing_contacts IS NOT NULL;

-- name: PurgeMerchantRowsCustomerBillingContacts :exec
UPDATE billing.customers SET invoice_billing_contacts = NULL WHERE merchant_id = $1 AND invoice_billing_contacts IS NOT NULL;

-- name: CountMerchantRowsCustomerKeys :one
SELECT count(*) FROM billing.customers WHERE merchant_id = $1 AND key IS NOT NULL;

-- name: PurgeMerchantRowsCustomerKeys :exec
-- A key is the merchant's own name for a customer, often an email or account
-- id: it goes with the merchant's personal data.
UPDATE billing.customers SET key = NULL WHERE merchant_id = $1 AND key IS NOT NULL;

-- name: CountMerchantRowsCustomerTaxDetails :one
SELECT count(*) FROM billing.customers
WHERE merchant_id = $1 AND (tax_address IS NOT NULL OR tax_id_type IS NOT NULL OR tax_id_value IS NOT NULL);

-- name: PurgeMerchantRowsCustomerTaxDetails :exec
UPDATE billing.customers
SET tax_address = NULL, tax_id_type = NULL, tax_id_value = NULL
WHERE merchant_id = $1 AND (tax_address IS NOT NULL OR tax_id_type IS NOT NULL OR tax_id_value IS NOT NULL);

-- name: CountMerchantRowsInvoiceBillingContacts :one
SELECT count(*) FROM billing.invoices
WHERE merchant_id = $1
  AND ((billing_contacts IS NOT NULL AND billing_contacts <> '[]'::jsonb)
       OR tax_address IS NOT NULL
       OR customer_tax_id IS NOT NULL
       OR shipping_address IS NOT NULL
       OR billing_address IS NOT NULL);

-- name: PurgeMerchantRowsInvoiceBillingContacts :exec
UPDATE billing.invoices
SET billing_contacts = CASE WHEN origin = 'usage' THEN '[]'::jsonb ELSE NULL END,
    tax_address = NULL,
    customer_tax_id = NULL,
    shipping_address = NULL,
    billing_address = NULL,
    updated_at = now()
WHERE merchant_id = $1
  AND ((billing_contacts IS NOT NULL AND billing_contacts <> '[]'::jsonb)
       OR tax_address IS NOT NULL
       OR customer_tax_id IS NOT NULL
       OR shipping_address IS NOT NULL
       OR billing_address IS NOT NULL);

-- name: CountMerchantRowsImportRecordContacts :one
-- The imported records holding personal data: facts beyond their refs, a
-- provider copy's contact or raw record, or evidence.
SELECT count(*) FROM billing.import_records r
WHERE r.merchant_id = $1 AND (r.facts, r.data) IS DISTINCT FROM (
    CASE WHEN r.facts IS NULL THEN NULL ELSE coalesce((SELECT jsonb_object_agg(f.key, f.value) FROM jsonb_each(r.facts) AS f
      WHERE f.key IN ('customer_ref', 'subscription_ref', 'billing_id', 'shipping_id', 'order_id', 'plan')), '{}'::jsonb) END,
    CASE jsonb_typeof(r.data->'remote')
      WHEN 'array' THEN jsonb_set(r.data - 'evidence', '{remote}', coalesce((SELECT jsonb_agg(CASE WHEN jsonb_typeof(m.e) = 'object' THEN m.e - '{email,username,raw}'::text[] ELSE m.e END ORDER BY m.i)
        FROM jsonb_array_elements(r.data->'remote') WITH ORDINALITY AS m(e, i)), '[]'::jsonb))
      WHEN 'object' THEN jsonb_set(r.data - 'evidence', '{remote}', (r.data->'remote') - '{email,username,raw}'::text[])
      ELSE r.data - 'evidence' END);

-- name: PurgeMerchantRowsImportRecordContacts :exec
-- Each imported record keeps only its refs; its provider copy loses the
-- contact and raw record, and its evidence goes.
WITH scrubbed AS (
  SELECT r.id,
    CASE WHEN r.facts IS NULL THEN NULL ELSE coalesce((SELECT jsonb_object_agg(f.key, f.value) FROM jsonb_each(r.facts) AS f
      WHERE f.key IN ('customer_ref', 'subscription_ref', 'billing_id', 'shipping_id', 'order_id', 'plan')), '{}'::jsonb) END AS facts,
    CASE jsonb_typeof(r.data->'remote')
      WHEN 'array' THEN jsonb_set(r.data - 'evidence', '{remote}', coalesce((SELECT jsonb_agg(CASE WHEN jsonb_typeof(m.e) = 'object' THEN m.e - '{email,username,raw}'::text[] ELSE m.e END ORDER BY m.i)
        FROM jsonb_array_elements(r.data->'remote') WITH ORDINALITY AS m(e, i)), '[]'::jsonb))
      WHEN 'object' THEN jsonb_set(r.data - 'evidence', '{remote}', (r.data->'remote') - '{email,username,raw}'::text[])
      ELSE r.data - 'evidence' END AS data
  FROM billing.import_records r WHERE r.merchant_id = $1
)
UPDATE billing.import_records r SET facts = s.facts, data = s.data, updated_at = now()
FROM scrubbed s
WHERE r.merchant_id = $1 AND r.id = s.id AND (r.facts, r.data) IS DISTINCT FROM (s.facts, s.data);

-- name: CountMerchantKeptProviderFacts :one
SELECT count(*) FROM billing.incident_items WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND (body ? 'event' OR body ? 'transaction');

-- name: PurgeMerchantKeptProviderFacts :exec
-- A purge drops the provider facts orphan items keep; their incidents stay
-- with the tombstoned merchant.
UPDATE billing.incident_items SET body = body - 'event' - 'transaction', updated_at = now()
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND (body ? 'event' OR body ? 'transaction');
