-- billing.prices.

-- name: CreatePrice :one
INSERT INTO billing.prices (
    id, merchant_id, product_id, archived, amount, currency,
    access_duration_hours, billing_interval_hours, customer_amount, quantity, key, provider_owned, sell_via, provider_psp_id, provider_snapshot, billing_interval_months, provider_access_default, created_at, updated_at,
    revision, public_id, kind, meter_key, metered_terms, effective_from, effective_until, edits
) SELECT
    sqlc.arg(id),
    sqlc.arg(merchant_id)::uuid,
    sqlc.arg(product_id),
    sqlc.arg(archived)::boolean,
    sqlc.narg(amount)::bigint, sqlc.narg(currency)::text,
    sqlc.narg(access_duration_hours), sqlc.narg(billing_interval_hours)::int,
    sqlc.narg(customer_amount)::jsonb,
    sqlc.narg(quantity)::jsonb,
    sqlc.arg(key)::text,
    sqlc.arg(provider_owned)::boolean,
    sqlc.narg(sell_via)::text[],
    sqlc.narg(provider_psp_id)::uuid, sqlc.narg(provider_snapshot)::jsonb, sqlc.narg(billing_interval_months)::int, sqlc.arg(provider_access_default)::boolean,
    sqlc.arg(created_at)::timestamptz, sqlc.arg(updated_at)::timestamptz,
    sqlc.arg(revision)::bigint, sqlc.arg(public_id)::text, sqlc.arg(kind)::text,
    sqlc.narg(meter_key)::text, sqlc.narg(metered_terms)::jsonb,
    sqlc.narg(effective_from)::timestamptz, sqlc.narg(effective_until)::timestamptz, 0
FROM billing.products catalog_product
WHERE catalog_product.merchant_id=sqlc.arg(merchant_id)::uuid
  AND catalog_product.id=sqlc.arg(product_id)::uuid
  AND catalog_product.deleted_at IS NULL
RETURNING prices.*;

-- Reads leave deleted prices out: nothing ever referred to them.

-- name: GetPriceByID :one
SELECT price.* FROM billing.prices price
WHERE price.merchant_id=sqlc.arg(merchant_id)::uuid AND price.id=sqlc.arg(id)::uuid AND price.deleted_at IS NULL;

-- name: ListPricesByIDs :many
SELECT * FROM billing.prices WHERE prices.merchant_id = sqlc.arg(merchant_id)::uuid AND id = ANY(sqlc.arg(ids)::uuid[]) AND deleted_at IS NULL;

-- name: ListPricesWithProductByIDs :many
SELECT sqlc.embed(price), sqlc.embed(prod)
FROM billing.prices price
JOIN billing.products prod ON prod.id = price.product_id
WHERE price.merchant_id = sqlc.arg(merchant_id)::uuid AND prod.merchant_id = sqlc.arg(merchant_id)::uuid AND price.id = ANY(sqlc.arg(ids)::uuid[])
  AND price.deleted_at IS NULL
ORDER BY price.created_at DESC, price.id DESC;

-- All prices for a product, archived included: the catalog apply matches
-- archived rows rather than re-creating them (prices_product_amount_window_key).
-- name: ListPricesByProduct :many
SELECT * FROM billing.prices price
WHERE price.merchant_id = sqlc.arg(merchant_id)::uuid AND price.product_id = $1 AND price.deleted_at IS NULL;

-- name: ListCurrentPricesByProducts :many
SELECT price.* FROM billing.prices price
JOIN billing.products prod ON prod.merchant_id = price.merchant_id AND prod.id = price.product_id
WHERE price.merchant_id = sqlc.arg(merchant_id)::uuid AND price.product_id = ANY(sqlc.arg(product_ids)::uuid[])
  AND price.deleted_at IS NULL AND NOT price.archived
ORDER BY price.amount NULLS LAST, price.id;

-- name: ListActivePricesByProductOrdered :many
SELECT * FROM billing.prices price
WHERE price.merchant_id = sqlc.arg(merchant_id)::uuid AND price.product_id = $1 AND price.kind = 'fixed' AND NOT price.archived
ORDER BY price.amount ASC;

