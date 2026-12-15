-- billing.products.

-- name: CreateProduct :execrows
INSERT INTO billing.products (
    id, merchant_id, key, display_name, description, credit_grant,
    tier_group, tier_rank, ownership, tax_code, shipping_profile, shipping_spec, required_entitlements, entitlements, archived, created_at, updated_at
) VALUES (
    $1,
    sqlc.arg(merchant_id)::uuid,
    $2, $3, sqlc.narg(description), sqlc.narg(credit_grant),
    NULLIF(sqlc.narg(tier_group)::text, ''),
    COALESCE(NULLIF(sqlc.arg(tier_rank)::int, 0), 0),
    sqlc.narg(ownership)::text,
    sqlc.narg(tax_code)::text,
    sqlc.narg(shipping_profile)::text,
    sqlc.narg(shipping_spec)::jsonb,
    sqlc.arg(required_entitlements)::text[],
    sqlc.arg(entitlements)::text[],
    sqlc.arg(archived)::boolean,
    COALESCE(NULLIF(sqlc.arg(created_at)::timestamptz, '0001-01-01 00:00:00+00'::timestamptz), now()),
    COALESCE(NULLIF(sqlc.arg(updated_at)::timestamptz, '0001-01-01 00:00:00+00'::timestamptz), now())
);

-- Reads leave deleted products out: nothing ever referred to them.

-- name: GetProductByID :one
SELECT * FROM billing.products WHERE products.merchant_id = sqlc.arg(merchant_id)::uuid AND id = $1 AND deleted_at IS NULL;

-- name: GetProductByKey :one
SELECT * FROM billing.products WHERE products.merchant_id = sqlc.arg(merchant_id)::uuid AND key = $1 AND deleted_at IS NULL;

-- name: ListProductsByIDs :many
SELECT * FROM billing.products WHERE products.merchant_id = sqlc.arg(merchant_id)::uuid AND id = ANY(sqlc.arg(ids)::uuid[]) AND deleted_at IS NULL
ORDER BY created_at DESC, id DESC;

-- name: ListProductsFiltered :many
-- One keyset page, newest first: rows after (after_at, after_id).
SELECT * FROM billing.products
WHERE products.merchant_id = sqlc.arg(merchant_id)::uuid AND deleted_at IS NULL
  AND (sqlc.narg(archived)::boolean IS NULL OR archived = sqlc.narg(archived)::boolean)
  AND (sqlc.arg(tier_group)::text = '' OR lower(btrim(tier_group)) = lower(btrim(sqlc.arg(tier_group)::text)))
  AND (sqlc.narg(keys)::text[] IS NULL OR key = ANY (sqlc.narg(keys)::text[]))
  AND (sqlc.narg(entitlements)::text[] IS NULL OR entitlements && sqlc.narg(entitlements)::text[])
  -- For sale: some live price sells it new: one of ours, or a provider's
  -- that still sells (CCBill). A product without one is granted only.
  AND (sqlc.narg(for_sale)::boolean IS NULL OR sqlc.narg(for_sale)::boolean = EXISTS (
    SELECT 1 FROM billing.prices pr
    WHERE pr.merchant_id = products.merchant_id AND pr.product_id = products.id AND NOT pr.archived
      AND (NOT pr.provider_owned OR EXISTS (
        SELECT 1 FROM billing.price_psp_bindings b JOIN billing.psps s ON s.merchant_id = b.merchant_id AND s.id = b.psp_id
        WHERE b.merchant_id = pr.merchant_id AND b.price_id = pr.id AND s.rail = 'ccbill' AND pr.billing_interval_hours IS NOT NULL))))
  AND (sqlc.narg(after_at)::timestamptz IS NULL OR (created_at, id) < (sqlc.narg(after_at)::timestamptz, sqlc.narg(after_id)::uuid))
ORDER BY created_at DESC, id DESC
LIMIT sqlc.arg(fetch_limit)::int;

