-- Reusable discounts, customer-facing promo codes, atomic redemptions, and
-- recurring engine-subscription discounts.

-- name: CreateDiscount :one
INSERT INTO billing.discounts (
    merchant_id, id, name, kind, percent_bps, amount, currency,
    duration, duration_cycles, applies_to_product_ids, applies_to_price_ids,
    min_subtotal, min_subtotal_currency, first_time_only,
    max_redemptions, max_redemptions_per_customer, redeem_by,
    status, created_at, updated_at
) VALUES (
    sqlc.arg(merchant_id)::uuid, sqlc.arg(id)::uuid, sqlc.arg(name)::text, sqlc.arg(kind)::text,
    sqlc.narg(percent_bps)::integer, sqlc.narg(amount)::bigint, sqlc.narg(currency)::text,
    sqlc.arg(duration)::text, sqlc.narg(duration_cycles)::integer,
    sqlc.narg(applies_to_product_ids)::uuid[], sqlc.narg(applies_to_price_ids)::uuid[],
    sqlc.narg(min_subtotal)::bigint, sqlc.narg(min_subtotal_currency)::text, sqlc.arg(first_time_only)::boolean,
    sqlc.narg(max_redemptions)::integer, sqlc.narg(max_redemptions_per_customer)::integer, sqlc.narg(redeem_by)::timestamptz,
    'active', sqlc.arg(now)::timestamptz, sqlc.arg(now)::timestamptz
)
RETURNING *;

-- name: GetDiscount :one
SELECT * FROM billing.discounts
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid;

-- name: LockDiscount :one
SELECT * FROM billing.discounts
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid
FOR UPDATE;

-- name: ShareLockUncappedDiscount :one
SELECT * FROM billing.discounts
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND id = sqlc.arg(id)::uuid
  AND max_redemptions IS NULL
FOR SHARE;

-- name: ListDiscounts :many
SELECT * FROM billing.discounts
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND (sqlc.narg(status)::text IS NULL OR status = sqlc.narg(status)::text)
  AND (sqlc.narg(after_created_at)::timestamptz IS NULL
       OR (created_at, id) < (sqlc.narg(after_created_at)::timestamptz, sqlc.narg(after_id)::uuid))
ORDER BY created_at DESC, id DESC
LIMIT sqlc.arg(row_limit)::int;

-- name: UpdateDiscount :one
UPDATE billing.discounts
SET name = sqlc.arg(name)::text,
    max_redemptions = sqlc.narg(max_redemptions)::integer,
    max_redemptions_per_customer = sqlc.narg(max_redemptions_per_customer)::integer,
    redeem_by = sqlc.narg(redeem_by)::timestamptz,
    status = sqlc.arg(status)::text,
    archived_at = sqlc.narg(archived_at)::timestamptz,
    updated_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid
RETURNING *;

-- name: CountDiscountRedeemedByIDs :many
SELECT discount_id, count(*)::bigint AS redeemed_count
FROM billing.discount_redemptions
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND discount_id = ANY(sqlc.arg(discount_ids)::uuid[])
  AND status = 'redeemed'
GROUP BY discount_id;

-- name: CreateDiscountCode :one
INSERT INTO billing.discount_codes (
    merchant_id, id, discount_id, code, customer_id,
    max_redemptions, max_redemptions_per_customer, expires_at,
    status, created_at, updated_at
) VALUES (
    sqlc.arg(merchant_id)::uuid, sqlc.arg(id)::uuid, sqlc.arg(discount_id)::uuid,
    sqlc.arg(code)::text, sqlc.narg(customer_id)::uuid,
    sqlc.narg(max_redemptions)::integer, sqlc.narg(max_redemptions_per_customer)::integer,
    sqlc.narg(expires_at)::timestamptz, 'active',
    sqlc.arg(now)::timestamptz, sqlc.arg(now)::timestamptz
)
RETURNING *;

-- name: GetDiscountCode :one
SELECT * FROM billing.discount_codes
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid;

-- name: LockDiscountCode :one
SELECT * FROM billing.discount_codes
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid
FOR UPDATE;

-- name: ShareLockUncappedDiscountCode :one
SELECT * FROM billing.discount_codes
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND id = sqlc.arg(id)::uuid
  AND max_redemptions IS NULL
