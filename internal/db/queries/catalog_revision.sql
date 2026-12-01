-- A merchant's catalog revision advances once in each transaction that writes
-- its catalog (internal/catalogrev), unless the transaction is the merchant's
-- catalog batch: an application or a restore, which set the revision itself.

-- name: CatalogRevisionSettled :one
-- Whether this transaction need not advance the merchant's catalog revision.
SELECT (current_setting('openrails.catalog_batch_merchant_id', true) IS NOT DISTINCT FROM sqlc.arg(merchant_id)::text
    OR sqlc.arg(merchant_id)::text = ANY(string_to_array(COALESCE(current_setting('openrails.catalog_revision_merchant_ids', true), ''), ',')))::boolean AS settled;

-- name: LockMerchantCatalogNowait :exec
-- The merchant row, or a lock_not_available error when another transaction
-- holds it.
SELECT id FROM billing.merchants WHERE id = sqlc.arg(merchant_id)::uuid FOR NO KEY UPDATE NOWAIT;

-- name: AdvanceAuthoredCatalogRevision :exec
-- One catalog write's advance, noted for the rest of the transaction.
UPDATE billing.merchants SET catalog_revision = catalog_revision + 1
WHERE id = sqlc.arg(merchant_id)::uuid
  AND set_config('openrails.catalog_revision_merchant_ids',
      concat_ws(',', NULLIF(current_setting('openrails.catalog_revision_merchant_ids', true), ''), sqlc.arg(merchant_id)::text), true) IS NOT NULL;

-- name: StepPriceKeys :exec
-- Each version or PSP link of a price key written advances the key's revision
-- by one; a key's first version starts it.
INSERT INTO billing.price_keys AS k (merchant_id, product_id, key, revision)
SELECT sqlc.arg(merchant_id)::uuid, s.product_id, s.key, count(*)
FROM unnest(sqlc.arg(product_ids)::uuid[], sqlc.arg(keys)::text[]) AS s (product_id, key)
GROUP BY s.product_id, s.key
ON CONFLICT (merchant_id, product_id, key) DO UPDATE SET revision = k.revision + EXCLUDED.revision, updated_at = now();

-- name: RebuildPriceKeys :exec
-- A restored merchant's price keys, as writing its restored prices and their
-- PSP links one by one would leave them.
INSERT INTO billing.price_keys (merchant_id, product_id, key, revision)
SELECT p.merchant_id, p.product_id, p.key, (count(*) + sum(b.n))::bigint
FROM billing.prices p
CROSS JOIN LATERAL (SELECT count(*) AS n FROM billing.price_psp_bindings x WHERE x.merchant_id = p.merchant_id AND x.price_id = p.id) b
WHERE p.merchant_id = sqlc.arg(merchant_id)::uuid
GROUP BY p.merchant_id, p.product_id, p.key
ON CONFLICT (merchant_id, product_id, key) DO NOTHING;

-- name: GetPriceIdentityBasis :one
-- What a new price version's identity is made of: its product's key and its
-- revision, one past its key's last.
SELECT pr.key AS product_key,
       COALESCE((SELECT MAX(p.revision) + 1 FROM billing.prices p
                 WHERE p.merchant_id = pr.merchant_id AND p.product_id = pr.id AND p.key = sqlc.arg(key)::text), 0)::bigint AS revision
FROM billing.products pr
WHERE pr.merchant_id = sqlc.arg(merchant_id)::uuid AND pr.id = sqlc.arg(product_id)::uuid;

-- name: GetPriceBindingBasis :one
-- What a PSP link of a price may name: whether the price is a provider's,
-- the PSP's rail, and whether another PSP already links it. Locks the price.
SELECT p.provider_owned, s.rail AS binding_rail,
       EXISTS (SELECT 1 FROM billing.price_psp_bindings b
               WHERE b.merchant_id = p.merchant_id AND b.price_id = p.id AND b.psp_id <> sqlc.arg(psp_id)::uuid)::boolean AS bound_elsewhere
FROM billing.prices p
LEFT JOIN billing.psps s ON s.merchant_id = p.merchant_id AND s.id = sqlc.arg(psp_id)::uuid
WHERE p.merchant_id = sqlc.arg(merchant_id)::uuid AND p.id = sqlc.arg(price_id)::uuid
FOR UPDATE OF p;

-- name: ProductTierGroupBlocked :one
-- Whether a live subscription of the product has a plan change in flight: a
-- scheduled change or an open tier intent. Its tier group cannot move then.
SELECT EXISTS (
    SELECT 1 FROM billing.subscriptions s
    WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid AND s.product_id = sqlc.arg(product_id)::uuid
      AND s.deleted_at IS NULL
      AND s.status IN ('active', 'pending', 'past_due', 'awaiting_method', 'unverified')
      AND (EXISTS (SELECT 1 FROM billing.scheduled_changes c
                   WHERE c.merchant_id = s.merchant_id AND c.subscription_id = s.id AND c.status = 'scheduled')
        OR EXISTS (SELECT 1 FROM billing.provider_intents i
                   WHERE i.merchant_id = s.merchant_id AND i.subscription_id = s.id
                     AND i.intent_type IN ('nmi_upgrade', 'stripe_tier_change', 'initial_membership')
                     AND i.status IN ('pending', 'in_flight', 'unknown_needs_verify', 'failed_retryable')))
)::boolean AS blocked;

-- name: ListProductSubscriptionIDs :many
-- The product's subscriptions not deleted, whose tier group is the product's.
SELECT id FROM billing.subscriptions
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND product_id = sqlc.arg(product_id)::uuid AND deleted_at IS NULL
ORDER BY id;

-- name: SetSubscriptionsTierGroup :many
-- A product's subscriptions take its tier group.
UPDATE billing.subscriptions SET tier_group = sqlc.narg(tier_group)::text, row_version = row_version + 1
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = ANY(sqlc.arg(ids)::uuid[]) AND product_id = sqlc.arg(product_id)::uuid
  AND deleted_at IS NULL AND tier_group IS DISTINCT FROM sqlc.narg(tier_group)::text
RETURNING *;