-- name: PatchProduct :one
-- Every field is chosen at the write point, never copied from a stale read.
UPDATE billing.products SET
    display_name = COALESCE(sqlc.narg(display_name)::text, display_name),
    description = CASE WHEN sqlc.arg(set_description)::boolean THEN NULLIF(sqlc.narg(description)::text, '') ELSE description END,
    credit_grant = CASE WHEN sqlc.arg(set_credit_grant)::boolean THEN sqlc.narg(credit_grant)::jsonb ELSE credit_grant END,
    tier_group = CASE WHEN sqlc.arg(set_tier_group)::boolean THEN NULLIF(sqlc.narg(tier_group)::text, '') ELSE tier_group END,
    tier_rank = COALESCE(sqlc.narg(tier_rank)::int, tier_rank),
    ownership = CASE WHEN sqlc.arg(set_ownership)::boolean THEN sqlc.narg(ownership)::text ELSE ownership END,
    tax_code = CASE WHEN sqlc.arg(set_tax_code)::boolean THEN NULLIF(sqlc.narg(tax_code)::text, '') ELSE tax_code END,
    shipping_profile = CASE WHEN sqlc.arg(set_shipping_profile)::boolean THEN NULLIF(sqlc.narg(shipping_profile)::text, '') ELSE shipping_profile END,
    shipping_spec = CASE WHEN sqlc.arg(set_shipping_spec)::boolean THEN sqlc.narg(shipping_spec)::jsonb ELSE shipping_spec END,
    required_entitlements = CASE WHEN sqlc.arg(set_required_entitlements)::boolean THEN sqlc.arg(required_entitlements)::text[] ELSE required_entitlements END,
    entitlements = CASE WHEN sqlc.arg(set_entitlements)::boolean THEN sqlc.arg(entitlements)::text[] ELSE entitlements END,
    archived = COALESCE(sqlc.narg(archived)::boolean, archived),
    revision = revision + 1,
    updated_at = now()
WHERE products.merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid AND deleted_at IS NULL
  AND (display_name IS DISTINCT FROM COALESCE(sqlc.narg(display_name)::text, display_name)
    OR (sqlc.arg(set_description)::boolean AND description IS DISTINCT FROM NULLIF(sqlc.narg(description)::text, ''))
    OR (sqlc.arg(set_credit_grant)::boolean AND credit_grant IS DISTINCT FROM sqlc.narg(credit_grant)::jsonb)
    OR (sqlc.arg(set_tier_group)::boolean AND tier_group IS DISTINCT FROM NULLIF(sqlc.narg(tier_group)::text, ''))
    OR tier_rank IS DISTINCT FROM COALESCE(sqlc.narg(tier_rank)::int, tier_rank)
    OR (sqlc.arg(set_ownership)::boolean AND ownership IS DISTINCT FROM sqlc.narg(ownership)::text)
    OR (sqlc.arg(set_tax_code)::boolean AND tax_code IS DISTINCT FROM NULLIF(sqlc.narg(tax_code)::text, ''))
    OR (sqlc.arg(set_shipping_profile)::boolean AND shipping_profile IS DISTINCT FROM NULLIF(sqlc.narg(shipping_profile)::text, ''))
    OR (sqlc.arg(set_shipping_spec)::boolean AND shipping_spec IS DISTINCT FROM sqlc.narg(shipping_spec)::jsonb)
    OR (sqlc.arg(set_required_entitlements)::boolean AND required_entitlements IS DISTINCT FROM sqlc.arg(required_entitlements)::text[])
    OR (sqlc.arg(set_entitlements)::boolean AND entitlements IS DISTINCT FROM sqlc.arg(entitlements)::text[])
    OR archived IS DISTINCT FROM COALESCE(sqlc.narg(archived)::boolean, archived))
RETURNING *;

-- name: ReviveProduct :execrows
-- Declaring a deleted product's key again revives its row (the id is the
-- key's) with the new definition, as created now.
UPDATE billing.products SET
    display_name = sqlc.arg(display_name)::text,
    description = sqlc.narg(description)::text,
    credit_grant = sqlc.narg(credit_grant)::jsonb,
    tier_group = NULLIF(sqlc.narg(tier_group)::text, ''),
    tier_rank = sqlc.arg(tier_rank)::int,
    ownership = sqlc.narg(ownership)::text,
    tax_code = sqlc.narg(tax_code)::text,
    shipping_profile = sqlc.narg(shipping_profile)::text,
    shipping_spec = sqlc.narg(shipping_spec)::jsonb,
    required_entitlements = sqlc.arg(required_entitlements)::text[],
    entitlements = sqlc.arg(entitlements)::text[],
    archived = sqlc.arg(archived)::boolean,
    deleted_at = NULL,
    revision = revision + 1,
    created_at = now(),
    updated_at = now()
WHERE products.merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid AND deleted_at IS NOT NULL;

-- name: LockProductForDelete :one
SELECT id, key FROM billing.products
WHERE products.merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid AND deleted_at IS NULL
FOR UPDATE;

-- name: ProductHoldsReferences :one
-- Whether a record refers to the product itself: a subscription, a credit
-- grant, product access, a price migration or a meter's rate card. Its prices'
-- references, purchase lines among them, are PricesHoldReferences'.
SELECT (
    EXISTS (SELECT 1 FROM billing.subscriptions WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND product_id = sqlc.arg(product_id)::uuid)
    OR EXISTS (SELECT 1 FROM billing.credit_grants WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND (product_id = sqlc.arg(product_id)::uuid OR (applicable_product_ids IS NOT NULL AND applicable_product_ids @> ARRAY[sqlc.arg(product_id)::uuid])))
    OR EXISTS (SELECT 1 FROM billing.product_access WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND product_id = sqlc.arg(product_id)::uuid)
    OR EXISTS (SELECT 1 FROM billing.price_migrations WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND from_product_id = sqlc.arg(product_id)::uuid)
)::boolean AS referenced;

