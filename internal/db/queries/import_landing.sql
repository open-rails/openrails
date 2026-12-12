-- name: LandImportedSubscriptions :many
-- A book's new subscriptions, in its order, recorded at now: unread (provider_read_at IS NULL)
-- awaiting their provider's read (optionally dated by started_at for pre-read
-- history reconstruction), or canceled as their source ended them. One a unique
-- key refuses is left out, its id not returned.
INSERT INTO billing.subscriptions (
    id, merchant_id, customer_id, product_id, price_id,
    access_duration_hours_snapshot, provider_access_default_snapshot, status, sub_status,
    cancel_at_period_end, current_period_ends_at,
    started_at, ended_at, rail, rail_subscription_id, cancel_type, canceled_at,
    psp_id, collection_policy, card_subscription, tier_group, created_at, updated_at
) SELECT
    r.id, sqlc.arg(merchant_id)::uuid, r.customer_id, r.product_id, r.price_id,
    r.access_duration_hours_snapshot, r.provider_access_default_snapshot, r.status, r.sub_status,
    COALESCE(r.cancel_at_period_end, false), r.current_period_ends_at,
    r.started_at, r.ended_at, r.rail, r.rail_subscription_id, r.cancel_type, r.canceled_at,
    r.psp_id, r.collection_policy, r.card_subscription,
    (SELECT p.tier_group FROM billing.products p WHERE p.merchant_id = sqlc.arg(merchant_id)::uuid AND p.id = r.product_id FOR SHARE),
    sqlc.arg(now)::timestamptz, sqlc.arg(now)::timestamptz
FROM jsonb_to_recordset(sqlc.arg(rows)::jsonb) AS r(ord int, id uuid, customer_id uuid, product_id uuid, price_id uuid,
    access_duration_hours_snapshot int, provider_access_default_snapshot boolean, status text, sub_status text,
    cancel_at_period_end boolean, current_period_ends_at timestamptz, started_at timestamptz, ended_at timestamptz,
    rail text, rail_subscription_id text, cancel_type text, canceled_at timestamptz,
    psp_id uuid, collection_policy text, card_subscription boolean)
ORDER BY r.ord
ON CONFLICT DO NOTHING
RETURNING *;

-- name: FillImportedPrices :many
-- A book's price for imported subscriptions whose price was not yet recorded,
-- matching the subscription's product so a book never changes what product a
-- subscription grants and never overwrites a price a provider read recorded.
UPDATE billing.subscriptions s
SET price_id = r.price_id,
    access_duration_hours_snapshot = r.access_duration_hours_snapshot,
    provider_access_default_snapshot = r.provider_access_default_snapshot,
    row_version = s.row_version + 1,
    updated_at = sqlc.arg(now)::timestamptz
FROM jsonb_to_recordset(sqlc.arg(rows)::jsonb) AS r(
    id uuid,
    price_id uuid,
    product_id uuid,
    access_duration_hours_snapshot int,
    provider_access_default_snapshot boolean
)
WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid
  AND s.id = r.id
  AND s.price_id IS NULL
  AND s.product_id = r.product_id
  AND s.deleted_at IS NULL
RETURNING s.*;

-- name: FillImportedStarts :many
-- A book's start date for unread subscriptions whose start was not yet recorded.
UPDATE billing.subscriptions s
SET started_at = r.started_at, row_version = s.row_version + 1, updated_at = sqlc.arg(now)::timestamptz
FROM jsonb_to_recordset(sqlc.arg(rows)::jsonb) AS r(id uuid, started_at timestamptz)
WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid AND s.id = r.id
  AND s.provider_read_at IS NULL AND s.started_at IS NULL AND s.deleted_at IS NULL
  AND r.started_at <= sqlc.arg(now)::timestamptz
  AND (s.ended_at IS NULL OR r.started_at <= s.ended_at)
RETURNING s.*;

