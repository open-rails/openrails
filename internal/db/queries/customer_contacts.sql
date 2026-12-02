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

-- name: GetCustomerContactForUpdate :one
-- Lock the customer even before a directory contact has been recorded.
SELECT * FROM billing.customers
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(customer_id)::uuid
FOR NO KEY UPDATE;

-- name: GetProvisionedContact :one
SELECT * FROM billing.customers
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(customer_id)::uuid
  AND contact_provisioned_at IS NOT NULL;

-- name: ListProvisionedContacts :many
-- A SCIM list: the Users a SCIM client holds, oldest first, by at most one
-- equality filter.
SELECT * FROM billing.customers c
WHERE c.merchant_id = sqlc.arg(merchant_id)::uuid AND c.contact_provisioned_at IS NOT NULL
  AND (sqlc.narg(customer_id)::uuid IS NULL OR c.id = sqlc.narg(customer_id)::uuid)
  AND (sqlc.narg(user_name)::text IS NULL OR lower(c.contact_user_name) = lower(sqlc.narg(user_name)::text))
  AND (sqlc.narg(email)::text IS NULL OR lower(c.contact_email) = lower(sqlc.narg(email)::text))
ORDER BY c.contact_provisioned_at, c.id
OFFSET sqlc.arg(row_offset)::int
LIMIT sqlc.arg(row_limit)::int;

-- name: CountProvisionedContacts :one
SELECT count(*) FROM billing.customers c
WHERE c.merchant_id = sqlc.arg(merchant_id)::uuid AND c.contact_provisioned_at IS NOT NULL
  AND (sqlc.narg(customer_id)::uuid IS NULL OR c.id = sqlc.narg(customer_id)::uuid)
  AND (sqlc.narg(user_name)::text IS NULL OR lower(c.contact_user_name) = lower(sqlc.narg(user_name)::text))
  AND (sqlc.narg(email)::text IS NULL OR lower(c.contact_email) = lower(sqlc.narg(email)::text));

-- name: UpdateCustomerContact :one
UPDATE billing.customers SET
  contact_email = sqlc.narg(email), contact_display_name = sqlc.narg(display_name), contact_user_name = sqlc.narg(user_name),
  contact_active = sqlc.narg(active), contact_provisioned_at = sqlc.narg(provisioned_at),
  contact_directory_updated_at = sqlc.narg(directory_updated_at), contact_updated_at = now()
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(customer_id)::uuid
RETURNING *;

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

-- Only read enough to decide an erasure ceiling.
-- name: ProvisionedContactsAtLeast :one
SELECT count(*)::bigint AS contacts FROM (
 SELECT 1 FROM billing.customers WHERE merchant_id=sqlc.arg(merchant_id)::uuid AND contact_provisioned_at IS NOT NULL
 LIMIT sqlc.arg(required)::bigint
) AS provisioned;

-- name: ListEmailSharers :many
-- The other customers whose email is the customer's, lowercased.
SELECT DISTINCT o.id AS customer_id
FROM billing.customers me
JOIN billing.customers o ON o.merchant_id = me.merchant_id AND lower(o.contact_email) = lower(me.contact_email) AND o.id <> me.id
WHERE me.merchant_id = sqlc.arg(merchant_id)::uuid AND me.id = sqlc.arg(customer_id)::uuid AND me.contact_email IS NOT NULL
ORDER BY o.id
LIMIT sqlc.arg(row_limit)::int;
