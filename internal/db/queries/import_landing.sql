-- name: LandImportedSubscriptions :many
-- A book's new subscriptions, in its order, recorded at now: unverified
-- awaiting their provider's read with no start or period, or canceled as
-- their source ended them. One a unique key refuses is left out, its id not
-- returned.
INSERT INTO billing.subscriptions (
    id, merchant_id, customer_id, product_id, price_id,
    access_duration_hours_snapshot, provider_access_default_snapshot, status,
    ended_at, rail, rail_subscription_id, cancel_feedback, cancel_type, canceled_at,
    psp_id, collection_policy, unverified_reason, tier_group, created_at, updated_at
) SELECT
    r.id, sqlc.arg(merchant_id)::uuid, r.customer_id, r.product_id, r.price_id,
    r.access_duration_hours_snapshot, r.provider_access_default_snapshot, r.status,
    r.ended_at, r.rail, r.rail_subscription_id, r.cancel_feedback, r.cancel_type, r.canceled_at,
    r.psp_id, r.collection_policy, CASE WHEN r.status = 'unverified' THEN 'awaiting_provider' END,
    (SELECT p.tier_group FROM billing.products p WHERE p.merchant_id = sqlc.arg(merchant_id)::uuid AND p.id = r.product_id FOR SHARE),
    sqlc.arg(now)::timestamptz, sqlc.arg(now)::timestamptz
FROM jsonb_to_recordset(sqlc.arg(rows)::jsonb) AS r(ord int, id uuid, customer_id uuid, product_id uuid, price_id uuid,
    access_duration_hours_snapshot int, provider_access_default_snapshot boolean, status text, ended_at timestamptz,
    rail text, rail_subscription_id text, cancel_feedback text, cancel_type text, canceled_at timestamptz,
    psp_id uuid, collection_policy text)
ORDER BY r.ord
ON CONFLICT DO NOTHING
RETURNING *;

-- name: EndUnreadSubscriptions :many
-- An end a book records on subscriptions no read of their provider has
-- settled: they end as their source ended them.
UPDATE billing.subscriptions s
SET status = 'canceled', ended_at = e.ended_at, canceled_at = e.canceled_at, cancel_type = e.cancel_type,
    cancel_feedback = e.cancel_feedback, unverified_reason = NULL, lifecycle_rev = s.lifecycle_rev + 1, row_version = s.row_version + 1, updated_at = sqlc.arg(now)::timestamptz,
    tier_group = (SELECT p.tier_group FROM billing.products p WHERE p.merchant_id = s.merchant_id AND p.id = s.product_id FOR SHARE)
FROM jsonb_to_recordset(sqlc.arg(rows)::jsonb) AS e(id uuid, ended_at timestamptz, canceled_at timestamptz, cancel_type text, cancel_feedback text)
WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid AND s.id = e.id AND s.status = 'unverified'
  AND s.provider_read_at IS NULL AND s.deleted_at IS NULL
RETURNING s.*;

-- name: DateImportedCancellations :exec
-- The cancel decisions those ends recorded are dated as their source dated
-- them, else by the earliest evidence: the end, or when it was recorded. A
-- row that landed already ended records its decision here.
WITH dated AS (
    UPDATE billing.subscription_cancellations c
    SET decided_at = COALESCE(s.canceled_at, LEAST(s.ended_at, c.decided_at))
    FROM billing.subscriptions s
    WHERE c.merchant_id = sqlc.arg(merchant_id)::uuid AND c.subscription_id = ANY(sqlc.arg(subscription_ids)::uuid[]) AND c.reversed_at IS NULL
      AND s.merchant_id = c.merchant_id AND s.id = c.subscription_id
    RETURNING c.subscription_id
)
INSERT INTO billing.subscription_cancellations (merchant_id, subscription_id, cancel_type, decided_at)
SELECT s.merchant_id, s.id, s.cancel_type, COALESCE(s.canceled_at, LEAST(s.ended_at, s.updated_at))
FROM billing.subscriptions s
WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid AND s.id = ANY(sqlc.arg(subscription_ids)::uuid[])
  AND s.status = 'canceled' AND s.deleted_at IS NULL
  AND NOT EXISTS (SELECT 1 FROM dated d WHERE d.subscription_id = s.id);