-- name: LandImportedAccessHistory :many
-- Closed historical access windows declared by a book for its subscriptions.
-- Stored as source_type = 'book_history' so they remain distinct from live
-- subscription periods and derived grace windows. Strictly clamped before the
-- earliest provider-verified source_type = 'subscription' access window on each
-- subscription so historical legacy periods land cleanly even after
-- provider_read_at is set without ever overwriting or overlapping
-- provider-verified windows. Idempotent on re-import; never reinstates a
-- revoked or removed window and never grants live or future access.
INSERT INTO billing.product_access (
    merchant_id, customer_id, product_id, source_type, source_id, payment_id,
    starts_at, ends_at, granted_ends_at, created_at, updated_at
) SELECT
    sqlc.arg(merchant_id)::uuid, r.customer_id, r.product_id, 'book_history', r.subscription_id::text, NULL,
    r.starts_at, r.ends_at, r.ends_at,
    sqlc.arg(now)::timestamptz, sqlc.arg(now)::timestamptz
FROM (
    SELECT DISTINCT ON (clamped.subscription_id, clamped.starts_at)
        clamped.subscription_id, clamped.customer_id, clamped.product_id, clamped.starts_at, clamped.ends_at
    FROM (
        SELECT
            raw.subscription_id,
            raw.customer_id,
            raw.product_id,
            raw.starts_at,
            LEAST(
                raw.ends_at,
                COALESCE(
                    (SELECT min(pa.starts_at)
                     FROM billing.product_access pa
                     WHERE pa.merchant_id = sqlc.arg(merchant_id)::uuid
                       AND pa.source_type = 'subscription'
                       AND pa.source_id = raw.subscription_id::text
                       AND pa.deleted_at IS NULL),
                    raw.ends_at
                )
            ) AS ends_at
        FROM jsonb_to_recordset(sqlc.arg(rows)::jsonb) AS raw(
            subscription_id uuid, customer_id uuid, product_id uuid, starts_at timestamptz, ends_at timestamptz
        )
        WHERE raw.starts_at < raw.ends_at
          AND raw.ends_at <= sqlc.arg(now)::timestamptz
    ) AS clamped
    WHERE clamped.starts_at < clamped.ends_at
    ORDER BY clamped.subscription_id, clamped.starts_at, clamped.ends_at DESC
) AS r
WHERE NOT EXISTS (
    SELECT 1 FROM billing.product_access existing
    WHERE existing.merchant_id = sqlc.arg(merchant_id)::uuid
      AND existing.customer_id = r.customer_id
      AND existing.product_id = r.product_id
      AND existing.source_type = 'book_history'
      AND existing.source_id = r.subscription_id::text
      AND existing.starts_at = r.starts_at
)
ON CONFLICT DO NOTHING
RETURNING source_id::uuid AS subscription_id;

-- name: EndUnreadSubscriptions :many
-- An end a book records on subscriptions no read of their provider has
-- settled: past-ended rows become ended, while future-dated non-chargeback
-- cancels stay active with cancel_at_period_end = true until paid time ends.
UPDATE billing.subscriptions s
SET status = CASE
        WHEN e.ended_at IS NOT NULL AND e.ended_at > sqlc.arg(now)::timestamptz AND e.cancel_type IS DISTINCT FROM 'chargeback'
        THEN 'active'
        ELSE 'ended'
    END,
    sub_status = CASE
        WHEN e.ended_at IS NOT NULL AND e.ended_at > sqlc.arg(now)::timestamptz AND e.cancel_type IS DISTINCT FROM 'chargeback'
        THEN NULL
        ELSE CASE e.cancel_type
            WHEN 'user' THEN 'user_cancel'
            WHEN 'merchant' THEN 'merchant_cancel'
            WHEN 'expired' THEN 'dunning_exhausted'
            WHEN 'chargeback' THEN 'chargeback'
            WHEN 'upgrade' THEN 'upgrade'
            WHEN 'provider' THEN 'provider_ended'
            ELSE 'legacy_unknown'
        END
    END,
    cancel_at_period_end = (e.ended_at IS NOT NULL AND e.ended_at > sqlc.arg(now)::timestamptz AND e.cancel_type IS DISTINCT FROM 'chargeback'),
    current_period_ends_at = CASE
        WHEN e.ended_at IS NOT NULL AND e.ended_at > sqlc.arg(now)::timestamptz AND e.cancel_type IS DISTINCT FROM 'chargeback'
        THEN e.ended_at
        ELSE s.current_period_ends_at
    END,
    ended_at = CASE
        WHEN e.ended_at IS NOT NULL AND e.ended_at > sqlc.arg(now)::timestamptz AND e.cancel_type IS DISTINCT FROM 'chargeback'
        THEN NULL
        ELSE e.ended_at
    END,
    canceled_at = CASE
        WHEN e.ended_at IS NOT NULL AND e.ended_at > sqlc.arg(now)::timestamptz AND e.cancel_type IS DISTINCT FROM 'chargeback'
        THEN COALESCE(e.canceled_at, sqlc.arg(now)::timestamptz)
        ELSE e.canceled_at
    END,
    cancel_type = e.cancel_type,
    row_version = s.row_version + 1, updated_at = sqlc.arg(now)::timestamptz,
    tier_group = (SELECT p.tier_group FROM billing.products p WHERE p.merchant_id = s.merchant_id AND p.id = s.product_id FOR SHARE)
