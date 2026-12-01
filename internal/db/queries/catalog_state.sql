-- name: ListCatalogStateProducts :many
-- Catalog objects as one state, read under the catalog lock before and after
-- a catalog write: every product with its keys and revision.
SELECT id, key, display_name, COALESCE(description, '')::text AS description,
       COALESCE((SELECT jsonb_agg(pe.entitlement ORDER BY pe.entitlement) FROM billing.product_entitlements pe WHERE pe.merchant_id = products.merchant_id AND pe.product_id = products.id AND pe.removed_at IS NULL), '[]'::jsonb)::jsonb AS entitlements,
       credit_grant, tier_group, tier_rank, ownership, required_entitlements, archived, revision
FROM billing.products
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND deleted_at IS NULL
ORDER BY key;

-- name: ListCatalogStatePrices :many
-- Every version of every price key, with its PSP links and the key's revision.
SELECT p.id, p.product_id, p.key, p.revision AS version, p.public_id, p.kind, p.meter_key, p.metered_terms, p.amount, p.currency, p.access_duration_hours, p.billing_interval_hours,
       p.trial_unit_amount, p.trial_duration_hours, p.customer_amount, p.quantity, p.archived, p.provider_owned, p.sell_via, p.billing_interval_months, p.provider_access_default, p.provider_snapshot,
       COALESCE((
           SELECT jsonb_object_agg(COALESCE(psp.key, psp.id::text), binding.configuration || jsonb_strip_nulls(jsonb_build_object(
               'psp_id', psp.id::text, 'rail', psp.rail, 'plan_id', binding.plan_id, 'price_id', binding.price_ref,
               'recurring_billing_option_id', binding.recurring_billing_option_id, 'plan_pda', binding.plan_pda,
               'flex_id', binding.flex_id)))
           FROM billing.price_psp_bindings binding
           JOIN billing.psps psp ON psp.id = binding.psp_id AND psp.merchant_id = binding.merchant_id
           WHERE binding.price_id = p.id AND binding.merchant_id = p.merchant_id
       ), '{}'::jsonb)::jsonb AS psp_links,
       COALESCE(k.revision, 1)::bigint AS key_revision
FROM billing.prices p
LEFT JOIN billing.price_keys k ON k.merchant_id = p.merchant_id AND k.product_id = p.product_id AND k.key = p.key
WHERE p.merchant_id = sqlc.arg(merchant_id)::uuid AND p.deleted_at IS NULL
ORDER BY p.product_id, p.key, p.revision;

-- name: ListCatalogMeterRevisions :many
SELECT m.key, m.revision,
  EXISTS (SELECT 1 FROM billing.prices p WHERE p.merchant_id = m.merchant_id AND p.meter_key = m.key) AS referenced_by_price
FROM billing.catalog_meters m
WHERE m.merchant_id = sqlc.arg(merchant_id)::uuid
ORDER BY m.key;

-- name: StepMeterRevisions :execrows
-- Meter revisions track only changes in its definition.
UPDATE billing.catalog_meters
SET revision = revision + 1, updated_at = now()
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND key = ANY(sqlc.arg(keys)::text[]);

-- name: ListPriceKeyRevisions :many
SELECT p.id, k.revision
FROM billing.prices p
JOIN billing.price_keys k ON k.merchant_id = p.merchant_id AND k.product_id = p.product_id AND k.key = p.key
WHERE p.merchant_id = sqlc.arg(merchant_id)::uuid AND p.id = ANY(sqlc.arg(price_ids)::uuid[]);