-- name: FillImportedCancels :many
-- What a book owns of ended subscriptions: why they ended, the customer's
-- feedback and when the cancel was decided, as the book records them; and,
-- on a row no read of its provider has settled or dated paid through (an
-- access change), when it ended. A decision never lands after the end. A
-- book older than the row's latest declaration (older) moves no end and, as
-- a pending end would, fills only a reason the row lacks (provider, unknown),
-- missing feedback (the provider-confirmed note is none) and a missing
-- decision date; a chargeback keeps all its own.
WITH book AS (
    SELECT r.id, r.ended_at, r.canceled_at, r.cancel_type, r.cancel_feedback, COALESCE(r.older, false) AS older
    FROM jsonb_to_recordset(sqlc.arg(rows)::jsonb) AS r(id uuid, ended_at timestamptz, canceled_at timestamptz, cancel_type text, cancel_feedback text, older boolean)
), ended AS (
    SELECT s.id, e.cancel_type, e.cancel_feedback, e.canceled_at, e.older,
        CASE WHEN NOT e.older AND s.provider_read_at IS NULL AND e.ended_at IS NOT NULL AND e.ended_at >= COALESCE(e.canceled_at, s.canceled_at, e.ended_at)
                AND NOT EXISTS (SELECT 1 FROM billing.subscription_changes c
                    WHERE c.merchant_id = s.merchant_id AND c.subscription_id = s.id AND c.kind = 'access')
            THEN e.ended_at ELSE s.ended_at END AS ended_at
    FROM billing.subscriptions s JOIN book e ON e.id = s.id
    WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid AND s.status = 'canceled' AND s.deleted_at IS NULL
), n AS (
    SELECT s.id,
        -- A chargeback's end is never another kind's.
        CASE WHEN COALESCE(x.cancel_type, '') = '' OR s.cancel_type = 'chargeback' THEN s.cancel_type
            WHEN NOT x.older THEN x.cancel_type
            WHEN x.cancel_type <> 'unknown' AND (s.cancel_type IS NULL OR s.cancel_type IN ('provider', 'unknown')) THEN x.cancel_type
            ELSE s.cancel_type END AS cancel_type,
        CASE WHEN COALESCE(x.cancel_feedback, '') = '' THEN s.cancel_feedback
            WHEN NOT x.older THEN x.cancel_feedback
            WHEN s.cancel_type IS DISTINCT FROM 'chargeback' AND (s.cancel_feedback IS NULL OR starts_with(s.cancel_feedback, sqlc.arg(note)::text)) THEN x.cancel_feedback
            ELSE s.cancel_feedback END AS cancel_feedback,
        x.ended_at,
        CASE WHEN x.canceled_at IS NULL OR x.canceled_at > COALESCE(x.ended_at, x.canceled_at) THEN s.canceled_at
            WHEN NOT x.older OR s.canceled_at IS NULL AND s.cancel_type IS DISTINCT FROM 'chargeback' THEN x.canceled_at
            ELSE s.canceled_at END AS canceled_at
    FROM billing.subscriptions s JOIN ended x ON x.id = s.id
    WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid
)
UPDATE billing.subscriptions s
SET cancel_type = n.cancel_type, cancel_feedback = n.cancel_feedback, ended_at = n.ended_at, canceled_at = n.canceled_at,
    lifecycle_rev = s.lifecycle_rev + 1, row_version = s.row_version + 1, updated_at = now()
FROM n
WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid AND s.id = n.id
  AND ROW(s.cancel_type, s.cancel_feedback, s.ended_at, s.canceled_at) IS DISTINCT FROM ROW(n.cancel_type, n.cancel_feedback, n.ended_at, n.canceled_at)
RETURNING s.id;

-- name: ApplyPendingImportEnd :many
-- A read ended a subscription a book had ended while its provider held it
-- live, and no other cancel has decided it since (subscriptionlog drops the
-- pending end then). Where the end states no reason (provider, unknown) the
-- book's reason, feedback and decision date apply; where it states one, it
-- keeps it and the book fills only the feedback and date it lacks (the note
-- a provider-confirmed end leaves is no feedback). A chargeback keeps all its
-- own. Either way the ended row's pending end is spent. The end's own write
-- takes it first (SubscriptionRepo.UpdateAt); this settles any end written
-- another way.
WITH prior AS (
    SELECT r.merchant_id, r.id, r.pending_end FROM billing.import_records r
    WHERE r.merchant_id = sqlc.arg(merchant_id)::uuid AND r.object_id = sqlc.arg(id)::uuid AND r.kind = 'subscription'
      AND r.pending_end IS NOT NULL
      AND EXISTS (SELECT 1 FROM billing.subscriptions s WHERE s.merchant_id = r.merchant_id AND s.id = r.object_id AND s.status = 'canceled')
    FOR UPDATE
), pending AS (
    UPDATE billing.import_records r SET pending_end = NULL, updated_at = now()
    FROM prior p
    WHERE r.merchant_id = p.merchant_id AND r.id = p.id
    RETURNING p.pending_end AS e
), book AS (
    SELECT NULLIF(NULLIF(p.e->>'cancel_type', ''), 'unknown') AS cancel_type, NULLIF(p.e->>'cancel_feedback', '') AS cancel_feedback,
        (p.e->>'canceled_at')::timestamptz AS canceled_at,
        s.cancel_type IS NULL OR s.cancel_type IN ('provider', 'unknown') AS unstated
    FROM pending p
    JOIN billing.subscriptions s ON s.merchant_id = sqlc.arg(merchant_id)::uuid AND s.id = sqlc.arg(id)::uuid
)
UPDATE billing.subscriptions s
SET cancel_type = CASE WHEN b.unstated THEN COALESCE(b.cancel_type, s.cancel_type) ELSE s.cancel_type END,
    cancel_feedback = CASE WHEN b.unstated THEN COALESCE(b.cancel_feedback, s.cancel_feedback)
        ELSE COALESCE(CASE WHEN starts_with(s.cancel_feedback, sqlc.arg(note)::text) THEN NULL ELSE s.cancel_feedback END, b.cancel_feedback, s.cancel_feedback) END,
    canceled_at = CASE WHEN (b.unstated OR s.canceled_at IS NULL) AND b.canceled_at <= COALESCE(s.ended_at, b.canceled_at)
        THEN b.canceled_at ELSE s.canceled_at END,
    lifecycle_rev = s.lifecycle_rev + 1, row_version = s.row_version + 1, updated_at = now()