FOR SHARE;

-- name: GetDiscountCodeByNormalized :one
SELECT * FROM billing.discount_codes
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND code_normalized = upper(sqlc.arg(code)::text);

-- name: ListDiscountCodes :many
SELECT * FROM billing.discount_codes
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND (sqlc.narg(discount_id)::uuid IS NULL OR discount_id = sqlc.narg(discount_id)::uuid)
  AND (sqlc.narg(status)::text IS NULL OR status = sqlc.narg(status)::text)
  AND (sqlc.narg(code)::text IS NULL OR code_normalized = upper(sqlc.narg(code)::text))
  AND (sqlc.narg(after_created_at)::timestamptz IS NULL
       OR (created_at, id) < (sqlc.narg(after_created_at)::timestamptz, sqlc.narg(after_id)::uuid))
ORDER BY created_at DESC, id DESC
LIMIT sqlc.arg(row_limit)::int;

-- name: UpdateDiscountCode :one
UPDATE billing.discount_codes
SET status = sqlc.arg(status)::text,
    max_redemptions = sqlc.narg(max_redemptions)::integer,
    max_redemptions_per_customer = sqlc.narg(max_redemptions_per_customer)::integer,
    expires_at = sqlc.narg(expires_at)::timestamptz,
    updated_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid
RETURNING *;

-- name: CountDiscountCodeRedeemedByIDs :many
SELECT discount_code_id::uuid AS discount_code_id, count(*)::bigint AS redeemed_count
FROM billing.discount_redemptions
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND discount_code_id = ANY(sqlc.arg(code_ids)::uuid[])
  AND status = 'redeemed'
GROUP BY discount_code_id;

-- name: CountLiveDiscountRedemptions :one
SELECT
    (SELECT count(*) FROM billing.discount_redemptions
     WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND discount_id = sqlc.arg(discount_id)::uuid
       AND status IN ('reserved', 'redeemed'))::bigint AS discount_global,
    (SELECT count(*) FROM billing.discount_redemptions
     WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND discount_id = sqlc.arg(discount_id)::uuid
       AND customer_id = sqlc.arg(customer_id)::uuid AND status IN ('reserved', 'redeemed'))::bigint AS discount_customer,
    (SELECT count(*) FROM billing.discount_redemptions
     WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND discount_code_id = sqlc.narg(discount_code_id)::uuid
       AND status IN ('reserved', 'redeemed'))::bigint AS code_global,
    (SELECT count(*) FROM billing.discount_redemptions
     WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND discount_code_id = sqlc.narg(discount_code_id)::uuid
       AND customer_id = sqlc.arg(customer_id)::uuid AND status IN ('reserved', 'redeemed'))::bigint AS code_customer;

-- name: CustomerHasPriorPaidPurchase :one
SELECT (
    EXISTS (
        SELECT 1 FROM billing.invoices
        WHERE merchant_id = sqlc.arg(merchant_id)::uuid
          AND customer_id = sqlc.arg(customer_id)::uuid
          AND status = 'paid'
    )
    OR EXISTS (
        SELECT 1 FROM billing.payments
        WHERE merchant_id = sqlc.arg(merchant_id)::uuid
          AND customer_id = sqlc.arg(customer_id)::uuid
          AND reversal_kind IS NULL
          AND deleted_at IS NULL
    )
    OR EXISTS (
        SELECT 1 FROM billing.discount_redemptions dr
        JOIN billing.discounts d ON d.merchant_id = dr.merchant_id AND d.id = dr.discount_id
        WHERE dr.merchant_id = sqlc.arg(merchant_id)::uuid
          AND dr.customer_id = sqlc.arg(customer_id)::uuid
          AND dr.status IN ('reserved', 'redeemed')
          AND d.first_time_only
    )
)::boolean AS has_prior_paid;

