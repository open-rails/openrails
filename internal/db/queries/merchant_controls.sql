-- name: GetMerchantControls :one
-- A merchant's controls (writes readonly, rebills held and destructive
-- actions disarmed when it has no row) and whether this database is the one
-- the billing book was armed in.
SELECT
    COALESCE(c.writes, 'readonly')::text AS writes,
    COALESCE(c.rebills_held, true)::boolean AS rebills_held,
    COALESCE(c.destructive_armed, false)::boolean AS destructive_armed,
    c.first_pull_completed_at,
    c.changed_by,
    c.reason,
    c.changed_at,
    EXISTS (SELECT 1 FROM billing.book_identity b, pg_control_system() s, pg_database d
        WHERE b.singleton AND b.system_identifier = s.system_identifier::text
          AND d.datname = current_database() AND b.database_oid = d.oid
          AND b.schema_oid = (SELECT c.relnamespace FROM pg_class c WHERE c.oid = 'billing.book_identity'::regclass))::boolean AS book_armed
FROM (SELECT 1) AS one
LEFT JOIN billing.merchant_controls c ON c.merchant_id = sqlc.arg(merchant_id)::uuid;

-- name: LockMerchantControls :exec
-- Serializes one merchant's control changes, so each records what it changed.
SELECT pg_advisory_xact_lock(hashtextextended('openrails.merchant_controls:' || sqlc.arg(merchant_id)::uuid::text, 0));

-- name: SetMerchantControls :exec
INSERT INTO billing.merchant_controls (merchant_id, writes, rebills_held, destructive_armed, changed_by, reason, changed_at)
VALUES (sqlc.arg(merchant_id)::uuid, sqlc.arg(writes)::text, sqlc.arg(rebills_held)::boolean, sqlc.arg(destructive_armed)::boolean,
    sqlc.arg(changed_by)::text, sqlc.arg(reason)::text, sqlc.arg(changed_at)::timestamptz)
ON CONFLICT (merchant_id) DO UPDATE SET
    writes = EXCLUDED.writes,
    rebills_held = EXCLUDED.rebills_held,
    destructive_armed = EXCLUDED.destructive_armed,
    changed_by = EXCLUDED.changed_by,
    reason = EXCLUDED.reason,
    changed_at = EXCLUDED.changed_at;

-- name: RecordFirstPullCompleted :exec
-- Stamped by the first completed pull, so an operator can see the merchant
-- has been surveyed and its findings are ready to review. Never overwritten;
-- the controls are left as they are (a merchant without a row keeps the
-- defaults).
INSERT INTO billing.merchant_controls (merchant_id, writes, rebills_held, destructive_armed, first_pull_completed_at)
VALUES (sqlc.arg(merchant_id)::uuid, 'readonly', true, false, sqlc.arg(completed_at)::timestamptz)
ON CONFLICT (merchant_id) DO UPDATE SET
    first_pull_completed_at = COALESCE(billing.merchant_controls.first_pull_completed_at, EXCLUDED.first_pull_completed_at);

-- name: ListMerchantControls :many
-- CROSS-MERCHANT: every merchant in the directory with its controls, by name.
SELECT m.id AS merchant_id, m.slug,
    COALESCE(c.writes, 'readonly')::text AS writes,
    COALESCE(c.rebills_held, true)::boolean AS rebills_held,
    COALESCE(c.destructive_armed, false)::boolean AS destructive_armed,
    c.first_pull_completed_at,
    c.changed_by,
    c.reason,
    c.changed_at
FROM billing.merchants m
LEFT JOIN billing.merchant_controls c ON c.merchant_id = m.id
WHERE m.deleted_at IS NULL
ORDER BY m.slug;

-- name: GetBookArmed :one
-- Whether this cluster, database and schema are the ones the book was armed in.
SELECT EXISTS (SELECT 1 FROM billing.book_identity b, pg_control_system() s, pg_database d
        WHERE b.singleton AND b.system_identifier = s.system_identifier::text
          AND d.datname = current_database() AND b.database_oid = d.oid
          AND b.schema_oid = (SELECT c.relnamespace FROM pg_class c WHERE c.oid = 'billing.book_identity'::regclass))::boolean AS book_armed;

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
