-- The built-in notifier's contacts (billing.customer_contacts): what imports
-- and verified sign-in claims report of the merchant's customers.

-- name: ListCustomerContacts :many
SELECT * FROM billing.customer_contacts
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = ANY(sqlc.arg(customer_ids)::uuid[]);

-- name: ListCustomersByEmail :many
-- Customers whose recorded contact email matches email (case-insensitive),
-- capped at 2 so callers distinguish unique (1) from absent (0) or ambiguous (2+).
SELECT customer_id
FROM billing.customer_contacts
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND email IS NOT NULL
  AND lower(email) = lower(sqlc.arg(email)::text)
ORDER BY customer_id
LIMIT 2;

-- name: SearchCustomerContacts :many
-- pattern is the query escaped for LIKE and wrapped in %.
SELECT * FROM billing.customer_contacts c
WHERE c.merchant_id = sqlc.arg(merchant_id)::uuid
  AND (c.email ILIKE sqlc.arg(pattern)::text OR c.user_name ILIKE sqlc.arg(pattern)::text OR c.display_name ILIKE sqlc.arg(pattern)::text)
ORDER BY (lower(c.user_name) = lower(sqlc.arg(query)::text)) DESC NULLS LAST,
  (lower(c.email) = lower(sqlc.arg(query)::text)) DESC NULLS LAST, c.customer_id
LIMIT sqlc.arg(row_limit)::int;

-- name: SearchCustomerContactsOfCustomers :many
-- Rank an exact username or email first, then the newest customers.
SELECT n.* FROM billing.customer_contacts n
JOIN billing.customers c ON c.merchant_id = n.merchant_id AND c.id = n.customer_id
WHERE n.merchant_id = sqlc.arg(merchant_id)::uuid
  AND (n.email ILIKE sqlc.arg(pattern)::text OR n.user_name ILIKE sqlc.arg(pattern)::text OR n.display_name ILIKE sqlc.arg(pattern)::text)
ORDER BY COALESCE(lower(n.user_name) = lower(sqlc.arg(query)::text) OR lower(n.email) = lower(sqlc.arg(query)::text), false) DESC,
  c.created_at DESC, c.id DESC
LIMIT sqlc.arg(row_limit)::int OFFSET sqlc.arg(row_offset)::int;

-- name: LockCustomerKeyForErasure :one
-- Take the customer's spend lock before erasure touches the checkout rows.
SELECT key FROM billing.customers
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(customer_id)::uuid
FOR NO KEY UPDATE;

-- name: EraseCustomerContact :exec
-- Empty the customer's contact, dated no earlier than its erasure so an older
-- report cannot restore it, its invoice billing contacts and the merchant's
-- key for it. Mark the billing customer permanently erased for notices.
WITH erased AS (
  INSERT INTO billing.customer_contacts AS n (merchant_id, customer_id, reported_at)
  SELECT c.merchant_id, c.id, sqlc.arg(erased_at)::timestamptz FROM billing.customers c
  WHERE c.merchant_id = sqlc.arg(merchant_id)::uuid AND c.id = sqlc.arg(customer_id)::uuid
  ON CONFLICT (merchant_id, customer_id) DO UPDATE SET email = NULL, display_name = NULL, user_name = NULL,
    reported_at = GREATEST(n.reported_at, EXCLUDED.reported_at), updated_at = now()
)
UPDATE billing.customers
SET invoice_billing_contacts = NULL, key = NULL,
    tax_address = NULL, tax_id_type = NULL, tax_id_value = NULL,
    erased_at = COALESCE(erased_at, sqlc.arg(erased_at)::timestamptz)
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(customer_id)::uuid
  AND (erased_at IS NULL OR invoice_billing_contacts IS NOT NULL OR key IS NOT NULL OR tax_address IS NOT NULL OR tax_id_type IS NOT NULL OR tax_id_value IS NOT NULL);

-- name: EraseCustomerPaymentMethodBillingDetails :exec
-- Clear stored cardholder billing details for the erased customer.
UPDATE billing.payment_methods
SET billing_details = NULL, updated_at = now()
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = sqlc.arg(customer_id)::uuid
  AND billing_details IS NOT NULL;

