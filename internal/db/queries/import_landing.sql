-- name: LandImportedSubscriptions :many
-- A book's new subscriptions, in its order: unverified awaiting their
-- provider's read with no start or period, or canceled as their source ended
-- them. One a unique key refuses is left out, its id not returned.
INSERT INTO billing.subscriptions (
    id, merchant_id, customer_id, product_id, price_id,
    access_duration_hours_snapshot, provider_access_default_snapshot, status,
    ended_at, rail, rail_subscription_id, cancel_feedback, cancel_type, canceled_at,
    psp_id, collection_policy
) SELECT
    r.id, sqlc.arg(merchant_id)::uuid, r.customer_id, r.product_id, r.price_id,
    r.access_duration_hours_snapshot, r.provider_access_default_snapshot, r.status,
    r.ended_at, r.rail, r.rail_subscription_id, r.cancel_feedback, r.cancel_type, r.canceled_at,
    r.psp_id, r.collection_policy
FROM jsonb_to_recordset(sqlc.arg(rows)::jsonb) AS r(ord int, id uuid, customer_id uuid, product_id uuid, price_id uuid,
    access_duration_hours_snapshot int, provider_access_default_snapshot boolean, status text, ended_at timestamptz,
    rail text, rail_subscription_id text, cancel_feedback text, cancel_type text, canceled_at timestamptz,
    psp_id uuid, collection_policy text)
ORDER BY r.ord
ON CONFLICT DO NOTHING
RETURNING id;

-- name: EndUnreadSubscriptions :many
-- An end a book records on subscriptions no read of their provider has
-- settled: they end as their source ended them.
UPDATE billing.subscriptions s
SET status = 'canceled', ended_at = e.ended_at, canceled_at = e.canceled_at, cancel_type = e.cancel_type,
    cancel_feedback = e.cancel_feedback, lifecycle_rev = s.lifecycle_rev + 1, updated_at = now()
FROM jsonb_to_recordset(sqlc.arg(rows)::jsonb) AS e(id uuid, ended_at timestamptz, canceled_at timestamptz, cancel_type text, cancel_feedback text)
WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid AND s.id = e.id AND s.status = 'unverified'
  AND s.provider_read_at IS NULL AND s.deleted_at IS NULL
RETURNING s.id;

-- name: DateImportedCancellations :exec
-- The cancel decisions those ends recorded are dated as their source dated
-- them, else undated since the end was recorded.
UPDATE billing.subscription_cancellations c
SET decided_at = s.canceled_at, first_seen_at = CASE WHEN s.canceled_at IS NULL THEN COALESCE(c.first_seen_at, c.decided_at) END
FROM billing.subscriptions s
WHERE c.merchant_id = sqlc.arg(merchant_id)::uuid AND c.subscription_id = ANY(sqlc.arg(subscription_ids)::uuid[]) AND c.reversed_at IS NULL
  AND s.merchant_id = c.merchant_id AND s.id = c.subscription_id;

-- name: FillImportedCancels :many
-- What a book owns of ended subscriptions: why they ended, the customer's
-- feedback and when the cancel was decided, as the book records them; and,
-- on a row no read of its provider has settled, when it ended. A decision
-- never lands after the end.
WITH e AS (
    SELECT id, ended_at, canceled_at, cancel_type, cancel_feedback
    FROM jsonb_to_recordset(sqlc.arg(rows)::jsonb) AS e(id uuid, ended_at timestamptz, canceled_at timestamptz, cancel_type text, cancel_feedback text)
), ended AS (
    SELECT s.id, e.cancel_type, e.cancel_feedback, e.canceled_at,
        CASE WHEN s.provider_read_at IS NULL AND e.ended_at IS NOT NULL AND e.ended_at >= COALESCE(e.canceled_at, s.canceled_at, e.ended_at)
            THEN e.ended_at ELSE s.ended_at END AS ended_at
    FROM billing.subscriptions s JOIN e ON e.id = s.id
    WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid AND s.status = 'canceled' AND s.deleted_at IS NULL
), n AS (
    SELECT s.id,
        CASE WHEN x.cancel_type <> '' THEN x.cancel_type ELSE s.cancel_type END AS cancel_type,
        CASE WHEN x.cancel_feedback <> '' THEN x.cancel_feedback ELSE s.cancel_feedback END AS cancel_feedback,
        x.ended_at,
        CASE WHEN x.canceled_at IS NOT NULL AND x.canceled_at <= COALESCE(x.ended_at, x.canceled_at) THEN x.canceled_at ELSE s.canceled_at END AS canceled_at
    FROM billing.subscriptions s JOIN ended x ON x.id = s.id
    WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid
)
UPDATE billing.subscriptions s
SET cancel_type = n.cancel_type, cancel_feedback = n.cancel_feedback, ended_at = n.ended_at, canceled_at = n.canceled_at,
    lifecycle_rev = s.lifecycle_rev + 1, updated_at = now()