-- name: ReserveDiscountRedemption :one
INSERT INTO billing.discount_redemptions (
    merchant_id, id, discount_id, discount_code_id, customer_id,
    checkout_session_id, status, currency, discount_amount, reserved_at
) VALUES (
    sqlc.arg(merchant_id)::uuid, sqlc.arg(id)::uuid, sqlc.arg(discount_id)::uuid,
    sqlc.narg(discount_code_id)::uuid, sqlc.arg(customer_id)::uuid,
    sqlc.arg(checkout_session_id)::uuid, 'reserved', sqlc.arg(currency)::text,
    sqlc.arg(discount_amount)::bigint, sqlc.arg(now)::timestamptz
)
RETURNING *;

-- name: RedeemCheckoutDiscountRedemption :execrows
UPDATE billing.discount_redemptions
SET status = 'redeemed',
    invoice_id = sqlc.arg(invoice_id)::uuid,
    subscription_id = sqlc.narg(subscription_id)::uuid,
    redeemed_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND checkout_session_id = sqlc.arg(checkout_session_id)::uuid
  AND status = 'reserved';

-- name: InsertRedeemedCheckoutDiscountRedemption :exec
INSERT INTO billing.discount_redemptions (
    merchant_id, id, discount_id, discount_code_id, customer_id,
    checkout_session_id, invoice_id, subscription_id, status,
    currency, discount_amount, reserved_at, redeemed_at
) VALUES (
    sqlc.arg(merchant_id)::uuid, sqlc.arg(id)::uuid, sqlc.arg(discount_id)::uuid,
    sqlc.narg(discount_code_id)::uuid, sqlc.arg(customer_id)::uuid,
    sqlc.arg(checkout_session_id)::uuid, sqlc.arg(invoice_id)::uuid,
    sqlc.narg(subscription_id)::uuid, 'redeemed',
    sqlc.arg(currency)::text, sqlc.arg(discount_amount)::bigint,
    sqlc.arg(now)::timestamptz, sqlc.arg(now)::timestamptz
)
ON CONFLICT DO NOTHING;

-- name: ReleaseCheckoutDiscountRedemption :execrows
UPDATE billing.discount_redemptions
SET status = 'released',
    released_at = sqlc.arg(now)::timestamptz,
    release_reason = sqlc.arg(release_reason)::text
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND checkout_session_id = sqlc.arg(checkout_session_id)::uuid
  AND status = 'reserved';

-- name: ReleaseInvoiceDiscountRedemption :execrows
UPDATE billing.discount_redemptions
SET status = 'released',
    released_at = sqlc.arg(now)::timestamptz,
    release_reason = sqlc.arg(release_reason)::text
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND invoice_id = sqlc.arg(invoice_id)::uuid
  AND status = 'reserved';

-- name: CreateSubscriptionDiscount :one
INSERT INTO billing.subscription_discounts (
    merchant_id, id, subscription_id, discount_id, discount_code_id,
    name, kind, percent_bps, amount, currency,
    duration, duration_cycles, cycles_applied, status,
    applied_at, exhausted_at, updated_at
) VALUES (
    sqlc.arg(merchant_id)::uuid, sqlc.arg(id)::uuid, sqlc.arg(subscription_id)::uuid,
    sqlc.arg(discount_id)::uuid, sqlc.narg(discount_code_id)::uuid,
    sqlc.arg(name)::text, sqlc.arg(kind)::text, sqlc.narg(percent_bps)::integer,
    sqlc.narg(amount)::bigint, sqlc.narg(currency)::text,
    sqlc.arg(duration)::text, sqlc.narg(duration_cycles)::integer,
    sqlc.arg(cycles_applied)::integer, sqlc.arg(status)::text,
    sqlc.arg(now)::timestamptz, sqlc.narg(exhausted_at)::timestamptz, sqlc.arg(now)::timestamptz
)
RETURNING *;

-- name: GetActiveSubscriptionDiscount :one
SELECT * FROM billing.subscription_discounts
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND subscription_id = sqlc.arg(subscription_id)::uuid
  AND status = 'active';

-- name: AdvanceSubscriptionDiscountCycle :execrows
UPDATE billing.subscription_discounts
SET cycles_applied = cycles_applied + 1,
    status = CASE WHEN duration = 'repeating' AND cycles_applied + 1 >= duration_cycles THEN 'exhausted' ELSE 'active' END,
    exhausted_at = CASE WHEN duration = 'repeating' AND cycles_applied + 1 >= duration_cycles THEN sqlc.arg(now)::timestamptz ELSE NULL END,
    updated_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND subscription_id = sqlc.arg(subscription_id)::uuid
  AND discount_id = sqlc.arg(discount_id)::uuid
  AND status = 'active'
  AND (duration_cycles IS NULL OR cycles_applied < duration_cycles);