-- name: EraseCustomerInvoiceBillingContacts :exec
-- Clear billing contacts and personal tax/address snapshots copied onto the customer's
-- invoices while preserving usage-invoice non-null arrays and immutable
-- financial/shipping-option/invoice_tax_lines records.
UPDATE billing.invoices
SET billing_contacts = CASE WHEN origin = 'usage' THEN '[]'::jsonb ELSE NULL END,
    tax_address = NULL,
    customer_tax_id = NULL,
    shipping_address = NULL,
    billing_address = NULL,
    updated_at = now()
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = sqlc.arg(customer_id)::uuid
  AND ((billing_contacts IS NOT NULL AND billing_contacts <> '[]'::jsonb)
       OR tax_address IS NOT NULL
       OR customer_tax_id IS NOT NULL
       OR shipping_address IS NOT NULL
       OR billing_address IS NOT NULL);

-- name: ListErasureImportRecords :many
-- The unmatched import records naming, in any case, the customer's kept email
-- or one of emails, the host directory's: what its erasure, admitted now,
-- scrubs when it runs, whatever the directory holds by then.
WITH emails AS (
  SELECT lower(n.email) AS email FROM billing.customer_contacts n
  WHERE n.merchant_id = sqlc.arg(merchant_id)::uuid AND n.customer_id = sqlc.arg(customer_id)::uuid AND n.email IS NOT NULL
  UNION
  SELECT lower(e) FROM unnest(sqlc.arg(emails)::text[]) AS e
)
SELECT r.id FROM billing.import_records r
WHERE r.merchant_id = sqlc.arg(merchant_id)::uuid AND r.customer_id IS NULL AND r.manual_customer_id IS NULL
  AND EXISTS (SELECT 1 FROM jsonb_array_elements_text(CASE jsonb_typeof(r.facts->'email') WHEN 'array' THEN r.facts->'email' END) AS e(v)
    JOIN emails ON emails.email = lower(e.v))
ORDER BY r.id;

-- name: EraseCustomerImportRecordContacts :exec
-- The erased customer's imported records keep only their refs, their
-- provider copies lose its contact and raw record, and their evidence goes:
-- the records linked to it, and the unmatched ones (they name no customer;
-- a conflicting one names none either) among record_ids, its admission's, or
-- naming, in any case, its kept email or one of emails, the host directory's
-- (a fact holds a list of values). A record linked to another customer stays,
-- whatever address it shares. It runs before the contact goes.
WITH erased AS (
  SELECT c.id FROM billing.customers c
  WHERE c.merchant_id = sqlc.arg(merchant_id)::uuid AND c.id = sqlc.arg(customer_id)::uuid
), emails AS (
  SELECT lower(n.email) AS email FROM billing.customer_contacts n
  WHERE n.merchant_id = sqlc.arg(merchant_id)::uuid AND n.customer_id = sqlc.arg(customer_id)::uuid AND n.email IS NOT NULL
  UNION
  SELECT lower(e) FROM unnest(sqlc.arg(emails)::text[]) AS e
), scrubbed AS (
  SELECT r.id,
    CASE WHEN r.facts IS NULL THEN NULL ELSE coalesce((SELECT jsonb_object_agg(f.key, f.value) FROM jsonb_each(r.facts) AS f
      WHERE f.key IN ('customer_ref', 'subscription_ref', 'billing_id', 'shipping_id', 'order_id', 'plan')), '{}'::jsonb) END AS facts,
    CASE jsonb_typeof(r.data->'remote')
      WHEN 'array' THEN jsonb_set(r.data - 'evidence', '{remote}', coalesce((SELECT jsonb_agg(CASE WHEN jsonb_typeof(m.e) = 'object' THEN m.e - '{email,username,raw}'::text[] ELSE m.e END ORDER BY m.i)
        FROM jsonb_array_elements(r.data->'remote') WITH ORDINALITY AS m(e, i)), '[]'::jsonb))
      WHEN 'object' THEN jsonb_set(r.data - 'evidence', '{remote}', (r.data->'remote') - '{email,username,raw}'::text[])
      ELSE r.data - 'evidence' END AS data
  FROM billing.import_records r, erased
  WHERE r.merchant_id = sqlc.arg(merchant_id)::uuid
    AND (r.customer_id = erased.id OR r.manual_customer_id = erased.id
      OR r.customer_id IS NULL AND r.manual_customer_id IS NULL AND (r.id = ANY(sqlc.arg(record_ids)::uuid[])
        OR EXISTS (SELECT 1 FROM jsonb_array_elements_text(CASE jsonb_typeof(r.facts->'email') WHEN 'array' THEN r.facts->'email' END) AS e(v)
          JOIN emails ON emails.email = lower(e.v))))
)
UPDATE billing.import_records r SET facts = s.facts, data = s.data, updated_at = now()
FROM scrubbed s
WHERE r.merchant_id = sqlc.arg(merchant_id)::uuid AND r.id = s.id AND (r.facts, r.data) IS DISTINCT FROM (s.facts, s.data);