-- name: ListPricesFiltered :many
-- One keyset page, newest first: rows after (after_at, after_id).
SELECT sqlc.embed(price), sqlc.embed(prod)
FROM billing.prices price
JOIN billing.products prod ON prod.merchant_id = price.merchant_id AND prod.id = price.product_id
WHERE price.merchant_id = sqlc.arg(merchant_id)::uuid AND price.deleted_at IS NULL
  AND (sqlc.narg(archived)::boolean IS NULL OR price.archived = sqlc.narg(archived)::boolean)
  AND (sqlc.narg(currency)::text IS NULL OR price.currency = sqlc.narg(currency)::text)
  AND (sqlc.narg(product_id)::uuid IS NULL OR price.product_id = sqlc.narg(product_id)::uuid)
  AND (sqlc.narg(product_key)::text IS NULL OR prod.key = sqlc.narg(product_key)::text)
  AND (sqlc.narg(key)::text IS NULL OR price.key = sqlc.narg(key)::text)
  AND (sqlc.narg(kind)::text IS NULL OR price.kind = sqlc.narg(kind)::text)
  AND (sqlc.narg(recurring)::boolean IS NULL OR
       (price.kind = 'fixed' AND (price.billing_interval_hours IS NOT NULL OR price.billing_interval_months IS NOT NULL) = sqlc.narg(recurring)::boolean))
  AND (sqlc.narg(effective_at)::timestamptz IS NULL OR (
       (price.effective_from IS NULL OR price.effective_from <= sqlc.narg(effective_at)::timestamptz)
       AND (price.effective_until IS NULL OR price.effective_until > sqlc.narg(effective_at)::timestamptz)
  ))
  AND (sqlc.narg(after_at)::timestamptz IS NULL OR (price.created_at, price.id) < (sqlc.narg(after_at)::timestamptz, sqlc.narg(after_id)::uuid))
ORDER BY price.created_at DESC, price.id DESC
LIMIT sqlc.arg(fetch_limit)::int;

-- name: GetPriceByNMIPlan :one
SELECT price.* FROM billing.prices price
JOIN billing.price_psp_bindings binding ON binding.merchant_id = price.merchant_id AND binding.price_id = price.id
JOIN billing.psps psp ON psp.merchant_id = binding.merchant_id AND psp.id = binding.psp_id
WHERE binding.merchant_id = sqlc.arg(merchant_id)::uuid AND binding.psp_id = sqlc.arg(psp_id)::uuid
  AND psp.rail = sqlc.arg(rail)::text AND binding.plan_id = sqlc.arg(plan_id)::text;

-- name: GetPriceWithProductByCCBillPriceID :many
SELECT sqlc.embed(price), sqlc.embed(prod)
FROM billing.prices price
JOIN billing.products prod ON prod.id = price.product_id AND prod.merchant_id = price.merchant_id
JOIN billing.price_psp_bindings binding ON binding.merchant_id = price.merchant_id AND binding.price_id = price.id
JOIN billing.psps psp ON psp.merchant_id = binding.merchant_id AND psp.id = binding.psp_id
WHERE binding.merchant_id = sqlc.arg(merchant_id)::uuid AND binding.psp_id = sqlc.arg(psp_id)::uuid
  AND psp.rail = 'ccbill'
  AND ((sqlc.arg(object_kind)::text = 'flex' AND binding.flex_id = sqlc.arg(ccbill_price_id)::text) OR (sqlc.arg(object_kind)::text = 'recurring_billing_option' AND binding.recurring_billing_option_id = sqlc.arg(ccbill_price_id)::text));

-- name: GetPriceWithProductByStripePriceID :one
SELECT sqlc.embed(price), sqlc.embed(prod)
FROM billing.prices price
JOIN billing.products prod ON prod.id = price.product_id AND prod.merchant_id = price.merchant_id
JOIN billing.price_psp_bindings binding ON binding.merchant_id = price.merchant_id AND binding.price_id = price.id
JOIN billing.psps psp ON psp.merchant_id = binding.merchant_id AND psp.id = binding.psp_id
WHERE binding.merchant_id = sqlc.arg(merchant_id)::uuid AND binding.psp_id = sqlc.arg(psp_id)::uuid
  AND psp.rail = 'stripe' AND binding.price_ref = sqlc.arg(stripe_price_id)::text;

-- A price's money and identity columns are immutable: a reprice creates a new
-- row and archives the old. Only archived and sell_via are settable, each by
-- its own narrow query.

-- name: UpdatePriceStatus :one
-- A moved flag is an edit of the version; an equal write moves only
-- updated_at.
WITH prior AS (
    SELECT archived FROM billing.prices WHERE merchant_id=sqlc.arg(merchant_id)::uuid AND id=sqlc.arg(id)::uuid FOR UPDATE
)
UPDATE billing.prices AS price SET
    archived=sqlc.arg(archived)::boolean, updated_at=now(),
    edits=price.edits + (prior.archived IS DISTINCT FROM sqlc.arg(archived)::boolean)::int
FROM prior
WHERE price.merchant_id=sqlc.arg(merchant_id)::uuid AND price.id=sqlc.arg(id)::uuid
RETURNING (prior.archived AND NOT price.archived AND price.kind = 'metered')::boolean AS reactivated, price.product_id, price.key;