FROM n
WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid AND s.id = n.id
  AND ROW(s.cancel_type, s.cancel_feedback, s.ended_at, s.canceled_at) IS DISTINCT FROM ROW(n.cancel_type, n.cancel_feedback, n.ended_at, n.canceled_at)
RETURNING s.id, s.cancel_type;

-- name: ApplyPendingImportEnd :one
-- A read ended a subscription a book had ended while its provider held it
-- live: the book's reason, feedback and decision date apply now.
WITH pending AS (
    UPDATE billing.import_records r SET pending_end = NULL, updated_at = now()
     WHERE r.merchant_id = sqlc.arg(merchant_id)::uuid AND r.object_id = sqlc.arg(id)::uuid AND r.kind = 'subscription'
       AND r.pending_end IS NOT NULL
       AND EXISTS (SELECT 1 FROM billing.subscriptions s WHERE s.merchant_id = r.merchant_id AND s.id = r.object_id AND s.status = 'canceled')
    RETURNING r.pending_end AS e
)
UPDATE billing.subscriptions s
SET cancel_type = COALESCE(NULLIF(p.e->>'cancel_type', ''), s.cancel_type),
    cancel_feedback = COALESCE(NULLIF(p.e->>'cancel_feedback', ''), s.cancel_feedback),
    canceled_at = CASE WHEN (p.e->>'canceled_at')::timestamptz <= COALESCE(s.ended_at, (p.e->>'canceled_at')::timestamptz)
        THEN (p.e->>'canceled_at')::timestamptz ELSE s.canceled_at END,
    lifecycle_rev = s.lifecycle_rev + 1, updated_at = now()
FROM pending p
WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid AND s.id = sqlc.arg(id)::uuid
RETURNING s.cancel_type;

-- name: SetCancellationTypes :exec
-- The open cancel decisions of these subscriptions take their reason.
UPDATE billing.subscription_cancellations c SET cancel_type = s.cancel_type
FROM billing.subscriptions s
WHERE c.merchant_id = sqlc.arg(merchant_id)::uuid AND c.subscription_id = ANY(sqlc.arg(subscription_ids)::uuid[]) AND c.reversed_at IS NULL
  AND s.merchant_id = c.merchant_id AND s.id = c.subscription_id AND c.cancel_type IS DISTINCT FROM s.cancel_type;

-- name: LockImportSubscriptions :many
-- The subscriptions a book changes, locked in id order: a read of their
-- provider lands before or after the book, never between.
SELECT id, status, provider_read_at, ended_at FROM billing.subscriptions
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = ANY(sqlc.arg(ids)::uuid[]) AND deleted_at IS NULL
ORDER BY id
FOR UPDATE;

-- name: GetImportRecordOf :one
-- The book record a subscription landed from.
SELECT * FROM billing.import_records
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND object_id = sqlc.arg(object_id)::uuid AND kind = 'subscription'
FOR UPDATE;

-- name: ResolveImportedSchedule :execrows
-- A subscription a book named only by one of its charges takes the schedule a
-- read found that charge billed.
UPDATE billing.subscriptions SET rail_subscription_id = sqlc.arg(rail_subscription_id)::text, updated_at = now()
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid AND rail_subscription_id IS NULL AND deleted_at IS NULL;

