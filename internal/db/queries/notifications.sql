-- name: RecordNotification :one
-- A customer billing fact, once by its id, with its email message queued: none
-- when the fact's message was logged before. No row when the fact was recorded
-- before. Only billingfact.Record runs it, appending the fact to the event log
-- and queueing the message's send job in the same transaction.
WITH fact AS (
    INSERT INTO billing.notification_events (id,merchant_id,customer_id,event_type,data,created_at)
    VALUES(sqlc.arg(id)::uuid,sqlc.arg(merchant_id)::uuid,sqlc.arg(customer_id)::uuid,sqlc.arg(event_type)::text,COALESCE(sqlc.narg(data)::jsonb,'{}'::jsonb),
    COALESCE(NULLIF(sqlc.arg(created_at)::timestamptz,'0001-01-01 00:00:00+00'::timestamptz),now()))
    ON CONFLICT(merchant_id,id) DO NOTHING
    RETURNING merchant_id, id, customer_id, event_type, created_at
), message AS (
    INSERT INTO billing.customer_messages (merchant_id, customer_id, event_id, event_type, channel, status, attempts)
    SELECT f.merchant_id, f.customer_id, f.id, f.event_type, 'email', 'queued', 0
    FROM fact f
    ON CONFLICT (merchant_id, event_id, channel) DO NOTHING
    RETURNING id
)
SELECT f.created_at, m.id AS message_id
FROM fact f LEFT JOIN message m ON true;

-- The access ledger, rather than billing status, determines whether stopping a
-- subscription actually ended membership. A future grant after a gap does not
-- mean that access remains active now.
-- name: SubscriptionNotificationAccess :one
SELECT COALESCE(bool_or(starts_at <= sqlc.arg(at_time)::timestamptz AND closes_at > sqlc.arg(at_time)::timestamptz), false)::boolean AS retained,
       CASE WHEN bool_or(starts_at <= sqlc.arg(at_time)::timestamptz AND closes_at = 'infinity'::timestamptz) THEN '0001-01-01 00:00:00+00'::timestamptz
            ELSE COALESCE(max(closes_at) FILTER (WHERE starts_at <= sqlc.arg(at_time)::timestamptz AND closes_at > sqlc.arg(at_time)::timestamptz), '0001-01-01 00:00:00+00'::timestamptz) END::timestamptz AS retained_until,
       COALESCE(max(closes_at) FILTER (WHERE closes_at <= sqlc.arg(at_time)::timestamptz), '0001-01-01 00:00:00+00'::timestamptz)::timestamptz AS closed_at
FROM (
    SELECT starts_at, LEAST(COALESCE(ends_at, 'infinity'::timestamptz), COALESCE(revoked_at, 'infinity'::timestamptz)) AS closes_at
    FROM billing.product_access access
    WHERE access.merchant_id = sqlc.arg(merchant_id)::uuid AND access.customer_id = sqlc.arg(customer_id)::uuid
      AND access.deleted_at IS NULL
      AND access.product_id IN (
          SELECT owned.product_id FROM billing.product_access owned
          WHERE owned.merchant_id = access.merchant_id AND owned.customer_id = access.customer_id
            AND owned.source_type IN ('subscription', 'grace') AND owned.source_id = sqlc.arg(subscription_id)::text
            AND owned.deleted_at IS NULL
      )
) AS windows;

-- name: PremiumEndedNotificationExistsSince :one
SELECT EXISTS(SELECT 1 FROM billing.notification_events WHERE merchant_id=sqlc.arg(merchant_id)::uuid
AND customer_id=sqlc.arg(customer_id)::uuid AND event_type='premium_ended' AND created_at>=sqlc.arg(since)::timestamptz)::boolean AS found;

-- One merchant's account-notification ordering. Producers share it until they
-- commit; an ordering export or restore holds it alone.
-- name: ShareNotificationOrdering :exec
SELECT pg_advisory_xact_lock_shared(hashtextextended('openrails.notification_ordering:' || sqlc.arg(merchant_id)::uuid::text, 0));

-- name: LockNotificationOrdering :exec
SELECT pg_advisory_xact_lock(hashtextextended('openrails.notification_ordering:' || sqlc.arg(merchant_id)::uuid::text, 0));

-- name: InboxRestoreRequired :one
-- Whether a billing restore still blocks the merchant's inbox publication.
SELECT EXISTS (SELECT 1 FROM billing.merchant_controls
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND inbox_restore_required)::boolean AS required;