-- name: GetUsagePriceReactivationOrder :one
-- A reactivation follows every revision and edit already made to its key.
SELECT max(revision)::bigint AS after_revision, sum(edits)::bigint AS key_edits
FROM billing.prices
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND product_id = sqlc.arg(product_id)::uuid AND key = sqlc.arg(key)::text;

-- name: AddUsagePriceReactivation :exec
INSERT INTO billing.usage_price_reactivations (merchant_id, id, price_id, after_revision, key_edits)
VALUES (sqlc.arg(merchant_id), sqlc.arg(id), sqlc.arg(price_id), sqlc.arg(after_revision), sqlc.arg(key_edits));

-- name: UpdatePriceSellVia :execrows
-- Moved methods are an edit of the version; an equal write moves only
-- updated_at.
WITH prior AS (
    SELECT sell_via FROM billing.prices WHERE merchant_id=sqlc.arg(merchant_id)::uuid AND id=sqlc.arg(id)::uuid FOR UPDATE
)
UPDATE billing.prices AS price SET
    sell_via=sqlc.narg(sell_via)::text[], updated_at=now(),
    edits=price.edits + (prior.sell_via IS DISTINCT FROM sqlc.narg(sell_via)::text[])::int
FROM prior
WHERE price.merchant_id=sqlc.arg(merchant_id)::uuid AND price.id=sqlc.arg(id)::uuid AND price.kind = 'fixed' AND NOT price.provider_owned;

-- name: SetPriceEffectiveUntil :execrows
WITH prior AS (
    SELECT effective_until FROM billing.prices
    WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid
    FOR UPDATE
)
UPDATE billing.prices AS price SET
    effective_until = sqlc.narg(effective_until)::timestamptz,
    updated_at = now(),
    edits = price.edits + (prior.effective_until IS DISTINCT FROM sqlc.narg(effective_until)::timestamptz)::int
FROM prior
WHERE price.merchant_id = sqlc.arg(merchant_id)::uuid
  AND price.id = sqlc.arg(id)::uuid
  AND price.kind = 'metered';

-- name: GetCurrentPriceByKey :one
SELECT * FROM billing.prices
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND product_id = sqlc.arg(product_id)::uuid AND key = sqlc.arg(key)::text AND NOT archived
  AND (effective_from IS NULL OR effective_from <= now())
  AND (effective_until IS NULL OR effective_until > now())
ORDER BY effective_from DESC NULLS LAST, revision DESC, id DESC
LIMIT 1;

-- name: ListActivePricesByKey :many
SELECT * FROM billing.prices
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND product_id = sqlc.arg(product_id)::uuid AND key = sqlc.arg(key)::text AND NOT archived
ORDER BY effective_from ASC NULLS FIRST, revision ASC, id ASC;

-- name: GetCurrentPriceByProductKey :one
SELECT price.* FROM billing.prices price
JOIN billing.products product ON product.merchant_id = price.merchant_id AND product.id = price.product_id
WHERE price.merchant_id = sqlc.arg(merchant_id)::uuid AND product.key = sqlc.arg(product_key)::text
  AND price.key = sqlc.arg(key)::text AND price.kind = 'fixed' AND NOT price.archived;

-- All rows (archived + current) ever pointed at by this key — the version chain.
-- name: ListPriceChainByKey :many
SELECT * FROM billing.prices
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND product_id = sqlc.arg(product_id)::uuid AND key = sqlc.arg(key)::text AND deleted_at IS NULL
ORDER BY created_at ASC;

-- The archived members of a key's chain: its prior versions.
-- name: ListPriorVersionsByKey :many
SELECT * FROM billing.prices
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND product_id = sqlc.arg(product_id)::uuid AND key = sqlc.arg(key)::text AND archived AND deleted_at IS NULL
ORDER BY created_at ASC;

-- name: GetPriceByTerms :one
SELECT * FROM billing.prices
WHERE merchant_id=sqlc.arg(merchant_id)::uuid AND product_id=sqlc.arg(product_id)::uuid AND key=sqlc.arg(key)::text
  AND kind = 'fixed' AND amount=sqlc.arg(amount)::bigint AND currency=sqlc.arg(currency)::text
  AND access_duration_hours IS NOT DISTINCT FROM sqlc.narg(access_duration_hours)::int
  AND billing_interval_hours IS NOT DISTINCT FROM sqlc.narg(billing_interval_hours)::int
  AND billing_interval_months IS NOT DISTINCT FROM sqlc.narg(billing_interval_months)::int
  AND customer_amount IS NOT DISTINCT FROM sqlc.narg(customer_amount)::jsonb
  AND quantity IS NOT DISTINCT FROM sqlc.narg(quantity)::jsonb;

