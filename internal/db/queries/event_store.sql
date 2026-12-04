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
-- The active metered prices each merchant keeps, dormant on a deployment
-- without an event store; meters and limits serve consumptions without one.
SELECT merchant_id, count(*)::bigint AS objects
FROM billing.prices WHERE kind = 'metered' AND NOT archived AND deleted_at IS NULL
GROUP BY merchant_id
ORDER BY merchant_id;

-- name: LockEventStore :one
-- The attached store's identity, locked against another attach.
SELECT event_store_id::uuid AS store_id FROM billing.book_identity WHERE singleton AND event_store_id IS NOT NULL FOR UPDATE;

-- name: ReattachEventStore :exec
-- An operator attaches another store: its identity replaces the recorded one.
UPDATE billing.book_identity SET event_store_id = sqlc.arg(store_id)::uuid, event_store_attached_at = sqlc.arg(now)::timestamptz WHERE singleton;

-- name: CountMerchantUsageCatalog :one
-- One merchant's dormant metered prices.
SELECT count(*)::bigint AS metered_prices FROM billing.prices
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND kind = 'metered' AND NOT archived AND deleted_at IS NULL;

-- name: EventStoreRecorded :one
-- Whether the database ever recorded an event store: only then can usage
-- have been stored.
SELECT EXISTS (SELECT 1 FROM billing.book_identity WHERE singleton AND event_store_id IS NOT NULL)::boolean AS recorded;
