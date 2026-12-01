-- name: GetEventLogStream :one
SELECT epoch::uuid AS epoch,position,head_id,pruned_through,pruned_id FROM billing.eventlog_streams
WHERE source='openrails' AND merchant_id=sqlc.arg(merchant_id)::uuid;

-- name: GetExpiredEventLogBoundary :one
SELECT position,id FROM billing.eventlog_events
WHERE source='openrails' AND merchant_id=sqlc.arg(merchant_id)::uuid AND recorded_at<sqlc.arg(cutoff)::timestamptz
ORDER BY recorded_at DESC,position DESC LIMIT 1;

-- name: GetEventLogBoundary :one
SELECT id FROM billing.eventlog_events
WHERE source='openrails' AND merchant_id=sqlc.arg(merchant_id)::uuid AND position=sqlc.arg(position)::bigint;

-- name: ListEventLog :many
SELECT position,id,event_source AS source,event_type,version,occurred_at,recorded_at,subject_type,subject_id,data
FROM billing.eventlog_events
WHERE source='openrails' AND merchant_id=sqlc.arg(merchant_id)::uuid AND position>sqlc.arg(after_position)::bigint AND erased_at IS NULL
ORDER BY position LIMIT sqlc.arg(row_limit)::int;

-- name: ListEventLogByTypes :many
SELECT position,id,event_source AS source,event_type,version,occurred_at,recorded_at,subject_type,subject_id,data
FROM billing.eventlog_events
WHERE source='openrails' AND merchant_id=sqlc.arg(merchant_id)::uuid AND position>sqlc.arg(after_position)::bigint
AND event_type=ANY(sqlc.arg(event_types)::text[]) AND erased_at IS NULL
ORDER BY position LIMIT sqlc.arg(row_limit)::int;

-- CROSS-MERCHANT: bounded retention discovery returns only merchant IDs.
-- name: ListExpiredEventLogMerchants :many
SELECT merchant_id FROM billing.eventlog_events
WHERE source='openrails' AND recorded_at<sqlc.arg(cutoff)::timestamptz
GROUP BY merchant_id ORDER BY min(recorded_at),merchant_id LIMIT sqlc.arg(row_limit)::int;

-- name: LockEventLogStream :exec
SELECT 1 FROM billing.eventlog_streams WHERE source='openrails' AND merchant_id=sqlc.arg(merchant_id)::uuid FOR UPDATE;

-- name: PruneEventLog :one
WITH gone AS (
    DELETE FROM billing.eventlog_events WHERE source='openrails' AND merchant_id=sqlc.arg(merchant_id)::uuid AND position IN (
        SELECT position FROM billing.eventlog_events WHERE source='openrails' AND merchant_id=sqlc.arg(merchant_id)::uuid
        AND recorded_at<sqlc.arg(cutoff)::timestamptz ORDER BY position LIMIT sqlc.arg(row_limit)::int
    ) RETURNING position,id
)
SELECT count(*)::bigint AS removed,coalesce(max(position),0)::bigint AS position,
coalesce((array_agg(id ORDER BY position DESC))[1],'')::text AS id FROM gone;

-- name: AdvanceEventLogFloor :exec
UPDATE billing.eventlog_streams SET pruned_through=sqlc.arg(position)::bigint,pruned_id=sqlc.arg(id)::text
WHERE source='openrails' AND merchant_id=sqlc.arg(merchant_id)::uuid AND pruned_through<sqlc.arg(position)::bigint;

-- name: EnsureEventLogStream :exec
-- A merchant's stream exists from its registration on (internal/eventlog).
INSERT INTO billing.eventlog_streams (source, scope) VALUES ('openrails', sqlc.arg(merchant_id)::uuid::text)
ON CONFLICT DO NOTHING;

-- name: AppendEventLogEvent :one
-- Numbers one fact into its merchant's stream, whose row the caller holds
-- locked: the next position, recorded no earlier than the stream's last fact.
-- A fact already retained under its id appends nothing; identical says
-- whether it records the same fact, as an erased one does.
WITH prior AS (
    SELECT e.event_source, e.event_type, e.version, e.occurred_at, e.subject_type, e.subject_id, e.data, e.erased_at
    FROM billing.eventlog_events e
    WHERE e.source = 'openrails' AND e.scope = sqlc.arg(merchant_id)::uuid::text AND e.id = sqlc.arg(id)::text
), bump AS (
    UPDATE billing.eventlog_streams
       SET position = position + 1, head_id = sqlc.arg(id)::text, recorded_at = greatest(recorded_at, clock_timestamp())
     WHERE source = 'openrails' AND scope = sqlc.arg(merchant_id)::uuid::text AND NOT EXISTS (SELECT 1 FROM prior)
    RETURNING position, recorded_at
), appended AS (
    INSERT INTO billing.eventlog_events (source, scope, position, id, boundary, event_source, event_type, version, occurred_at, recorded_at, subject_type, subject_id, data)
    SELECT 'openrails', sqlc.arg(merchant_id)::uuid::text, bump.position, sqlc.arg(id)::text, sqlc.arg(id)::text, sqlc.arg(event_source)::text,
           sqlc.arg(event_type)::text, sqlc.arg(version)::int, sqlc.arg(occurred_at)::timestamptz, bump.recorded_at,
           sqlc.arg(subject_type)::text, sqlc.arg(subject_id)::text, sqlc.arg(data)::jsonb
    FROM bump
    RETURNING position
)
SELECT EXISTS (SELECT 1 FROM appended)::boolean AS appended,
       EXISTS (SELECT 1 FROM prior p WHERE p.erased_at IS NOT NULL
               OR (p.event_source = sqlc.arg(event_source)::text AND p.event_type = sqlc.arg(event_type)::text
               AND p.version = sqlc.arg(version)::int AND p.occurred_at = sqlc.arg(occurred_at)::timestamptz
               AND p.subject_type = sqlc.arg(subject_type)::text AND p.subject_id = sqlc.arg(subject_id)::text
               AND p.data = sqlc.arg(data)::jsonb))::boolean AS identical;

-- name: EraseCustomerNotificationFacts :exec
-- A customer's erasure clears its notification facts' subject and data; each
-- keeps its position and id, so a cursor resting on it still reads on.
UPDATE billing.eventlog_events SET subject_id = '', data = '{}'::jsonb, erased_at = now()
WHERE source = 'openrails' AND merchant_id = sqlc.arg(merchant_id)::uuid AND subject_id = sqlc.arg(customer_id)::uuid::text
  AND event_source = 'notification' AND subject_type = 'customer' AND erased_at IS NULL;

-- name: GetEventCustomerIssuer :one
-- The issuer an event's account snapshot names, '' when it has none.
SELECT COALESCE(issuer, '')::text AS issuer FROM billing.customers
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(customer_id)::uuid;

-- name: GetEventPaymentRefs :one
-- What a payment's host fact names besides the payment.
SELECT customer_id, subscription_id, invoice_id FROM billing.payments
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND id = sqlc.arg(payment_id)::uuid;