FROM book b
WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid AND s.id = sqlc.arg(id)::uuid
  AND s.cancel_type IS DISTINCT FROM 'chargeback'
RETURNING s.*;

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
FOR NO KEY UPDATE;

-- name: GetImportRecordOf :one
-- The book record a subscription landed from.
SELECT * FROM billing.import_records
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND object_id = sqlc.arg(object_id)::uuid AND kind = 'subscription'
FOR UPDATE;

-- name: ResolveImportedSchedule :many
-- A subscription a book named only by one of its charges takes the schedule a
-- read found that charge billed.
UPDATE billing.subscriptions SET rail_subscription_id = sqlc.arg(rail_subscription_id)::text, row_version = row_version + 1, updated_at = now()
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(id)::uuid AND rail_subscription_id IS NULL AND deleted_at IS NULL
RETURNING *;

-- name: SetImportScheduleResolved :exec
UPDATE billing.import_records SET state = 'awaiting_read', provider_ref = sqlc.arg(provider_ref)::text, reason = NULL, updated_at = now()
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND object_id = sqlc.arg(object_id)::uuid AND kind = 'subscription' AND state IN ('awaiting_schedule', 'unresolved');

-- name: DateCustomers :exec
-- A customer is created no later than the host's book says (created_at, when
-- given) nor than its first record here: a subscription's start, a payment
-- or access. It only ever moves earlier.
WITH d AS (
    SELECT id, created_at FROM jsonb_to_recordset(sqlc.arg(rows)::jsonb) AS d(id uuid, created_at timestamptz)
), e AS (
    SELECT d.id, LEAST(d.created_at,
        (SELECT min(s.started_at) FROM billing.subscriptions s
          WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid AND s.customer_id = d.id AND s.deleted_at IS NULL),
        (SELECT min(p.purchased_at) FROM billing.payments p WHERE p.merchant_id = sqlc.arg(merchant_id)::uuid AND p.customer_id = d.id),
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
    JOIN billing.customers o ON o.merchant_id = sqlc.arg(merchant_id)::uuid AND lower(o.contact_user_name) = lower(b.user_name)
     AND o.id <> b.customer_id
    WHERE b.user_name IS NOT NULL
), w AS (
    SELECT b.customer_id, b.email, b.display_name, CASE WHEN t.customer_id IS NULL THEN b.user_name END AS user_name
    FROM b LEFT JOIN taken t ON t.customer_id = b.customer_id
), kept AS (
    UPDATE billing.customers c
    SET contact_email = COALESCE(w.email, c.contact_email), contact_display_name = COALESCE(w.display_name, c.contact_display_name),
        contact_user_name = COALESCE(w.user_name, c.contact_user_name),
        contact_directory_updated_at = sqlc.arg(as_of)::timestamptz, contact_updated_at = now()
    FROM w
    WHERE c.merchant_id = sqlc.arg(merchant_id)::uuid AND c.id = w.customer_id
      AND (c.contact_updated_at IS NULL OR (
          (c.contact_directory_updated_at IS NULL OR c.contact_directory_updated_at <= sqlc.arg(as_of)::timestamptz)
          AND NOT (c.contact_email IS NULL AND c.contact_display_name IS NULL AND c.contact_user_name IS NULL AND c.contact_directory_updated_at IS NOT NULL)
          AND ROW(c.contact_email, c.contact_display_name, c.contact_user_name) IS DISTINCT FROM
              ROW(COALESCE(w.email, c.contact_email), COALESCE(w.display_name, c.contact_display_name), COALESCE(w.user_name, c.contact_user_name))))
)
SELECT customer_id FROM taken;
