-- name: GetEventLogStream :one
SELECT epoch,position,COALESCE(head_id,'')::text AS head_id,pruned_through,COALESCE(pruned_id,'')::text AS pruned_id
FROM billing.eventlog_streams WHERE merchant_id=sqlc.arg(merchant_id)::uuid;

-- name: GetEventNoticeHead :one
-- Wake-ups track the latest fact the host can read.
SELECT s.epoch, coalesce((
    SELECT e.position FROM billing.eventlog_events e
    WHERE e.merchant_id = s.merchant_id AND e.source = 'host' AND e.erased_at IS NULL
    ORDER BY e.position DESC LIMIT 1
), 0)::bigint AS position
FROM billing.eventlog_streams s WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid;

-- name: GetExpiredEventLogBoundary :one
SELECT position,id FROM billing.eventlog_events
WHERE merchant_id=sqlc.arg(merchant_id)::uuid AND recorded_at<sqlc.arg(cutoff)::timestamptz
ORDER BY recorded_at DESC,position DESC LIMIT 1;

-- name: GetEventLogBoundary :one
-- An erased fact still answers for its position.
SELECT id FROM billing.eventlog_events
WHERE merchant_id=sqlc.arg(merchant_id)::uuid AND position=sqlc.arg(position)::bigint;

-- name: ListEventLog :many
SELECT position,id,source,event_type,occurred_at,recorded_at,subject_type,COALESCE(subject_id,'')::text AS subject_id,data
FROM billing.eventlog_events
WHERE merchant_id=sqlc.arg(merchant_id)::uuid AND position>sqlc.arg(after_position)::bigint
  AND source='host' AND erased_at IS NULL
ORDER BY position LIMIT sqlc.arg(row_limit)::int;

-- name: ListEventLogByTypes :many
SELECT position,id,source,event_type,occurred_at,recorded_at,subject_type,COALESCE(subject_id,'')::text AS subject_id,data
FROM billing.eventlog_events
WHERE merchant_id=sqlc.arg(merchant_id)::uuid AND position>sqlc.arg(after_position)::bigint
  AND source='host' AND event_type=ANY(sqlc.arg(event_types)::text[]) AND erased_at IS NULL
ORDER BY position LIMIT sqlc.arg(row_limit)::int;

-- CROSS-MERCHANT: bounded retention discovery returns only merchant IDs.
-- name: ListExpiredEventLogMerchants :many
SELECT s.merchant_id
FROM billing.eventlog_streams s
JOIN LATERAL (
    SELECT e.recorded_at
    FROM billing.eventlog_events e
    WHERE e.merchant_id = s.merchant_id
      AND e.recorded_at < sqlc.arg(cutoff)::timestamptz
    ORDER BY e.recorded_at, e."position"
    LIMIT 1
) expired ON true
ORDER BY expired.recorded_at, s.merchant_id
LIMIT sqlc.arg(row_limit)::int;

-- name: LockEventLogStream :exec
SELECT 1 FROM billing.eventlog_streams WHERE merchant_id=sqlc.arg(merchant_id)::uuid FOR UPDATE;

-- name: TryLockEventLogStream :execrows
SELECT 1 FROM billing.eventlog_streams WHERE merchant_id=sqlc.arg(merchant_id)::uuid FOR UPDATE;

-- name: PruneEventLog :one
WITH gone AS (
    DELETE FROM billing.eventlog_events WHERE merchant_id=sqlc.arg(merchant_id)::uuid AND position IN (
        SELECT position FROM billing.eventlog_events WHERE merchant_id=sqlc.arg(merchant_id)::uuid
        AND recorded_at<sqlc.arg(cutoff)::timestamptz ORDER BY recorded_at,position LIMIT sqlc.arg(row_limit)::int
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

-- name: AppendEventLogEvents :many
-- Numbers a batch of distinct-id facts for one merchant into its stream, whose
-- row the caller holds locked to commit: dense consecutive positions, each
-- recorded at least a microsecond after the previous fact so recorded_at is
-- strictly increasing in commit order (a customer notice's sequence) and a
-- restored stream resumes past it by the clock. Any id already retained,
-- erased or not, is skipped without leaving a position gap. Returns the IDs
-- of the host facts actually inserted.
WITH incoming AS (
    SELECT ord, id, source, event_type, occurred_at, subject_type, subject_id, data
    FROM unnest(
        sqlc.arg(ids)::text[],
        sqlc.arg(sources)::text[],
        sqlc.arg(event_types)::text[],
        sqlc.arg(occurred_ats)::timestamptz[],
        sqlc.arg(subject_types)::text[],
        sqlc.arg(subject_ids)::text[],
        sqlc.arg(datas)::jsonb[]
    ) WITH ORDINALITY AS t(id, source, event_type, occurred_at, subject_type, subject_id, data, ord)
),
fresh AS (
    SELECT
        row_number() OVER (ORDER BY i.ord) AS seq,
        i.id,
        i.source,
        i.event_type,
        i.occurred_at,
        i.subject_type,
        i.subject_id,
        i.data
    FROM incoming i
    WHERE NOT EXISTS (
        SELECT 1
        FROM billing.eventlog_events e
        WHERE e.merchant_id = sqlc.arg(merchant_id)::uuid AND e.id = i.id
    )
),
summary AS (
    SELECT
        count(*)::bigint AS added,
        (array_agg(f.id ORDER BY f.seq DESC))[1]::text AS last_id
    FROM fresh f
    HAVING count(*) > 0
),
bump AS (
    UPDATE billing.eventlog_streams st
       SET position = st.position + sm.added,
           head_id = sm.last_id,
           recorded_at = greatest(st.recorded_at + interval '1 microsecond', clock_timestamp()) + ((sm.added - 1) * interval '1 microsecond')
      FROM summary sm
     WHERE st.merchant_id = sqlc.arg(merchant_id)::uuid
    RETURNING st.position - sm.added AS base_position,
              st.recorded_at - ((sm.added - 1) * interval '1 microsecond') AS base_recorded_at
),
appended AS (
    INSERT INTO billing.eventlog_events (
        merchant_id, position, id, source, event_type,
        occurred_at, recorded_at, subject_type, subject_id, data
    )
    SELECT
        sqlc.arg(merchant_id)::uuid,
        b.base_position + f.seq,
        f.id,
        f.source,
        f.event_type,
        f.occurred_at,
        b.base_recorded_at + ((f.seq - 1) * interval '1 microsecond'),
        f.subject_type,
        f.subject_id,
        f.data
    FROM fresh f
    CROSS JOIN bump b
    ORDER BY f.seq
    RETURNING id, source
)
SELECT id FROM appended WHERE source = 'host';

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

-- name: EraseCustomerCheckoutEventAttribution :exec
-- A checkout created before sign-in can belong to the customer even though
-- its creation fact was recorded before the customer was bound.
UPDATE billing.eventlog_events e SET data = e.data - 'attribution'
WHERE e.merchant_id = sqlc.arg(merchant_id)::uuid
  AND e.source = 'host' AND e.event_type LIKE 'checkout.session.%' AND e.data ? 'attribution'
  AND (e.data->>'customer_id' = sqlc.arg(customer_id)::uuid::text
       OR e.subject_id IN (
           SELECT 'cs_' || c.id::text FROM billing.checkout_sessions c
           WHERE c.merchant_id = sqlc.arg(merchant_id)::uuid AND c.customer_id = sqlc.arg(customer_id)::uuid
       ));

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