-- name: RequireInboxRestore :execrows
-- A billing restore blocks the inbox until its ordering is restored; it lands
-- the merchant's controls first.
UPDATE billing.merchant_controls SET inbox_restore_required = true WHERE merchant_id = sqlc.arg(merchant_id)::uuid;

-- name: ClearInboxRestore :exec
UPDATE billing.merchant_controls SET inbox_restore_required = false
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND inbox_restore_required;

-- name: PublishNotificationIssue :one
-- An issue's next revision: unchanged when it already publishes this source
-- fact, else one more.
INSERT INTO billing.notification_issue_revisions AS current (merchant_id, customer_id, issue_key, revision, withdrawn, source_event)
VALUES (sqlc.arg(merchant_id)::uuid, sqlc.arg(customer_id)::uuid, sqlc.arg(issue_key)::text, 1, false, sqlc.narg(source_event)::uuid)
ON CONFLICT (merchant_id, customer_id, issue_key) DO UPDATE SET
    revision = CASE WHEN NOT current.withdrawn AND current.source_event IS NOT DISTINCT FROM EXCLUDED.source_event
                    THEN current.revision ELSE current.revision + 1 END,
    withdrawn = false, source_event = EXCLUDED.source_event
RETURNING revision;

-- name: WithdrawNotificationIssue :one
-- Withdraws a published issue; none when it never was or is withdrawn.
UPDATE billing.notification_issue_revisions SET revision = revision + 1, withdrawn = true, source_event = NULL
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = sqlc.arg(customer_id)::uuid
  AND issue_key = sqlc.arg(issue_key)::text AND NOT withdrawn
RETURNING revision;

-- name: ListNotificationOrdering :many
SELECT customer_id, issue_key, revision, withdrawn, source_event FROM billing.notification_issue_revisions
WHERE merchant_id = sqlc.arg(merchant_id)::uuid ORDER BY customer_id, issue_key;

-- name: RestoreNotificationIssue :one
-- Merges one issue of a source snapshot, never lowering a known revision: no
-- row when newer state differs.
INSERT INTO billing.notification_issue_revisions AS current (merchant_id, customer_id, issue_key, revision, withdrawn, source_event)
VALUES (sqlc.arg(merchant_id)::uuid, sqlc.arg(customer_id)::uuid, sqlc.arg(issue_key)::text, sqlc.arg(revision)::bigint,
        sqlc.arg(withdrawn)::boolean, sqlc.narg(source_event)::uuid)
ON CONFLICT (merchant_id, customer_id, issue_key) DO UPDATE SET
    revision = EXCLUDED.revision, withdrawn = EXCLUDED.withdrawn, source_event = EXCLUDED.source_event
WHERE current.revision < EXCLUDED.revision
   OR (current.revision = EXCLUDED.revision AND current.withdrawn = EXCLUDED.withdrawn
       AND current.source_event IS NOT DISTINCT FROM EXCLUDED.source_event)
RETURNING revision;

-- name: ActiveCustomerSubscriptionExists :one
SELECT EXISTS (SELECT 1 FROM billing.subscriptions
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND customer_id = sqlc.arg(customer_id)::uuid
  AND id = sqlc.arg(subscription_id)::uuid AND status = 'active')::boolean AS active;

-- name: ListRestoredProductSubscriptions :many
-- The customer's subscriptions to subscription_id's product, itself
-- included, whose access is live at at_time.
SELECT prior.id FROM billing.subscriptions prior
JOIN billing.subscriptions current ON current.merchant_id = prior.merchant_id
 AND current.customer_id = prior.customer_id AND current.product_id = prior.product_id
WHERE current.merchant_id = sqlc.arg(merchant_id)::uuid AND current.customer_id = sqlc.arg(customer_id)::uuid
  AND current.id = sqlc.arg(subscription_id)::uuid
  AND EXISTS (SELECT 1 FROM billing.product_access access WHERE access.merchant_id = prior.merchant_id
   AND access.customer_id = prior.customer_id AND access.product_id = prior.product_id
   AND access.deleted_at IS NULL AND access.starts_at <= sqlc.arg(at_time)::timestamptz
   AND LEAST(COALESCE(access.ends_at, 'infinity'), COALESCE(access.revoked_at, 'infinity')) > sqlc.arg(at_time)::timestamptz)
ORDER BY prior.id;
