-- The event store's identity lives on billing.book_identity: deployment-global,
-- no merchant scope.

-- name: AttachEventStore :one
-- Records the store's identity on first attach and answers the one recorded;
-- none while another attach this statement waited on is not yet visible.
WITH recorded AS (
    UPDATE billing.book_identity SET event_store_id = sqlc.arg(store_id)::uuid, event_store_attached_at = now()
    WHERE singleton AND event_store_id IS NULL
    RETURNING event_store_id
)
SELECT event_store_id::uuid AS store_id FROM recorded
UNION ALL
SELECT b.event_store_id::uuid FROM billing.book_identity b
WHERE b.singleton AND b.event_store_id IS NOT NULL AND NOT EXISTS (SELECT 1 FROM recorded);

-- name: ListUsageCatalogObjects :many
-- The meters, product limits and active metered prices each merchant keeps,
-- dormant on a deployment without an event store.
SELECT o.merchant_id, o.kind, count(*)::bigint AS objects
FROM (
    SELECT merchant_id, 'meters'::text AS kind FROM billing.catalog_meters
    UNION ALL SELECT merchant_id, 'limits'::text FROM billing.catalog_product_limits
    UNION ALL SELECT merchant_id, 'metered_prices'::text FROM billing.prices WHERE kind = 'metered' AND NOT archived AND deleted_at IS NULL
) o
GROUP BY o.merchant_id, o.kind
ORDER BY o.merchant_id, o.kind;

-- name: LockEventStore :one
-- The attached store's identity, locked against another attach.
SELECT event_store_id::uuid AS store_id FROM billing.book_identity WHERE singleton AND event_store_id IS NOT NULL FOR UPDATE;

-- name: ReattachEventStore :exec
-- An operator attaches another store: its identity replaces the recorded one.
UPDATE billing.book_identity SET event_store_id = sqlc.arg(store_id)::uuid, event_store_attached_at = sqlc.arg(now)::timestamptz WHERE singleton;

-- name: CountMerchantUsageCatalog :one
-- One merchant's dormant usage catalog.
SELECT (SELECT count(*) FROM billing.catalog_meters m WHERE m.merchant_id = sqlc.arg(merchant_id)::uuid)::bigint AS meters,
       (SELECT count(*) FROM billing.catalog_product_limits l WHERE l.merchant_id = sqlc.arg(merchant_id)::uuid)::bigint AS limits;
