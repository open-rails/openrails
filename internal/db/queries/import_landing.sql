-- name: LandImportedSubscriptions :many
-- A book's new subscriptions, in its order, recorded at now: unread (provider_read_at IS NULL)
-- awaiting their provider's read (optionally dated by started_at for pre-read
-- history reconstruction), or canceled as their source ended them. One a unique
-- key refuses is left out, its id not returned.
INSERT INTO billing.subscriptions (
    id, merchant_id, customer_id, product_id, price_id,
    access_duration_hours_snapshot, provider_access_default_snapshot, status,
    cancel_at_period_end, current_period_ends_at,
    started_at, ended_at, rail, rail_subscription_id, end_reason, canceled_at,
    psp_id, collection_policy, card_subscription, tier_group, created_at, updated_at
) SELECT
    r.id, sqlc.arg(merchant_id)::uuid, r.customer_id, r.product_id, r.price_id,
    r.access_duration_hours_snapshot, r.provider_access_default_snapshot, r.status,
    COALESCE(r.cancel_at_period_end, false), r.current_period_ends_at,
    r.started_at, r.ended_at, r.rail, r.rail_subscription_id, r.end_reason, r.canceled_at,
    r.psp_id, r.collection_policy, r.card_subscription,
    (SELECT p.tier_group FROM billing.products p WHERE p.merchant_id = sqlc.arg(merchant_id)::uuid AND p.id = r.product_id FOR SHARE),
    sqlc.arg(now)::timestamptz, sqlc.arg(now)::timestamptz
FROM jsonb_to_recordset(sqlc.arg(rows)::jsonb) AS r(ord int, id uuid, customer_id uuid, product_id uuid, price_id uuid,
    access_duration_hours_snapshot int, provider_access_default_snapshot boolean, status text,
    cancel_at_period_end boolean, current_period_ends_at timestamptz, started_at timestamptz, ended_at timestamptz,
    rail text, rail_subscription_id text, end_reason text, canceled_at timestamptz,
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
                    LEAST(
                        (SELECT min(COALESCE(o.period_starts_at, l.service_starts_at))
                         FROM billing.invoices o
                         JOIN billing.invoice_lines l ON l.merchant_id = o.merchant_id AND l.invoice_id = o.id
                         WHERE o.merchant_id = sqlc.arg(merchant_id)::uuid
                           AND o.status = 'paid'
                           AND COALESCE(o.subscription_id, l.subscription_id) = raw.subscription_id
                           AND l.product_id IS NOT NULL AND l.source IS NULL AND l.amount >= 0),
                        (SELECT s.current_period_starts_at
                         FROM billing.subscriptions s
                         WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid
                           AND s.id = raw.subscription_id AND s.deleted_at IS NULL)
                    ),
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

-- name: ListImportAccessChangedSubscriptions :many
-- Subscription IDs among ids that already have a recorded access change so an
-- unread import book never moves their end date.
SELECT DISTINCT subscription_id
FROM billing.subscription_changes
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND subscription_id = ANY(sqlc.arg(ids)::uuid[])
  AND kind = 'access';

-- name: LockImportSubscriptions :many
-- The subscriptions a book changes, locked in id order: a read of their
-- provider lands before or after the book, never between.
SELECT id, status, cancel_at_period_end, provider_read_at, current_period_ends_at, started_at, ended_at, price_id, product_id FROM billing.subscriptions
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

-- name: SyncSubscriptionBookAccess :exec
-- Materializes book_access_as_of and book_access_keeps_grace on
-- billing.subscriptions from billing.import_records and landed book_history
-- rows so live entitlement/access reads never join import_records or probe
-- book_history at read time.
WITH agg AS (
    SELECT ir.object_id::uuid AS subscription_id,
           COALESCE(min(ir.first_active_as_of), max(ir.applied_as_of))::timestamptz AS as_of
    FROM billing.import_records ir
    WHERE ir.merchant_id = sqlc.arg(merchant_id)::uuid
      AND ir.kind = 'subscription'
      AND ir.object_id = ANY(sqlc.arg(subscription_ids)::uuid[])
    GROUP BY ir.object_id
    HAVING COALESCE(min(ir.first_active_as_of), max(ir.applied_as_of)) IS NOT NULL
),
computed AS (
    SELECT agg.subscription_id,
           agg.as_of,
           (
               NOT EXISTS (
                   SELECT 1 FROM billing.product_access bh
                   WHERE bh.merchant_id = sqlc.arg(merchant_id)::uuid
                     AND bh.source_type = 'book_history'
                     AND bh.source_id = agg.subscription_id::text
                     AND bh.deleted_at IS NULL
               )
               OR EXISTS (
                   SELECT 1 FROM billing.product_access bh
                   WHERE bh.merchant_id = sqlc.arg(merchant_id)::uuid
                     AND bh.source_type = 'book_history'
                     AND bh.source_id = agg.subscription_id::text
                     AND bh.deleted_at IS NULL
                     AND bh.revoked_at IS NULL
                     AND (bh.ends_at IS NULL OR bh.ends_at >= agg.as_of)
               )
           ) AS keeps_grace
    FROM agg
)
UPDATE billing.subscriptions s
SET book_access_as_of = c.as_of,
    book_access_keeps_grace = c.keeps_grace
FROM computed c
WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid
  AND s.id = c.subscription_id
  AND s.collection_policy <> 'engine'
  AND s.deleted_at IS NULL
  AND (
      s.book_access_as_of IS DISTINCT FROM c.as_of
      OR s.book_access_keeps_grace IS DISTINCT FROM c.keeps_grace
  );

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