-- name: SetImportScheduleResolved :exec
UPDATE billing.import_records SET state = 'awaiting_read', provider_ref = sqlc.arg(provider_ref)::text, reason = NULL, updated_at = now()
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND object_id = sqlc.arg(object_id)::uuid AND kind = 'subscription' AND state IN ('awaiting_schedule', 'unresolved');

-- name: DateCustomers :exec
-- A customer is created no later than the host's book says (created_at, when
-- given) nor than its first record here: a subscription's start, a payment,
-- a grant or access. It only ever moves earlier.
WITH d AS (
    SELECT id, created_at FROM jsonb_to_recordset(sqlc.arg(rows)::jsonb) AS d(id uuid, created_at timestamptz)
), e AS (
    SELECT d.id, LEAST(d.created_at,
        (SELECT min(COALESCE(s.started_at, s.first_seen_at)) FROM billing.subscriptions s
          WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid AND s.customer_id = d.id AND s.deleted_at IS NULL),
        (SELECT min(p.purchased_at) FROM billing.payments p WHERE p.merchant_id = sqlc.arg(merchant_id)::uuid AND p.customer_id = d.id),
        (SELECT min(g.starts_at) FROM billing.grants g WHERE g.merchant_id = sqlc.arg(merchant_id)::uuid AND g.customer_id = d.id),
        (SELECT min(a.starts_at) FROM billing.product_access a WHERE a.merchant_id = sqlc.arg(merchant_id)::uuid AND a.customer_id = d.id)) AS at
    FROM d
)
UPDATE billing.customers c SET created_at = e.at
FROM e
WHERE c.merchant_id = sqlc.arg(merchant_id)::uuid AND c.id = e.id AND e.at < c.created_at;

-- name: CountImportReads :many
-- How many of each named import's subscriptions still wait for a read of
-- their provider, or for the schedule a charge names.
SELECT i.id AS import_id,
    (SELECT count(*) FROM billing.import_records r WHERE r.merchant_id = i.merchant_id AND r.import_id = i.id
        AND r.state = 'awaiting_read' AND r.kind = 'subscription')::bigint AS awaiting_read,
    (SELECT count(*) FROM billing.import_records r WHERE r.merchant_id = i.merchant_id AND r.import_id = i.id
        AND r.state = 'awaiting_schedule' AND r.kind = 'subscription')::bigint AS awaiting_schedule
FROM billing.imports i
WHERE i.merchant_id = sqlc.arg(merchant_id)::uuid AND i.id = ANY(sqlc.arg(ids)::uuid[]);

-- name: ListImportsOfSubscriptions :many
-- The imports the named subscriptions landed from.
SELECT DISTINCT r.import_id FROM billing.import_records r
WHERE r.merchant_id = sqlc.arg(merchant_id)::uuid AND r.kind = 'subscription' AND r.object_id = ANY(sqlc.arg(ids)::uuid[]);

-- name: ImportAwaitsReads :one
-- Whether any of the import's subscriptions still waits for a read.
SELECT EXISTS (SELECT 1 FROM billing.import_records r WHERE r.merchant_id = sqlc.arg(merchant_id)::uuid
    AND r.import_id = sqlc.arg(import_id)::uuid AND r.state IN ('awaiting_read', 'awaiting_schedule') AND r.kind = 'subscription')::boolean AS awaits;