-- name: RecordCustomerContactClaims :exec
-- Apply the first claims once. Later claims must be as recent as the kept
-- report and change its values. An absent claim leaves the value alone.
INSERT INTO billing.customer_contacts AS n (merchant_id, customer_id, email, display_name, user_name, reported_at)
SELECT c.merchant_id, c.id, sqlc.narg(email)::text, sqlc.narg(display_name)::text, sqlc.narg(user_name)::text, sqlc.narg(claims_updated_at)::timestamptz
FROM billing.customers c
WHERE c.merchant_id = sqlc.arg(merchant_id)::uuid AND c.id = sqlc.arg(customer_id)::uuid
ON CONFLICT (merchant_id, customer_id) DO UPDATE SET
  email = COALESCE(EXCLUDED.email, n.email),
  display_name = COALESCE(EXCLUDED.display_name, n.display_name),
  user_name = COALESCE(EXCLUDED.user_name, n.user_name),
  reported_at = EXCLUDED.reported_at,
  updated_at = now()
WHERE (n.reported_at IS NULL OR n.reported_at <= EXCLUDED.reported_at)
  AND ROW(n.email, n.display_name, n.user_name) IS DISTINCT FROM ROW(
    COALESCE(EXCLUDED.email, n.email), COALESCE(EXCLUDED.display_name, n.display_name), COALESCE(EXCLUDED.user_name, n.user_name));

-- name: ListEmailSharers :many
-- The other customers whose email is the customer's, lowercased.
SELECT DISTINCT o.customer_id
FROM billing.customer_contacts me
JOIN billing.customer_contacts o ON o.merchant_id = me.merchant_id AND lower(o.email) = lower(me.email) AND o.customer_id <> me.customer_id
WHERE me.merchant_id = sqlc.arg(merchant_id)::uuid AND me.customer_id = sqlc.arg(customer_id)::uuid AND me.email IS NOT NULL
ORDER BY o.customer_id
LIMIT sqlc.arg(row_limit)::int;

-- name: ListKeptContactIssuers :many
-- The issuers (empty for the host's own) of the merchant's customers whose
-- contact the notifier keeps.
SELECT DISTINCT COALESCE(c.issuer, '')::text AS issuer
FROM billing.customer_contacts n
JOIN billing.customers c ON c.merchant_id = n.merchant_id AND c.id = n.customer_id
WHERE n.merchant_id = sqlc.arg(merchant_id)::uuid AND num_nonnulls(n.email, n.display_name, n.user_name) > 0;

-- name: ForgetKeptContacts :execrows
-- Delete the kept contacts of the merchant's customers of issuers (empty for
-- the host's own). An erasure's mark holds no contact and stays.
DELETE FROM billing.customer_contacts n
USING billing.customers c
WHERE n.merchant_id = sqlc.arg(merchant_id)::uuid AND c.merchant_id = n.merchant_id AND c.id = n.customer_id
  AND COALESCE(c.issuer, '') = ANY(sqlc.arg(issuers)::text[])
  AND num_nonnulls(n.email, n.display_name, n.user_name) > 0;
