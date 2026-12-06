-- name: GetEventLogStream :one
SELECT epoch,position,COALESCE(head_id,'')::text AS head_id,pruned_through,COALESCE(pruned_id,'')::text AS pruned_id
FROM billing.eventlog_streams WHERE merchant_id=sqlc.arg(merchant_id)::uuid;

-- name: GetExpiredEventLogBoundary :one
SELECT position,id FROM billing.eventlog_events
WHERE merchant_id=sqlc.arg(merchant_id)::uuid AND recorded_at<sqlc.arg(cutoff)::timestamptz
ORDER BY recorded_at DESC,position DESC LIMIT 1;

-- name: GetEventLogBoundary :one
-- An erased fact still answers for its position.
SELECT id FROM billing.eventlog_events
WHERE merchant_id=sqlc.arg(merchant_id)::uuid AND position=sqlc.arg(position)::bigint;

-- name: ListEventLog :many
SELECT position,id,source,event_type,version,occurred_at,recorded_at,subject_type,COALESCE(subject_id,'')::text AS subject_id,data
FROM billing.eventlog_events
WHERE merchant_id=sqlc.arg(merchant_id)::uuid AND position>sqlc.arg(after_position)::bigint
  AND source='host' AND erased_at IS NULL
ORDER BY position LIMIT sqlc.arg(row_limit)::int;

-- name: ListEventLogByTypes :many
SELECT position,id,source,event_type,version,occurred_at,recorded_at,subject_type,COALESCE(subject_id,'')::text AS subject_id,data
FROM billing.eventlog_events
WHERE merchant_id=sqlc.arg(merchant_id)::uuid AND position>sqlc.arg(after_position)::bigint
  AND source='host' AND event_type=ANY(sqlc.arg(event_types)::text[]) AND erased_at IS NULL
ORDER BY position LIMIT sqlc.arg(row_limit)::int;

-- CROSS-MERCHANT: bounded retention discovery returns only merchant IDs.
-- name: ListExpiredEventLogMerchants :many
SELECT merchant_id FROM billing.eventlog_events
WHERE recorded_at<sqlc.arg(cutoff)::timestamptz
GROUP BY merchant_id ORDER BY min(recorded_at),merchant_id LIMIT sqlc.arg(row_limit)::int;

-- name: LockEventLogStream :exec
SELECT 1 FROM billing.eventlog_streams WHERE merchant_id=sqlc.arg(merchant_id)::uuid FOR UPDATE;

-- name: PruneEventLog :one
WITH gone AS (
    DELETE FROM billing.eventlog_events WHERE merchant_id=sqlc.arg(merchant_id)::uuid AND position IN (
        SELECT position FROM billing.eventlog_events WHERE merchant_id=sqlc.arg(merchant_id)::uuid
        AND recorded_at<sqlc.arg(cutoff)::timestamptz ORDER BY position LIMIT sqlc.arg(row_limit)::int
    ) RETURNING position,id
)
SELECT count(*)::bigint AS removed,coalesce(max(position),0)::bigint AS position,
coalesce((array_agg(id ORDER BY position DESC))[1],'')::text AS id FROM gone;

-- name: AdvanceEventLogFloor :exec
UPDATE billing.eventlog_streams SET pruned_through=sqlc.arg(position)::bigint,pruned_id=sqlc.arg(id)::text
WHERE merchant_id=sqlc.arg(merchant_id)::uuid AND pruned_through<sqlc.arg(position)::bigint;

-- name: EnsureEventLogStream :exec
-- A merchant's stream exists from its registration on (internal/eventlog).
INSERT INTO billing.eventlog_streams (merchant_id) VALUES (sqlc.arg(merchant_id)::uuid)
ON CONFLICT DO NOTHING;

-- name: AppendEventLogEvent :exec
-- Numbers one fact into its merchant's stream, whose row the caller holds
-- locked to commit: the next position, recorded at least a microsecond after
-- the stream's last fact, so recorded_at is strictly increasing in commit
-- order (a customer notice's sequence) and a restored stream resumes past it
-- by the clock. An id already retained, erased or not, appends nothing: the
-- first fact recorded under an id stands. A host fact's evt_ id is retained
-- under its former hev_ prefix too.
WITH bump AS (
    UPDATE billing.eventlog_streams
       SET position = position + 1, head_id = sqlc.arg(id)::text, recorded_at = greatest(recorded_at + interval '1 microsecond', clock_timestamp())
     WHERE merchant_id = sqlc.arg(merchant_id)::uuid
       AND NOT EXISTS (SELECT 1 FROM billing.eventlog_events e WHERE e.merchant_id = sqlc.arg(merchant_id)::uuid
           AND e.id IN (sqlc.arg(id)::text, regexp_replace(sqlc.arg(id)::text, '^evt_', 'hev_')))
    RETURNING position, recorded_at
)
INSERT INTO billing.eventlog_events (merchant_id, position, id, source, event_type, version, occurred_at, recorded_at, subject_type, subject_id, data)
SELECT sqlc.arg(merchant_id)::uuid, bump.position, sqlc.arg(id)::text, sqlc.arg(source)::text,
       sqlc.arg(event_type)::text, sqlc.arg(version)::int, sqlc.arg(occurred_at)::timestamptz, bump.recorded_at,
       sqlc.arg(subject_type)::text, sqlc.arg(subject_id)::text, sqlc.arg(data)::jsonb
FROM bump;

-- name: ListCustomerNotificationFacts :many
-- A customer's notification facts the log holds, in order: what its erasure
-- clears.
SELECT id, event_type, data FROM billing.eventlog_events
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND subject_id = sqlc.arg(customer_id)::uuid::text
  AND source = 'notification' AND subject_type = 'customer' AND erased_at IS NULL
ORDER BY position;

-- name: EraseCustomerNotificationFacts :exec
-- A customer's erasure clears its notification facts' subject and data; each
-- keeps its position and id, so a cursor resting on it still reads on.
UPDATE billing.eventlog_events SET subject_id = NULL, data = '{}'::jsonb, erased_at = now()
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND subject_id = sqlc.arg(customer_id)::uuid::text
  AND source = 'notification' AND subject_type = 'customer' AND erased_at IS NULL;

-- name: CountMerchantNotificationFacts :one
SELECT count(*) FROM billing.eventlog_events WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND source = 'notification' AND erased_at IS NULL;

-- name: PurgeMerchantNotificationFacts :exec
-- A merchant purge clears notification facts, keeping their positions and ids.
UPDATE billing.eventlog_events SET subject_id = NULL, data = '{}'::jsonb, erased_at = now()
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND source = 'notification' AND erased_at IS NULL;

-- name: GetEventCustomerIssuer :one
-- The issuer an event's account snapshot names, '' when it has none.
SELECT COALESCE(issuer, '')::text AS issuer FROM billing.customers
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(customer_id)::uuid;

-- name: ListHostEventsForWebhookDispatch :many
SELECT position, id, event_type
FROM billing.eventlog_events
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND source = 'host'
  AND erased_at IS NULL
  AND position > sqlc.arg(after_position)::bigint
  AND position <= sqlc.arg(through_position)::bigint
ORDER BY position ASC
LIMIT sqlc.arg(row_limit)::int;

-- name: GetHostEventForWebhookDelivery :one
SELECT id, source, event_type, version, occurred_at, recorded_at, subject_type,
       COALESCE(subject_id, '')::text AS subject_id, data, erased_at
FROM billing.eventlog_events
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND id = sqlc.arg(id)::text
  AND source = 'host'
LIMIT 1;