-- name: LandBookContacts :many
-- What a host's book says of its customers' contacts, dated its as_of: a new
-- contact at once; a kept one only when the book is no older than it and
-- something changed, never one an erasure cleared (no values, dated). An
-- empty field keeps the kept value. A username another of the merchant's
-- contacts holds is left out, and its customer returned.
WITH b AS (
    SELECT customer_id, email, display_name, user_name
    FROM jsonb_to_recordset(sqlc.arg(rows)::jsonb) AS b(customer_id uuid, email text, display_name text, user_name text)
), taken AS (
    SELECT DISTINCT b.customer_id FROM b
    JOIN billing.customer_contacts o ON o.merchant_id = sqlc.arg(merchant_id)::uuid AND lower(o.user_name) = lower(b.user_name)
     AND o.customer_id <> b.customer_id
    WHERE b.user_name IS NOT NULL
), w AS (
    SELECT b.customer_id, b.email, b.display_name, CASE WHEN t.customer_id IS NULL THEN b.user_name END AS user_name
    FROM b LEFT JOIN taken t ON t.customer_id = b.customer_id
), kept AS (
    UPDATE billing.customer_contacts c
    SET email = COALESCE(w.email, c.email), display_name = COALESCE(w.display_name, c.display_name),
        user_name = COALESCE(w.user_name, c.user_name), directory_updated_at = sqlc.arg(as_of)::timestamptz, updated_at = now()
    FROM w
    WHERE c.merchant_id = sqlc.arg(merchant_id)::uuid AND c.customer_id = w.customer_id
      AND (c.directory_updated_at IS NULL OR c.directory_updated_at <= sqlc.arg(as_of)::timestamptz)
      AND NOT (c.email IS NULL AND c.display_name IS NULL AND c.user_name IS NULL AND c.directory_updated_at IS NOT NULL)
      AND ROW(c.email, c.display_name, c.user_name) IS DISTINCT FROM
          ROW(COALESCE(w.email, c.email), COALESCE(w.display_name, c.display_name), COALESCE(w.user_name, c.user_name))
    RETURNING c.customer_id
), added AS (
    INSERT INTO billing.customer_contacts (merchant_id, customer_id, email, display_name, user_name, directory_updated_at)
    SELECT sqlc.arg(merchant_id)::uuid, w.customer_id, w.email, w.display_name, w.user_name, sqlc.arg(as_of)::timestamptz
    FROM w
    WHERE NOT EXISTS (SELECT 1 FROM billing.customer_contacts c WHERE c.merchant_id = sqlc.arg(merchant_id)::uuid AND c.customer_id = w.customer_id)
    RETURNING customer_id
)
SELECT customer_id FROM taken;

-- name: CountImportCause :one
-- How many of the merchant's imported subscriptions on the PSP share one
-- cause (state and reason), and the first hundred of them.
SELECT count(*)::bigint AS affected,
    COALESCE((SELECT array_agg(x.object_id ORDER BY x.object_id) FROM (
        SELECT c.object_id FROM billing.import_records c
        WHERE c.merchant_id = sqlc.arg(merchant_id)::uuid AND c.psp_id = sqlc.arg(psp_id)::uuid AND c.state = sqlc.arg(state)::text
          AND c.reason = sqlc.arg(reason)::text AND c.kind = 'subscription'
        ORDER BY c.object_id LIMIT 100) x), '{}')::uuid[] AS sample
FROM billing.import_records r
WHERE r.merchant_id = sqlc.arg(merchant_id)::uuid AND r.psp_id = sqlc.arg(psp_id)::uuid AND r.state = sqlc.arg(state)::text
  AND r.reason = sqlc.arg(reason)::text AND r.kind = 'subscription';

-- name: ListOpenImportCauses :many
-- The merchant's open findings of one cause of its imported subscriptions.
SELECT f.finding_type, f.psp_id, f.subject_key, f.evidence FROM billing.reconciliation_findings f
WHERE f.merchant_id = sqlc.arg(merchant_id)::uuid
  AND f.finding_type IN ('import.subscription.unreadable', 'import.subscription.conflict')
  AND f.status IN ('reconcile_required', 'requires_review');

-- name: ListOpenScheduleCauses :many
-- The merchant's open unresolved-schedule causes on one PSP.
SELECT f.subject_key FROM billing.reconciliation_findings f
WHERE f.merchant_id = sqlc.arg(merchant_id)::uuid AND f.finding_type = 'life.schedule.unresolved'
  AND f.subject_key LIKE sqlc.arg(prefix)::text || '%' AND f.status IN ('reconcile_required', 'requires_review');

-- name: ResolveFindingCause :execrows
-- A cause no subject shows any more closes, and its next episode alerts again.
UPDATE billing.reconciliation_findings
   SET status = 'fixed', resolution = 'auto_vanished', resolved_at = now(), notified_at = NULL, notified_severity = NULL, updated_at = now()
 WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND finding_type = sqlc.arg(finding_type)::text
   AND psp_id IS NOT DISTINCT FROM sqlc.narg(psp_id)::uuid AND subject_key = sqlc.arg(subject_key)::text
   AND status IN ('reconcile_required', 'requires_review');