FROM jsonb_to_recordset(sqlc.arg(rows)::jsonb) AS e(id uuid, ended_at timestamptz, canceled_at timestamptz, cancel_type text)
WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid AND s.id = e.id
  AND s.status <> 'ended' AND NOT s.cancel_at_period_end AND s.provider_read_at IS NULL AND s.current_period_ends_at IS NULL AND s.deleted_at IS NULL
RETURNING s.*;

-- name: FillImportedCancels :many
-- What a book owns of ended or scheduled-cancel subscriptions: why they ended
-- and when the cancel was decided, as the book records them; and, on a row no
-- read of its provider has settled or dated paid through (an access change),
-- when it ends. A decision never lands after the end. A book older than the
-- row's latest declaration (older) moves no end and, as a pending end would,
-- fills only a reason the row lacks (provider, unknown) and a missing decision
-- date; a chargeback keeps all its own.
WITH book AS (
    SELECT r.id, r.ended_at, r.canceled_at, r.cancel_type, COALESCE(r.older, false) AS older
    FROM jsonb_to_recordset(sqlc.arg(rows)::jsonb) AS r(id uuid, ended_at timestamptz, canceled_at timestamptz, cancel_type text, older boolean)
), ended AS (
    SELECT s.id, e.cancel_type, e.canceled_at, e.older,
        CASE WHEN NOT e.older AND s.provider_read_at IS NULL AND e.ended_at IS NOT NULL AND e.ended_at >= COALESCE(e.canceled_at, s.canceled_at, e.ended_at)
                AND NOT EXISTS (SELECT 1 FROM billing.subscription_changes c
                    WHERE c.merchant_id = s.merchant_id AND c.subscription_id = s.id AND c.kind = 'access')
            THEN e.ended_at
            ELSE CASE WHEN s.cancel_at_period_end THEN s.current_period_ends_at ELSE s.ended_at END
        END AS end_at
    FROM billing.subscriptions s JOIN book e ON e.id = s.id
    WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid
      AND (s.status = 'ended' OR s.cancel_at_period_end)
      AND s.deleted_at IS NULL
), resolved AS (
    SELECT s.id,
        s.cancel_at_period_end AS was_scheduled,
        s.provider_read_at,
        s.current_period_ends_at AS prev_period_end,
        s.current_period_starts_at AS prev_period_start,
        s.created_at,
        -- A chargeback's end is never another kind's.
        CASE WHEN COALESCE(x.cancel_type, '') = '' OR s.cancel_type = 'chargeback' THEN s.cancel_type
            WHEN NOT x.older THEN x.cancel_type
            WHEN x.cancel_type <> 'unknown' AND (s.cancel_type IS NULL OR s.cancel_type IN ('provider', 'unknown')) THEN x.cancel_type
            ELSE s.cancel_type END AS cancel_type,
        x.end_at,
        CASE WHEN x.canceled_at IS NULL OR x.canceled_at > COALESCE(x.end_at, x.canceled_at) THEN s.canceled_at
            WHEN NOT x.older OR s.canceled_at IS NULL AND s.cancel_type IS DISTINCT FROM 'chargeback' THEN x.canceled_at
            ELSE s.canceled_at END AS canceled_at
    FROM billing.subscriptions s JOIN ended x ON x.id = s.id
    WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid
), n AS (
    SELECT r.id,
        r.cancel_type,
        r.end_at,
        r.canceled_at,
        r.prev_period_start,
        r.created_at,
        (r.cancel_type IS DISTINCT FROM 'chargeback'
         AND r.end_at IS NOT NULL
         AND (
             (r.was_scheduled AND (r.end_at > sqlc.arg(now)::timestamptz OR r.end_at IS NOT DISTINCT FROM r.prev_period_end))
             OR (NOT r.was_scheduled AND r.provider_read_at IS NULL AND r.end_at > sqlc.arg(now)::timestamptz)
         )) AS stay_scheduled
    FROM resolved r
)
UPDATE billing.subscriptions s
SET status = CASE WHEN n.stay_scheduled THEN 'active' ELSE 'ended' END,
    cancel_at_period_end = n.stay_scheduled,
    cancel_type = CASE WHEN n.stay_scheduled THEN COALESCE(n.cancel_type, 'unknown') ELSE n.cancel_type END,
    sub_status = CASE
        WHEN n.stay_scheduled THEN NULL
        ELSE CASE n.cancel_type
            WHEN 'user' THEN 'user_cancel'
            WHEN 'merchant' THEN 'merchant_cancel'
            WHEN 'expired' THEN 'dunning_exhausted'
            WHEN 'chargeback' THEN 'chargeback'
            WHEN 'upgrade' THEN 'upgrade'
            WHEN 'provider' THEN 'provider_ended'
            ELSE 'legacy_unknown'
        END
    END,
    current_period_ends_at = CASE WHEN n.stay_scheduled THEN n.end_at ELSE s.current_period_ends_at END,
    current_period_starts_at = CASE
        WHEN n.stay_scheduled AND n.prev_period_start IS NOT NULL AND n.prev_period_start >= n.end_at THEN NULL
        ELSE s.current_period_starts_at
    END,
    ended_at = CASE WHEN n.stay_scheduled THEN NULL ELSE n.end_at END,
    canceled_at = CASE WHEN n.stay_scheduled THEN COALESCE(n.canceled_at, LEAST(n.created_at, n.end_at)) ELSE n.canceled_at END,
    row_version = s.row_version + 1, updated_at = now()