-- name: ListDiscountsByIDs :many
SELECT * FROM billing.discounts
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = ANY(sqlc.arg(ids)::uuid[]);

-- name: ListDiscountCodesByIDs :many
SELECT * FROM billing.discount_codes
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = ANY(sqlc.arg(ids)::uuid[]);

-- name: CreateCustomerDiscount :one
INSERT INTO billing.customer_discounts (
    merchant_id, id, customer_id, discount_id, discount_code_id,
    status, source, claimed_via, expires_at, created_at, updated_at
) VALUES (
    sqlc.arg(merchant_id)::uuid, sqlc.arg(id)::uuid, sqlc.arg(customer_id)::uuid,
    sqlc.arg(discount_id)::uuid, sqlc.narg(discount_code_id)::uuid,
    'active', sqlc.arg(source)::text, sqlc.narg(claimed_via)::text,
    sqlc.narg(expires_at)::timestamptz, sqlc.arg(now)::timestamptz, sqlc.arg(now)::timestamptz
)
RETURNING *;

-- name: GetCustomerDiscount :one
SELECT * FROM billing.customer_discounts
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND customer_id = sqlc.arg(customer_id)::uuid
  AND id = sqlc.arg(id)::uuid;

-- name: LockCustomerDiscount :one
SELECT * FROM billing.customer_discounts
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND customer_id = sqlc.arg(customer_id)::uuid
  AND id = sqlc.arg(id)::uuid
FOR UPDATE;

-- name: GetActiveCustomerDiscountByDiscount :one
SELECT * FROM billing.customer_discounts
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND customer_id = sqlc.arg(customer_id)::uuid
  AND discount_id = sqlc.arg(discount_id)::uuid
  AND status = 'active';

-- name: ExpireLapsedCustomerDiscountsForDiscount :exec
UPDATE billing.customer_discounts cd
SET status = 'expired',
    updated_at = sqlc.arg(now)::timestamptz
FROM billing.discounts d
WHERE cd.merchant_id = d.merchant_id
  AND cd.discount_id = d.id
  AND cd.merchant_id = sqlc.arg(merchant_id)::uuid
  AND cd.customer_id = sqlc.arg(customer_id)::uuid
  AND cd.discount_id = sqlc.arg(discount_id)::uuid
  AND cd.status = 'active'
  AND cd.checkout_session_id IS NULL
  AND (
      (cd.expires_at IS NOT NULL AND cd.expires_at <= sqlc.arg(now)::timestamptz)
      OR (d.redeem_by IS NOT NULL AND d.redeem_by <= sqlc.arg(now)::timestamptz)
  );

-- name: ExpireCustomerDiscountByID :execrows
UPDATE billing.customer_discounts
SET status = 'expired',
    checkout_session_id = NULL,
    updated_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND customer_id = sqlc.arg(customer_id)::uuid
  AND id = sqlc.arg(id)::uuid
  AND status = 'active';

-- name: ListCustomerDiscounts :many
SELECT cd.* FROM billing.customer_discounts cd
JOIN billing.discounts d ON d.merchant_id = cd.merchant_id AND d.id = cd.discount_id
WHERE cd.merchant_id = sqlc.arg(merchant_id)::uuid
  AND cd.customer_id = sqlc.arg(customer_id)::uuid
  AND (sqlc.narg(status)::text IS NULL OR sqlc.narg(status)::text = CASE
       WHEN cd.status = 'active' AND (
           (cd.expires_at IS NOT NULL AND cd.expires_at <= sqlc.arg(now)::timestamptz)
           OR (d.redeem_by IS NOT NULL AND d.redeem_by <= sqlc.arg(now)::timestamptz)
       ) THEN 'expired'
       ELSE cd.status END)
  AND (sqlc.narg(after_created_at)::timestamptz IS NULL
       OR (cd.created_at, cd.id) < (sqlc.narg(after_created_at)::timestamptz, sqlc.narg(after_id)::uuid))