-- name: DeleteProduct :execrows
-- Deletes a product nothing refers to; deleted is always archived and
-- grants no key.
UPDATE billing.products SET archived = true, entitlements = '{}', deleted_at = now(), revision = revision + 1, updated_at = now()
WHERE products.merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid AND deleted_at IS NULL;

-- name: StepProductRevisions :execrows
-- A key edit is a product change.
UPDATE billing.products
SET revision = revision + 1, updated_at = now()
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = ANY(sqlc.arg(product_ids)::uuid[]);

-- name: ReplaceEntitlement :many
-- Replaces from_key with to_key, or removes it when to_key is NULL, on every
-- product granting it, keeping each list in byte order. Returns those
-- products and whether each gained to_key.
WITH hit AS (
    SELECT p.id, (sqlc.narg(to_key)::text IS NOT NULL AND NOT p.entitlements @> ARRAY[sqlc.narg(to_key)::text]) AS opened
    FROM billing.products p
    WHERE p.merchant_id = sqlc.arg(merchant_id)::uuid AND p.entitlements @> ARRAY[sqlc.arg(from_key)::text]
), replaced AS (
    UPDATE billing.products p
    SET entitlements = ARRAY(
            SELECT k.key FROM unnest(array_append(array_remove(array_remove(p.entitlements, sqlc.arg(from_key)::text), sqlc.narg(to_key)::text), sqlc.narg(to_key)::text)) AS k(key)
            WHERE k.key IS NOT NULL ORDER BY k.key COLLATE "C"),
        updated_at = now()
    FROM hit
    WHERE p.merchant_id = sqlc.arg(merchant_id)::uuid AND p.id = hit.id
    RETURNING p.id, p.key, hit.opened
)
SELECT replaced.id AS product_id, replaced.key AS product_key, replaced.opened::boolean AS opened
FROM replaced
ORDER BY replaced.key;

-- name: ListRecurringBenefitOverlaps :many
-- Two recurring products granting one entitlement outside a shared tier
-- group: a customer could hold both and pay twice for that benefit.
WITH recurring AS MATERIALIZED (
    SELECT p.id, p.key, p.tier_group, k.key AS entitlement
    FROM billing.products p
    CROSS JOIN LATERAL unnest(p.entitlements) AS k(key)
    WHERE p.merchant_id = sqlc.arg(merchant_id)::uuid
      AND EXISTS (SELECT 1 FROM billing.prices x WHERE x.merchant_id = p.merchant_id AND x.product_id = p.id AND (x.billing_interval_hours IS NOT NULL OR x.billing_interval_months IS NOT NULL))
)
SELECT a.entitlement::text AS entitlement, a.key AS first_product, b.key AS second_product
FROM recurring a
JOIN recurring b ON b.entitlement = a.entitlement AND b.id > a.id
WHERE a.tier_group IS NULL OR b.tier_group IS NULL OR a.tier_group <> b.tier_group
ORDER BY a.entitlement COLLATE "C", a.key, b.key
LIMIT 1000;

-- name: ListMeteredPriceOverlaps :many
-- Two live metered prices on one meter with overlapping effective windows a
-- customer could hold at once: two outside any tier group (a meter has one
-- default at any instant), in different tier groups, or at one rank of a
-- group, where holding both would not say which applies.
WITH metered AS MATERIALIZED (
    SELECT p.id, p.key, p.tier_group, p.tier_rank, x.meter_key, x.effective_from, x.effective_until
    FROM billing.prices x
    JOIN billing.products p ON p.merchant_id = x.merchant_id AND p.id = x.product_id
    WHERE x.merchant_id = sqlc.arg(merchant_id)::uuid AND x.kind = 'metered' AND NOT x.archived
)
SELECT a.meter_key::text AS meter_key, a.key AS first_product, b.key AS second_product
FROM metered a
JOIN metered b ON b.meter_key = a.meter_key AND b.id > a.id
WHERE pg_catalog.tstzrange(COALESCE(a.effective_from, '-infinity'::timestamptz), COALESCE(a.effective_until, 'infinity'::timestamptz), '[)')
   && pg_catalog.tstzrange(COALESCE(b.effective_from, '-infinity'::timestamptz), COALESCE(b.effective_until, 'infinity'::timestamptz), '[)')
  AND ((a.tier_group IS NULL AND b.tier_group IS NULL)
       OR a.tier_group <> b.tier_group
       OR (a.tier_group = b.tier_group AND a.tier_rank = b.tier_rank))
GROUP BY a.meter_key, a.key, b.key
ORDER BY a.meter_key COLLATE "C", a.key, b.key
LIMIT 1000;
