-- A payable identity is (merchant_id, issuer, id) (OIDC Core §5.7): id is the
-- issuer's stable UUID subject, issuer NULL for the host's own users. The same
-- person can have independent billing relationships with merchants.

-- name: CreateCustomer :exec
-- A customer's first authenticated request makes its row with the issuer of
-- its subject (NULL: the host's own users). An existing row is unchanged.
INSERT INTO billing.customers (id, merchant_id, issuer)
VALUES (sqlc.arg(id), sqlc.arg(merchant_id), sqlc.narg(issuer))
ON CONFLICT (merchant_id, id) DO NOTHING;

-- name: RecordCustomerSignIn :exec
-- The customer's first sign-in here with its own credential; a later one
-- writes nothing.
UPDATE billing.customers SET signed_in_at = now()
WHERE merchant_id = sqlc.arg(merchant_id) AND id = sqlc.arg(id) AND signed_in_at IS NULL;

-- name: EnsureCustomerRow :exec
-- FK-target materialization before commerce writes. The scoped primary key
-- resolves concurrent first touches without a read or cross-merchant claim.
INSERT INTO billing.customers (id, merchant_id)
VALUES (sqlc.arg(id), sqlc.arg(merchant_id))
ON CONFLICT (merchant_id, id) DO NOTHING;

-- name: EnsureCustomerRows :exec
-- EnsureCustomerRow for many customers, in id order.
INSERT INTO billing.customers (id, merchant_id)
SELECT c.id, sqlc.arg(merchant_id)::uuid FROM unnest(sqlc.arg(ids)::uuid[]) AS c(id)
ORDER BY c.id
ON CONFLICT (merchant_id, id) DO NOTHING;

-- name: GetCustomer :one
SELECT * FROM billing.customers
WHERE merchant_id = sqlc.arg(merchant_id) AND id = sqlc.arg(id);

-- name: SetCustomerKey :exec
-- The merchant's own key for the customer; NULL clears it. A key another
-- customer of the merchant holds violates customers_key_key.
UPDATE billing.customers SET key = sqlc.narg(key)::text
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(customer_id)::uuid
  AND key IS DISTINCT FROM sqlc.narg(key)::text;

-- name: ListCustomerIDsByKey :many
-- The customers of the merchant holding keys; a key none holds is absent.
SELECT c.key::text AS key, c.id FROM billing.customers c
WHERE c.merchant_id = sqlc.arg(merchant_id)::uuid AND c.key = ANY(sqlc.arg(keys)::text[]);

-- name: ListCustomersByIDs :many
SELECT * FROM billing.customers
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = ANY(sqlc.arg(ids)::uuid[])
ORDER BY created_at DESC, id DESC;

-- name: ListCustomersByIDRange :many
-- The customers whose id lies in [lo, hi], newest first: those whose id
-- begins with a searched prefix, read on the primary key.
SELECT * FROM billing.customers
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id BETWEEN sqlc.arg(lo)::uuid AND sqlc.arg(hi)::uuid
ORDER BY created_at DESC, id DESC
LIMIT sqlc.arg(row_limit)::int;

-- name: ListMemberCustomerIDs :many
-- The customers among ids holding access at at: a live window of a product
-- (a subscription period or its renewal grace, a grant or a purchase).
SELECT c.id::uuid AS id FROM unnest(sqlc.arg(ids)::uuid[]) AS c(id)
WHERE EXISTS (
  SELECT 1 FROM billing.product_access pa
  WHERE pa.merchant_id = sqlc.arg(merchant_id)::uuid AND pa.customer_id = c.id
    AND pa.starts_at <= sqlc.arg(at)::timestamptz AND (pa.ends_at IS NULL OR pa.ends_at > sqlc.arg(at)::timestamptz)
    AND (pa.revoked_at IS NULL OR pa.revoked_at > sqlc.arg(at)::timestamptz) AND pa.deleted_at IS NULL
);

-- name: CountCustomersUpTo :one
-- The merchant's customers, counted no further than row_limit.
SELECT count(*) FROM (
  SELECT 1 FROM billing.customers WHERE merchant_id = sqlc.arg(merchant_id)::uuid LIMIT sqlc.arg(row_limit)::int
) c;

-- name: ListCustomers :many
-- Newest first.
SELECT * FROM billing.customers c
WHERE c.merchant_id = sqlc.arg(merchant_id)
  AND (sqlc.narg(after_at)::timestamptz IS NULL
   OR (c.created_at, c.id) < (sqlc.narg(after_at)::timestamptz, sqlc.narg(after_id)::uuid))
ORDER BY c.created_at DESC, c.id DESC
LIMIT sqlc.arg(row_limit)::int;

-- name: ListMemberCustomers :many
-- ListCustomers kept to the customers holding access at at, as
-- ListMemberCustomerIDs reads it.
SELECT * FROM billing.customers c
WHERE c.merchant_id = sqlc.arg(merchant_id)::uuid
  AND (sqlc.narg(after_at)::timestamptz IS NULL
   OR (c.created_at, c.id) < (sqlc.narg(after_at)::timestamptz, sqlc.narg(after_id)::uuid))
  AND EXISTS (
    SELECT 1 FROM billing.product_access pa
    WHERE pa.merchant_id = c.merchant_id AND pa.customer_id = c.id
      AND pa.starts_at <= sqlc.arg(at)::timestamptz AND (pa.ends_at IS NULL OR pa.ends_at > sqlc.arg(at)::timestamptz)
      AND (pa.revoked_at IS NULL OR pa.revoked_at > sqlc.arg(at)::timestamptz) AND pa.deleted_at IS NULL
  )
ORDER BY c.created_at DESC, c.id DESC
LIMIT sqlc.arg(row_limit)::int;

-- The hosted portal's "which merchants am I a customer of" directory, read
-- before any merchant is chosen: the host's own user's customers, never a
-- trusted issuer's with the same subject.
-- name: ListMerchantsForCustomerSubject :many
-- The merchants where the native account signed in itself: a customer row a
-- merchant made or asserted names no account.
SELECT m.id, m.slug
FROM billing.merchants m
WHERE m.deleted_at IS NULL
  AND m.status = 'active'
  AND m.id IN (SELECT c.merchant_id FROM billing.customers c
               WHERE c.id = sqlc.arg(subject)::uuid AND c.issuer IS NULL AND c.signed_in_at IS NOT NULL)
ORDER BY m.slug;

-- name: GetCustomerCollection :one
-- The customer's default card and whether it revoked collection.
SELECT default_payment_method_id, collection_revoked_at FROM billing.customers
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(customer_id)::uuid;

-- name: GetCustomerCollectionForShare :one
-- GetCustomerCollection under a shared lock, which waits for a revocation in
-- flight and holds one off until the reader commits.
SELECT default_payment_method_id, collection_revoked_at FROM billing.customers
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(customer_id)::uuid
FOR SHARE;

-- name: LockCustomerCollection :one
-- GetCustomerCollection under the customer's spend lock (LockCustomerForSpend).
SELECT default_payment_method_id, collection_revoked_at FROM billing.customers
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(customer_id)::uuid
FOR NO KEY UPDATE;

-- name: SetCustomerDefaultPaymentMethod :exec
UPDATE billing.customers SET default_payment_method_id = sqlc.narg(payment_method_id)::uuid
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(customer_id)::uuid;

-- name: RevokeCustomerCollection :exec
-- The customer revoked its collection agreement: every balance spends only
-- what it holds until a default card is set again.
UPDATE billing.customers SET collection_revoked_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(customer_id)::uuid;

-- name: RestoreCustomerCollection :execrows
-- A default card set again: the merchant's billing modes apply again.
UPDATE billing.customers SET collection_revoked_at = NULL
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(customer_id)::uuid
  AND collection_revoked_at IS NOT NULL;

-- name: ListCustomersCollection :many
-- The named customers' default cards and whether each revoked collection,
-- GetCustomerCollection for many; a customer with no row is absent.
SELECT id AS customer_id, default_payment_method_id, collection_revoked_at FROM billing.customers
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = ANY(sqlc.arg(customer_ids)::uuid[]);

-- name: ListCustomersDefaultPaymentMethods :many
-- The named customers' default cards; a customer without one is absent.
SELECT id AS customer_id, default_payment_method_id::uuid AS default_payment_method_id
FROM billing.customers
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = ANY(sqlc.arg(customer_ids)::uuid[])
  AND default_payment_method_id IS NOT NULL;

-- name: ListCustomerPaymentSummaries :many
-- Lifetime payment history per customer and currency: settled positive
-- receipts net of succeeded refunds and chargebacks. first_paid_at is the
-- earliest settled positive receipt.
SELECT p.customer_id, p.currency,
    COALESCE(sum(p.amount), 0)::bigint AS net_paid_amount,
    COALESCE(min(p.occurred_at) FILTER (WHERE p.reversal_kind IS NULL), 'epoch'::timestamptz)::timestamptz AS first_paid_at,
    (min(p.occurred_at) FILTER (WHERE p.reversal_kind IS NULL) IS NOT NULL)::boolean AS has_first_paid
FROM billing.payments p
WHERE p.merchant_id = sqlc.arg(merchant_id)::uuid
  AND p.customer_id = ANY(sqlc.arg(customer_ids)::uuid[])
  AND p.deleted_at IS NULL
  AND (
    (p.reversal_kind IS NULL AND p.amount > 0)
    OR (p.reversal_kind IS NOT NULL AND p.status = 'succeeded' AND p.amount <> 0)
  )
GROUP BY p.customer_id, p.currency
ORDER BY p.customer_id, p.currency;

-- name: SetCustomerUsageSuspended :exec
-- Suspends or unsuspends the customer's usage admissions.
UPDATE billing.customers
SET usage_suspended_at = CASE WHEN sqlc.arg(suspended)::boolean THEN COALESCE(usage_suspended_at, sqlc.arg(now)::timestamptz) ELSE NULL END,
    usage_suspension_reason = CASE WHEN sqlc.arg(suspended)::boolean THEN sqlc.narg(reason)::text ELSE NULL END
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(customer_id)::uuid;

-- name: GetCustomerUsageSuspended :one
SELECT usage_suspended_at, usage_suspension_reason FROM billing.customers
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(customer_id)::uuid;

-- name: ListCustomersUsageSuspended :many
SELECT id AS customer_id, usage_suspended_at, usage_suspension_reason FROM billing.customers
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = ANY(sqlc.arg(customer_ids)::uuid[])
  AND usage_suspended_at IS NOT NULL;

-- name: UpsertCustomerAllowanceOverride :exec
INSERT INTO billing.customer_allowance_overrides (merchant_id, customer_id, allowance_key, amount, updated_at)
VALUES (sqlc.arg(merchant_id)::uuid, sqlc.arg(customer_id)::uuid, sqlc.arg(allowance_key)::text, sqlc.arg(amount)::bigint, sqlc.arg(now)::timestamptz)
ON CONFLICT (merchant_id, customer_id, allowance_key) DO UPDATE SET
    amount = EXCLUDED.amount, updated_at = EXCLUDED.updated_at;

-- name: DeleteCustomerAllowanceOverride :exec
DELETE FROM billing.customer_allowance_overrides
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = sqlc.arg(customer_id)::uuid
  AND allowance_key = sqlc.arg(allowance_key)::text;

-- name: ListCustomersAllowanceOverrides :many
SELECT customer_id, allowance_key, amount, updated_at
FROM billing.customer_allowance_overrides
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = ANY(sqlc.arg(customer_ids)::uuid[])
ORDER BY customer_id, allowance_key;
