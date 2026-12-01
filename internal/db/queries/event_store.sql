-- billing.event_store: deployment-global, no merchant scope.

-- name: AttachEventStore :one
-- Records the store's identity on first attach and answers the one recorded.
WITH recorded AS (
    INSERT INTO billing.event_store (singleton, store_id)
    VALUES (true, sqlc.arg(store_id)::uuid)
    ON CONFLICT (singleton) DO NOTHING
    RETURNING store_id
)
SELECT store_id FROM recorded
UNION ALL
SELECT e.store_id FROM billing.event_store e WHERE e.singleton AND NOT EXISTS (SELECT 1 FROM recorded);

-- name: ListUsageCatalogObjects :many
-- The meters, limits, active metered prices and product limits each merchant keeps,
-- dormant on a deployment without an event store.
SELECT o.merchant_id, o.kind, count(*)::bigint AS objects
FROM (
    SELECT merchant_id, 'meters'::text AS kind FROM billing.catalog_meters
    UNION ALL SELECT merchant_id, 'limits'::text FROM billing.catalog_limits
    UNION ALL SELECT merchant_id, 'metered_prices'::text FROM billing.prices WHERE kind = 'metered' AND NOT archived
    UNION ALL SELECT merchant_id, 'product_limits'::text FROM billing.catalog_product_limits
) o
GROUP BY o.merchant_id, o.kind
ORDER BY o.merchant_id, o.kind;

-- name: LockEventStore :one
-- The attached store's identity, locked against another attach.
SELECT store_id FROM billing.event_store WHERE singleton FOR UPDATE;

-- name: ReattachEventStore :exec
-- An operator attaches another store: its identity replaces the recorded one.
UPDATE billing.event_store SET store_id = sqlc.arg(store_id)::uuid, attached_at = sqlc.arg(now)::timestamptz WHERE singleton;

-- name: CountMerchantUsageCatalog :one
-- One merchant's dormant usage catalog.
SELECT (SELECT count(*) FROM billing.catalog_meters m WHERE m.merchant_id = sqlc.arg(merchant_id)::uuid)::bigint AS meters,
       (SELECT count(*) FROM billing.catalog_limits l WHERE l.merchant_id = sqlc.arg(merchant_id)::uuid)::bigint AS limits;