ORDER BY cd.created_at DESC, cd.id DESC
LIMIT sqlc.arg(row_limit)::int;

-- name: CustomerHasActiveDiscounts :one
SELECT EXISTS (
    SELECT 1 FROM billing.customer_discounts
    WHERE merchant_id = sqlc.arg(merchant_id)::uuid
      AND customer_id = sqlc.arg(customer_id)::uuid
      AND status = 'active'
      AND checkout_session_id IS NULL
      AND (expires_at IS NULL OR expires_at > sqlc.arg(now)::timestamptz)
)::boolean AS has_active;

-- name: ListEligibleActiveCustomerDiscounts :many
SELECT * FROM billing.customer_discounts
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND customer_id = sqlc.arg(customer_id)::uuid
  AND status = 'active'
  AND checkout_session_id IS NULL
  AND (expires_at IS NULL OR expires_at > sqlc.arg(now)::timestamptz)
ORDER BY created_at ASC, id ASC;

-- name: LockEligibleActiveCustomerDiscounts :many
SELECT * FROM billing.customer_discounts
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND customer_id = sqlc.arg(customer_id)::uuid
  AND status = 'active'
  AND checkout_session_id IS NULL
  AND (expires_at IS NULL OR expires_at > sqlc.arg(now)::timestamptz)
ORDER BY id ASC
FOR UPDATE;

-- name: ReserveCustomerDiscountForCheckout :execrows
UPDATE billing.customer_discounts
SET checkout_session_id = sqlc.arg(checkout_session_id)::uuid,
    updated_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND id = sqlc.arg(id)::uuid
  AND customer_id = sqlc.arg(customer_id)::uuid
  AND status = 'active'
  AND checkout_session_id IS NULL
  AND (expires_at IS NULL OR expires_at > sqlc.arg(now)::timestamptz);

-- name: RedeemCheckoutCustomerDiscount :execrows
UPDATE billing.customer_discounts
SET status = 'redeemed',
    invoice_id = sqlc.arg(invoice_id)::uuid,
    redeemed_at = sqlc.arg(now)::timestamptz,
    updated_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND checkout_session_id = sqlc.arg(checkout_session_id)::uuid
  AND status = 'active';

-- name: RedeemUnpinnedCheckoutCustomerDiscount :execrows
UPDATE billing.customer_discounts cd
SET status = 'redeemed',
    checkout_session_id = sqlc.arg(checkout_session_id)::uuid,
    invoice_id = sqlc.arg(invoice_id)::uuid,
    redeemed_at = sqlc.arg(now)::timestamptz,
    updated_at = sqlc.arg(now)::timestamptz
FROM (
    SELECT id
    FROM billing.customer_discounts
    WHERE merchant_id = sqlc.arg(merchant_id)::uuid
      AND customer_id = sqlc.arg(customer_id)::uuid
      AND discount_id = sqlc.arg(discount_id)::uuid
      AND status = 'active'
      AND checkout_session_id IS NULL
      AND discount_code_id IS NOT DISTINCT FROM sqlc.narg(discount_code_id)::uuid
    ORDER BY expires_at ASC NULLS LAST, created_at ASC, id ASC
    LIMIT 1
    FOR UPDATE
) target
WHERE cd.merchant_id = sqlc.arg(merchant_id)::uuid
  AND cd.id = target.id;

-- name: ReleaseCheckoutCustomerDiscount :execrows
UPDATE billing.customer_discounts
SET checkout_session_id = NULL,
    updated_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND checkout_session_id = sqlc.arg(checkout_session_id)::uuid
  AND status = 'active';

-- name: RevokeCustomerDiscount :execrows
UPDATE billing.customer_discounts
SET status = 'revoked',
    checkout_session_id = NULL,
    revoked_at = sqlc.arg(now)::timestamptz,
    updated_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND customer_id = sqlc.arg(customer_id)::uuid
  AND id = sqlc.arg(id)::uuid
  AND status = 'active';

-- name: DeleteCustomerDiscountsForCustomer :exec
DELETE FROM billing.customer_discounts
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND customer_id = sqlc.arg(customer_id)::uuid;