FROM n
WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid AND s.id = n.id
  AND ROW(s.status, s.cancel_at_period_end, s.cancel_type, s.ended_at, s.current_period_ends_at, s.canceled_at)
      IS DISTINCT FROM ROW(
          CASE WHEN n.stay_scheduled THEN 'active' ELSE 'ended' END,
          n.stay_scheduled,
          CASE WHEN n.stay_scheduled THEN COALESCE(n.cancel_type, 'unknown') ELSE n.cancel_type END,
          CASE WHEN n.stay_scheduled THEN NULL ELSE n.end_at END,
          CASE WHEN n.stay_scheduled THEN n.end_at ELSE s.current_period_ends_at END,
          CASE WHEN n.stay_scheduled THEN COALESCE(n.canceled_at, LEAST(n.created_at, n.end_at)) ELSE n.canceled_at END
      )
RETURNING s.id;

-- name: ApplyPendingImportEnd :many
-- A read ended a subscription a book had ended while its provider held it
-- live, and no other cancel has decided it since (subscriptionlog drops the
-- pending end then). Where the end states no reason (provider, unknown) the
-- book's reason and decision date apply; where it states one, it keeps it and
-- the book fills only a date it lacks. A chargeback keeps all its own. Either
-- way the ended row's pending end is spent. The end's own write
-- takes it first (SubscriptionRepo.UpdateAt); this settles any end written
-- another way.
WITH prior AS (
    SELECT r.merchant_id, r.id, r.pending_end FROM billing.import_records r
    WHERE r.merchant_id = sqlc.arg(merchant_id)::uuid AND r.object_id = sqlc.arg(id)::uuid AND r.kind = 'subscription'
      AND r.pending_end IS NOT NULL
      AND EXISTS (SELECT 1 FROM billing.subscriptions s WHERE s.merchant_id = r.merchant_id AND s.id = r.object_id AND s.status = 'ended')
    FOR UPDATE
), pending AS (
    UPDATE billing.import_records r SET pending_end = NULL, updated_at = now()
    FROM prior p
    WHERE r.merchant_id = p.merchant_id AND r.id = p.id
    RETURNING p.pending_end AS e
), book AS (
    SELECT NULLIF(NULLIF(p.e->>'cancel_type', ''), 'unknown') AS cancel_type,
        (p.e->>'canceled_at')::timestamptz AS canceled_at,
        s.cancel_type IS NULL OR s.cancel_type IN ('provider', 'unknown') AS unstated
    FROM pending p
    JOIN billing.subscriptions s ON s.merchant_id = sqlc.arg(merchant_id)::uuid AND s.id = sqlc.arg(id)::uuid
)
UPDATE billing.subscriptions s
SET cancel_type = CASE WHEN b.unstated THEN COALESCE(b.cancel_type, s.cancel_type) ELSE s.cancel_type END,
    sub_status = CASE WHEN b.unstated THEN CASE COALESCE(b.cancel_type, s.cancel_type)
        WHEN 'user' THEN 'user_cancel'
        WHEN 'merchant' THEN 'merchant_cancel'
        WHEN 'expired' THEN 'dunning_exhausted'
        WHEN 'chargeback' THEN 'chargeback'
        WHEN 'upgrade' THEN 'upgrade'
        WHEN 'provider' THEN 'provider_ended'
        ELSE 'legacy_unknown'
    END ELSE s.sub_status END,
    canceled_at = CASE WHEN (b.unstated OR s.canceled_at IS NULL) AND b.canceled_at <= COALESCE(s.ended_at, b.canceled_at)
        THEN b.canceled_at ELSE s.canceled_at END,
    row_version = s.row_version + 1, updated_at = now()
