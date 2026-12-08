-- name: GetMerchantControls :one
-- A merchant's controls, its last recorded change of them, whether this
-- database is the one the billing book was armed in, and what the live
-- replicas disagree on that the merchant's provider writes depend on ('' when
-- they agree): its configuration, Redis, the event store. Their versions may
-- differ (replicaset.Check reports it): a kind one does not know waits for
-- one that does. The last change is the one written last: a merchant's control
-- changes serialize and their ids are the database's time-ordered uuidv7,
-- while occurred_at is each writer's own clock (a CLI's wall clock, an
-- engine's). A replica is live seen within a minute; a value counts once
-- reported for 5 minutes, which a rolling deploy or a Redis flush settles
-- within (replicaset.Live, replicaset.Settle).
SELECT m.writes, m.destructive_armed, m.first_pull_completed_at,
    l.changes #>> '{fields,changed_by,after}' AS changed_by, l.reason, l.occurred_at AS changed_at,
    EXISTS (SELECT 1 FROM billing.book_identity b, pg_control_system() s, pg_database d
        WHERE b.singleton AND b.system_identifier = s.system_identifier::text
          AND d.datname = current_database() AND b.database_oid = d.oid
          AND b.schema_oid = (SELECT c.relnamespace FROM pg_class c WHERE c.oid = 'billing.book_identity'::regclass))::boolean AS book_armed,
    (SELECT concat_ws(', ',
        CASE WHEN count(DISTINCT r.redis) FILTER (WHERE r.redis_since <= now() - interval '5 minutes') > 1 THEN 'Redis' END,
        CASE WHEN count(DISTINCT r.event_store) FILTER (WHERE r.started_at <= now() - interval '5 minutes') > 1 THEN 'event store' END,
        CASE WHEN count(DISTINCT CASE WHEN m.environment = 'test'
            THEN coalesce(r.merchant_configs ->> (m.slug || ':test'), r.merchant_configs ->> m.slug, r.merchant_config_default)
            ELSE coalesce(r.merchant_configs ->> m.slug, r.merchant_config_default) END) FILTER (WHERE r.started_at <= now() - interval '5 minutes') > 1 THEN 'merchant configuration' END)
     FROM billing.replicas r WHERE r.seen_at > now() - interval '1 minute')::text AS replicas_disagree
FROM billing.merchants m
LEFT JOIN billing.merchant_config_changes l ON l.merchant_id = m.id AND l.id = (
    SELECT e.id FROM billing.merchant_config_changes e
    WHERE e.merchant_id = m.id AND e.object_type = 'controls' AND e.object_id = m.id::text
    ORDER BY e.id DESC LIMIT 1)
WHERE m.id = sqlc.arg(merchant_id)::uuid;

-- name: LockMerchantControls :exec
-- Serializes one merchant's control changes, so each records what it changed.
SELECT pg_advisory_xact_lock(hashtextextended('openrails.merchant_controls:' || sqlc.arg(merchant_id)::uuid::text, 0));

-- name: SetMerchantControls :exec
UPDATE billing.merchants SET writes = sqlc.arg(writes)::text,
    destructive_armed = sqlc.arg(destructive_armed)::boolean
WHERE id = sqlc.arg(merchant_id)::uuid;

-- name: RecordFirstPullCompleted :exec
-- Stamped by the first completed pull, so an operator can see the merchant
-- has been surveyed and its findings are ready to review. Never overwritten.
UPDATE billing.merchants SET first_pull_completed_at = sqlc.arg(completed_at)::timestamptz
WHERE id = sqlc.arg(merchant_id)::uuid AND first_pull_completed_at IS NULL;

-- name: ListMerchantControls :many
-- CROSS-MERCHANT: every merchant in the directory with its controls and their
-- last recorded change (written last, as GetMerchantControls), by name.
SELECT m.id AS merchant_id, m.slug, m.writes, m.destructive_armed, m.first_pull_completed_at,
    l.changes #>> '{fields,changed_by,after}' AS changed_by, l.reason, l.occurred_at AS changed_at
FROM billing.merchants m
LEFT JOIN billing.merchant_config_changes l ON l.merchant_id = m.id AND l.id = (
    SELECT e.id FROM billing.merchant_config_changes e
    WHERE e.merchant_id = m.id AND e.object_type = 'controls' AND e.object_id = m.id::text
    ORDER BY e.id DESC LIMIT 1)
WHERE m.deleted_at IS NULL
ORDER BY m.slug;

-- name: GetBookArmed :one
-- Whether this cluster, database and schema are the ones the book was armed in.
SELECT EXISTS (SELECT 1 FROM billing.book_identity b, pg_control_system() s, pg_database d
        WHERE b.singleton AND b.system_identifier = s.system_identifier::text
          AND d.datname = current_database() AND b.database_oid = d.oid
          AND b.schema_oid = (SELECT c.relnamespace FROM pg_class c WHERE c.oid = 'billing.book_identity'::regclass))::boolean AS book_armed;

-- name: GetBookLocation :one
-- The cluster, database and schema this connection's book is in, as
-- book_identity pins them: a copy's differ.
SELECT s.system_identifier::text AS system_identifier, d.oid::bigint AS database_oid,
    c.relnamespace::bigint AS schema_oid
FROM pg_control_system() s, pg_database d, pg_class c
WHERE d.datname = current_database() AND c.oid = 'billing.book_identity'::regclass;

-- name: ArmBook :exec
-- Records this cluster, database and schema as the book's one live copy.
INSERT INTO billing.book_identity (singleton, system_identifier, database_oid, schema_oid, armed_by, armed_at)
SELECT true, s.system_identifier::text, d.oid, c.relnamespace, sqlc.arg(armed_by)::text, sqlc.arg(armed_at)::timestamptz
FROM pg_control_system() s, pg_database d, pg_class c
WHERE d.datname = current_database() AND c.oid = 'billing.book_identity'::regclass
ON CONFLICT (singleton) DO UPDATE SET
    system_identifier = EXCLUDED.system_identifier,
    database_oid = EXCLUDED.database_oid,
    schema_oid = EXCLUDED.schema_oid,
    armed_by = EXCLUDED.armed_by,
    armed_at = EXCLUDED.armed_at;

-- name: GetBookTag :one
SELECT book_id, tagging_started_at FROM billing.book_identity WHERE singleton;