-- name: GetMeteredPriceByTerms :one
SELECT * FROM billing.prices
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND product_id = sqlc.arg(product_id)::uuid
  AND key = sqlc.arg(key)::text AND kind = 'metered'
  AND meter_key = sqlc.arg(meter_key)::text AND currency IS NOT DISTINCT FROM sqlc.narg(currency)::text
  AND metered_terms = sqlc.arg(metered_terms)::jsonb
  AND effective_from IS NOT DISTINCT FROM sqlc.narg(effective_from)::timestamptz;

-- name: ListActivePricesForMeter :many
SELECT * FROM billing.prices
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND meter_key = sqlc.arg(meter_key)::text
  AND kind = 'metered' AND NOT archived
ORDER BY id;

-- Private identity resolution deliberately includes retained tombstones.
-- Public catalog reads resolve first, then use the ordinary visible-row reads.
-- name: LookupPriceStorageID :one
SELECT id FROM billing.prices WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND public_id = sqlc.arg(public_id)::text
  AND sha256(public_id::bytea) = sha256(sqlc.arg(public_id)::text::bytea);

-- name: ListPriceReferences :many
SELECT id, public_id FROM billing.prices WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = ANY(sqlc.arg(ids)::uuid[]);

-- name: ListPriceStorageIDs :many
-- Canonical IDs identify at most one row per merchant. Make the input-sized
-- result bound explicit, including empty/NULL batches, without a text-key cap.
SELECT id, public_id FROM billing.prices
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND public_id = ANY(sqlc.arg(ids)::text[])
  AND sha256(public_id::bytea) IN (SELECT sha256(id::bytea) FROM unnest(sqlc.arg(ids)::text[]) AS id)
LIMIT COALESCE(cardinality(sqlc.arg(ids)::text[]), 0);

-- name: RevivePrice :execrows
-- Declaring a deleted price's terms again revives its row (the id is the
-- terms').
UPDATE billing.prices AS price SET archived = sqlc.arg(archived)::boolean, deleted_at = NULL, updated_at = now(), edits = price.edits + 1
WHERE price.merchant_id = sqlc.arg(merchant_id)::uuid AND price.id = sqlc.arg(id)::uuid AND price.deleted_at IS NOT NULL;

-- name: ListProductPriceIDs :many
-- Every version of every key of a product, archived included.
SELECT id FROM billing.prices
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND product_id = sqlc.arg(product_id)::uuid AND deleted_at IS NULL;

-- name: PricesHoldReferences :one
-- Whether a record refers to any of the prices: a purchase line,
-- a subscription, a purchase, a price migration, a scheduled change, a
-- provider write, a PSP link, a PSP import's price pick or a stored metered price.
SELECT (
    EXISTS (SELECT 1 FROM billing.prices WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = ANY(sqlc.arg(price_ids)::uuid[]) AND kind = 'metered')
    OR EXISTS (SELECT 1 FROM billing.invoice_lines WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND price_id = ANY(sqlc.arg(price_ids)::uuid[]))
    OR EXISTS (SELECT 1 FROM billing.subscriptions WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND price_id = ANY(sqlc.arg(price_ids)::uuid[]))
    OR EXISTS (SELECT 1 FROM billing.subscription_items WHERE merchant_id = sqlc.arg(merchant_id)::uuid
        AND (price_id = ANY(sqlc.arg(price_ids)::uuid[]) OR pending_price_id = ANY(sqlc.arg(price_ids)::uuid[])))
    OR EXISTS (SELECT 1 FROM billing.price_migrations WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND from_price_id = ANY(sqlc.arg(price_ids)::uuid[]))
    OR EXISTS (SELECT 1 FROM billing.price_migrations WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND to_price_id = ANY(sqlc.arg(price_ids)::uuid[]))
    OR EXISTS (SELECT 1 FROM billing.subscription_changes WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND kind = 'pending_change'
        AND (to_price_id = ANY(sqlc.arg(price_ids)::uuid[]) OR from_price_id = ANY(sqlc.arg(price_ids)::uuid[])))
    OR EXISTS (SELECT 1 FROM billing.actions WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND price_id = ANY(sqlc.arg(price_ids)::uuid[]))
    OR EXISTS (SELECT 1 FROM billing.price_psp_bindings WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND price_id = ANY(sqlc.arg(price_ids)::uuid[]))
    OR EXISTS (SELECT 1 FROM billing.import_records WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND manual_price_id = ANY(sqlc.arg(price_ids)::uuid[]))
)::boolean AS referenced;

-- name: DeleteProductPrices :exec
-- A deleted product's prices go with it; deleted is always archived.
UPDATE billing.prices SET archived = true, deleted_at = now(), updated_at = now(), edits = edits + 1
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND product_id = sqlc.arg(product_id)::uuid AND deleted_at IS NULL;