FROM book b
WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid AND s.id = sqlc.arg(id)::uuid
  AND s.cancel_type IS DISTINCT FROM 'chargeback'
RETURNING s.*;

-- name: LockImportSubscriptions :many
-- The subscriptions a book changes, locked in id order: a read of their
-- provider lands before or after the book, never between.
SELECT id, status, sub_status, cancel_at_period_end, provider_read_at, current_period_ends_at, started_at, ended_at, price_id, product_id FROM billing.subscriptions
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
        (SELECT min(p.occurred_at) FROM billing.payments p WHERE p.merchant_id = sqlc.arg(merchant_id)::uuid AND p.customer_id = d.id AND p.deleted_at IS NULL),
        (SELECT min(a.starts_at) FROM billing.product_access a WHERE a.merchant_id = sqlc.arg(merchant_id)::uuid AND a.customer_id = d.id AND a.deleted_at IS NULL)) AS at
    FROM d
)
UPDATE billing.customers c SET created_at = e.at
FROM e
WHERE c.merchant_id = sqlc.arg(merchant_id)::uuid AND c.id = e.id AND e.at < c.created_at;

-- name: ListImportsOfSubscriptions :many
-- The imports the named subscriptions landed from.
SELECT DISTINCT r.import_id FROM billing.import_records r
WHERE r.merchant_id = sqlc.arg(merchant_id)::uuid AND r.kind = 'subscription' AND r.object_id = ANY(sqlc.arg(ids)::uuid[]);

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
    JOIN billing.customers c ON c.merchant_id = sqlc.arg(merchant_id)::uuid AND c.id = b.customer_id
), kept AS (
    INSERT INTO billing.customer_contacts AS n (merchant_id, customer_id, email, display_name, user_name, reported_at)
    SELECT sqlc.arg(merchant_id)::uuid, w.customer_id, w.email, w.display_name, w.user_name, sqlc.arg(as_of)::timestamptz FROM w
    ON CONFLICT (merchant_id, customer_id) DO UPDATE
    SET email = COALESCE(EXCLUDED.email, n.email), display_name = COALESCE(EXCLUDED.display_name, n.display_name),
        user_name = COALESCE(EXCLUDED.user_name, n.user_name), reported_at = EXCLUDED.reported_at, updated_at = now()
    WHERE (n.reported_at IS NULL OR n.reported_at <= EXCLUDED.reported_at)
      AND NOT (n.email IS NULL AND n.display_name IS NULL AND n.user_name IS NULL AND n.reported_at IS NOT NULL)
      AND ROW(n.email, n.display_name, n.user_name) IS DISTINCT FROM
          ROW(COALESCE(EXCLUDED.email, n.email), COALESCE(EXCLUDED.display_name, n.display_name), COALESCE(EXCLUDED.user_name, n.user_name))
)
SELECT customer_id FROM taken;
