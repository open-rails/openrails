-- The kept copy of the merchant's directory lives on the customer row.

-- name: ListCustomerContacts :many
SELECT * FROM billing.customers
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = ANY(sqlc.arg(customer_ids)::uuid[])
  AND contact_updated_at IS NOT NULL;

-- name: SearchCustomerContacts :many
-- pattern is the query escaped for LIKE and wrapped in %.
SELECT * FROM billing.customers c
WHERE c.merchant_id = sqlc.arg(merchant_id)::uuid
  AND (c.contact_email ILIKE sqlc.arg(pattern)::text OR c.contact_user_name ILIKE sqlc.arg(pattern)::text OR c.contact_display_name ILIKE sqlc.arg(pattern)::text)
ORDER BY (lower(c.contact_user_name) = lower(sqlc.arg(query)::text)) DESC NULLS LAST,
  (lower(c.contact_email) = lower(sqlc.arg(query)::text)) DESC NULLS LAST, c.id
LIMIT sqlc.arg(row_limit)::int;

-- name: SearchCustomerContactsOfCustomers :many
-- Rank an exact username or email first, then the newest customers.
SELECT * FROM billing.customers c
WHERE c.merchant_id = sqlc.arg(merchant_id)::uuid
  AND (c.contact_email ILIKE sqlc.arg(pattern)::text OR c.contact_user_name ILIKE sqlc.arg(pattern)::text OR c.contact_display_name ILIKE sqlc.arg(pattern)::text)
ORDER BY (lower(c.contact_user_name) = lower(sqlc.arg(query)::text) OR lower(c.contact_email) = lower(sqlc.arg(query)::text)) DESC NULLS LAST,
  c.created_at DESC, c.id DESC
LIMIT sqlc.arg(row_limit)::int;

-- name: EraseCustomerContact :exec
-- Clear the kept contact and invoice billing contacts, dated no earlier than
-- its erasure so an older report cannot restore the contact.
UPDATE billing.customers SET contact_email = NULL, contact_display_name = NULL, contact_user_name = NULL,
  contact_directory_updated_at = GREATEST(contact_directory_updated_at, sqlc.arg(erased_at)::timestamptz), contact_updated_at = now(),
  invoice_billing_contacts = NULL
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(customer_id)::uuid;

-- name: EraseCustomerPaymentMethodBillingDetails :exec
-- Clear stored cardholder billing details for the erased customer.
UPDATE billing.payment_methods
SET billing_details = NULL, updated_at = now()
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = sqlc.arg(customer_id)::uuid
  AND billing_details IS NOT NULL;

-- name: EraseCustomerInvoiceBillingContacts :exec
-- Clear billing contacts copied onto the customer's invoices while preserving
-- the usage-invoice non-null array invariant.
UPDATE billing.invoices
SET billing_contacts = CASE WHEN origin = 'usage' THEN '[]'::jsonb ELSE NULL END, updated_at = now()
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = sqlc.arg(customer_id)::uuid
  AND billing_contacts IS NOT NULL AND billing_contacts <> '[]'::jsonb;

-- name: EraseCustomerImportRecordContacts :exec
-- The erased customer's imported records keep only their refs, their
-- provider copies lose its contact and raw record, and their evidence goes:
-- the records linked to it, and any naming its kept email (an unmatched or
-- conflicting one names no customer; a fact holds a list of values), so it
-- runs before the contact goes.
WITH erased AS (
  SELECT c.id, lower(c.contact_email) AS email FROM billing.customers c
  WHERE c.merchant_id = sqlc.arg(merchant_id)::uuid AND c.id = sqlc.arg(customer_id)::uuid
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
      OR EXISTS (SELECT 1 FROM jsonb_array_elements_text(CASE jsonb_typeof(r.facts->'email') WHEN 'array' THEN r.facts->'email' END) AS e(v)
        WHERE lower(e.v) = erased.email))
)
UPDATE billing.import_records r SET facts = s.facts, data = s.data, updated_at = now()
FROM scrubbed s
WHERE r.merchant_id = sqlc.arg(merchant_id)::uuid AND r.id = s.id AND (r.facts, r.data) IS DISTINCT FROM (s.facts, s.data);

-- name: RecordCustomerContactClaims :exec
-- Apply the first claims once. Later claims must be as recent as the kept
-- report and change its values. An absent claim leaves the value alone.
UPDATE billing.customers c SET
  contact_email = COALESCE(sqlc.narg(email)::text, c.contact_email),
  contact_display_name = COALESCE(sqlc.narg(display_name)::text, c.contact_display_name),
  contact_user_name = COALESCE(sqlc.narg(user_name)::text, c.contact_user_name),
  contact_directory_updated_at = sqlc.narg(claims_updated_at)::timestamptz,
  contact_updated_at = now()
WHERE c.merchant_id = sqlc.arg(merchant_id)::uuid AND c.id = sqlc.arg(customer_id)::uuid
  AND (c.contact_updated_at IS NULL OR (
    (c.contact_directory_updated_at IS NULL OR c.contact_directory_updated_at <= sqlc.narg(claims_updated_at)::timestamptz)
    AND ROW(c.contact_email, c.contact_display_name, c.contact_user_name) IS DISTINCT FROM ROW(
      COALESCE(sqlc.narg(email)::text, c.contact_email), COALESCE(sqlc.narg(display_name)::text, c.contact_display_name),
      COALESCE(sqlc.narg(user_name)::text, c.contact_user_name))));

-- name: ListEmailSharers :many
-- The other customers whose email is the customer's, lowercased.
SELECT DISTINCT o.id AS customer_id
FROM billing.customers me
JOIN billing.customers o ON o.merchant_id = me.merchant_id AND lower(o.contact_email) = lower(me.contact_email) AND o.id <> me.id
WHERE me.merchant_id = sqlc.arg(merchant_id)::uuid AND me.id = sqlc.arg(customer_id)::uuid AND me.contact_email IS NOT NULL
ORDER BY o.id
LIMIT sqlc.arg(row_limit)::int;
