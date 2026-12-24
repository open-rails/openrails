-- Command admission serializes only rare destructive commands, never billing.
-- name: LockDestructiveAdmissions :exec
SELECT pg_advisory_xact_lock(hashtextextended('openrails:destructive-admissions:' || 'billing.destructive_actions'::regclass::oid::text,0));

-- Erasures admit under their merchant's lock alone: they share no budget.
-- name: LockErasureAdmissions :exec
SELECT pg_advisory_xact_lock(hashtextextended('openrails:erasure-admissions:' || sqlc.arg(merchant_id)::uuid::text,0));

-- name: GetDestructiveActionByKey :one
SELECT * FROM billing.destructive_actions
WHERE merchant_id=sqlc.arg(merchant_id)::uuid AND action_key=sqlc.arg(action_key)::text
ORDER BY (state<>'no_effect') DESC,admission_sequence DESC LIMIT 1;

-- name: GetDestructiveAction :one
SELECT * FROM billing.destructive_actions
WHERE merchant_id=sqlc.arg(merchant_id)::uuid AND id=sqlc.arg(id)::uuid;

-- name: LockDestructiveAction :one
SELECT * FROM billing.destructive_actions
WHERE merchant_id=sqlc.arg(merchant_id)::uuid AND id=sqlc.arg(id)::uuid FOR UPDATE;

-- name: CreateDestructiveAction :one
INSERT INTO billing.destructive_actions(merchant_id,id,kind,target,action_key,request_digest,origin,actor_issuer,actor_id,actor_key,credential,units,admitted_at,state,import_record_ids)
VALUES(sqlc.arg(merchant_id),sqlc.arg(id),sqlc.arg(kind),sqlc.arg(target),sqlc.arg(action_key),sqlc.arg(request_digest),sqlc.arg(origin),sqlc.arg(actor_issuer),sqlc.arg(actor_id),sqlc.arg(actor_key),sqlc.narg(credential),sqlc.arg(units),sqlc.arg(admitted_at),'reserved',sqlc.narg(import_record_ids)::uuid[]) RETURNING *;

-- name: StartDestructiveAction :one
UPDATE billing.destructive_actions SET state='started',started_at=sqlc.arg(now)::timestamptz
WHERE merchant_id=sqlc.arg(merchant_id)::uuid AND id=sqlc.arg(id)::uuid AND state='reserved' RETURNING *;

-- name: FinishDestructiveAction :execrows
UPDATE billing.destructive_actions
SET state=sqlc.arg(state)::text,
 started_at=coalesce(started_at,sqlc.narg(started_at)::timestamptz),
 finished_at=sqlc.narg(finished_at)::timestamptz,
 result=sqlc.narg(result)::text
WHERE merchant_id=sqlc.arg(merchant_id)::uuid AND id=sqlc.arg(id)::uuid AND state IN ('reserved','started','uncertain');

-- name: DestructiveActionProviderState :one
SELECT EXISTS(SELECT 1 WHERE EXISTS(SELECT 1 FROM billing.actions WHERE merchant_id=sqlc.arg(merchant_id)::uuid AND destructive_action_id=sqlc.arg(id)::uuid AND status NOT IN ('succeeded','failed_terminal','superseded','discarded','expired'))
)::boolean AS pending,
 EXISTS(SELECT 1 FROM billing.actions WHERE merchant_id=sqlc.arg(merchant_id)::uuid AND destructive_action_id=sqlc.arg(id)::uuid AND status='succeeded')::boolean AS succeeded;

-- name: DestructiveArchiveBarrier :one
-- What keeps a merchant's book from moving, empty when nothing does: a
-- destructive action whose effect may still land (an ordinary catalog or
-- configuration edit aside), and an open incident the book would escape.
SELECT COALESCE(CASE
 WHEN EXISTS(SELECT 1 FROM billing.destructive_actions WHERE merchant_id=sqlc.arg(merchant_id)::uuid AND state IN ('reserved','started','uncertain')
   AND NOT (kind='configuration_change' OR kind='catalog_change' AND action_key LIKE 'catalog:%')) THEN 'destructive_actions'
 WHEN EXISTS(SELECT 1 FROM billing.incidents WHERE state='open' AND type IN ('hold.breaker','hold.erasures') AND (merchant_id=sqlc.arg(merchant_id)::uuid OR merchant_id IS NULL)) THEN 'incidents'
END,'')::text AS barrier;

-- Only read enough eligible memberships to decide this ceiling. Each source
-- stops at the threshold, so the final union holds at most twice that many IDs.
-- name: DestructiveMerchantActivityAtLeast :one
SELECT count(*)::bigint AS active FROM (
 (SELECT DISTINCT s.merchant_id,s.customer_id FROM billing.subscriptions s
 JOIN billing.prices p ON p.merchant_id=s.merchant_id AND p.id=s.price_id
 JOIN billing.merchants m ON m.id=s.merchant_id
 WHERE s.status IN ('active','past_due') AND s.deleted_at IS NULL AND p.amount>0
 AND m.deleted_at IS NULL AND m.status='active' AND s.merchant_id=sqlc.arg(merchant_id)::uuid
 ORDER BY s.merchant_id,s.customer_id LIMIT sqlc.arg(required)::bigint)
 UNION
 (SELECT DISTINCT p.merchant_id,p.customer_id FROM billing.payments p
 JOIN billing.merchants m ON m.id=p.merchant_id
 WHERE p.occurred_at>=sqlc.arg(since)::timestamptz AND p.reversal_kind IS NULL
 AND p.amount>0 AND p.deleted_at IS NULL
 AND m.deleted_at IS NULL AND m.status='active' AND p.merchant_id=sqlc.arg(merchant_id)::uuid
 ORDER BY p.merchant_id,p.customer_id LIMIT sqlc.arg(required)::bigint)
 LIMIT sqlc.arg(required)::bigint
) AS memberships;

-- Only read enough eligible memberships to decide this ceiling. Each source
-- stops at the threshold, so the final union holds at most twice that many IDs.
-- name: DestructiveDeploymentActivityAtLeast :one
SELECT count(*)::bigint AS active FROM (
 (SELECT DISTINCT s.merchant_id,s.customer_id FROM billing.subscriptions s
 JOIN billing.prices p ON p.merchant_id=s.merchant_id AND p.id=s.price_id
 JOIN billing.merchants m ON m.id=s.merchant_id
 WHERE s.status IN ('active','past_due') AND s.deleted_at IS NULL AND p.amount>0
 AND m.deleted_at IS NULL AND m.status='active'
 ORDER BY s.merchant_id,s.customer_id LIMIT sqlc.arg(required)::bigint)
 UNION
 (SELECT DISTINCT p.merchant_id,p.customer_id FROM billing.payments p
 JOIN billing.merchants m ON m.id=p.merchant_id
 WHERE p.occurred_at>=sqlc.arg(since)::timestamptz AND p.reversal_kind IS NULL
 AND p.amount>0 AND p.deleted_at IS NULL
 AND m.deleted_at IS NULL AND m.status='active'
 ORDER BY p.merchant_id,p.customer_id LIMIT sqlc.arg(required)::bigint)
 LIMIT sqlc.arg(required)::bigint
) AS memberships;

-- name: FindPendingDestructiveAction :one
SELECT * FROM billing.destructive_actions
WHERE merchant_id=sqlc.arg(merchant_id)::uuid AND target=sqlc.arg(target)::text
 AND kind='configuration_change' AND actor_issuer=sqlc.arg(actor_issuer)::text AND actor_id=sqlc.arg(actor_id)::text
 AND request_digest=sqlc.arg(request_digest)::text AND state IN ('reserved','started','uncertain')
ORDER BY admission_sequence LIMIT 1;

-- name: ConfigurationDeleteGeneration :one
SELECT COALESCE(MAX(admission_sequence), 0)::bigint
FROM billing.destructive_actions
WHERE merchant_id=sqlc.arg(merchant_id)::uuid AND target=sqlc.arg(target)::text
 AND kind='configuration_change' AND state='succeeded' AND result='deleted';

-- name: FindCoveringErasure :one
-- A completed erasure covers the records it captured and evidence already
-- scrubbed. Pending erasures remain scoped to the actor who admitted them.
SELECT * FROM billing.destructive_actions
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND kind = 'erase_contact'
  AND target = sqlc.arg(target)::text
  AND (
    (state = 'succeeded' AND coalesce(import_record_ids, '{}'::uuid[]) @> coalesce(sqlc.arg(record_ids)::uuid[], '{}'::uuid[]))
    OR (state IN ('reserved', 'started', 'uncertain')
        AND actor_issuer = sqlc.arg(actor_issuer)::text AND actor_id = sqlc.arg(actor_id)::text
        AND request_digest = sqlc.arg(request_digest)::text
        AND (NOT sqlc.arg(has_supplied_emails)::boolean OR coalesce(import_record_ids, '{}'::uuid[]) @> coalesce(sqlc.arg(record_ids)::uuid[], '{}'::uuid[])))
  )
ORDER BY (state = 'succeeded') DESC,
         CASE WHEN state = 'succeeded' THEN admission_sequence END DESC,
         admission_sequence
LIMIT 1 FOR UPDATE;

-- A merchant's contact erasures, apart from every other budget: those
-- running, and those done since the day began after a person last resolved
-- its erasure hold (reset_at). The in-process host's own erasures are
-- uncounted.
-- name: CountErasureUnits :one
WITH counted AS (
 SELECT units,admitted_at,true AS pending FROM billing.destructive_actions WHERE merchant_id=sqlc.arg(merchant_id)::uuid AND kind='erase_contact' AND origin<>'host' AND state IN ('started','uncertain')
 UNION ALL
 SELECT units,greatest(admitted_at,finished_at) AS admitted_at,false AS pending FROM billing.destructive_actions WHERE merchant_id=sqlc.arg(merchant_id)::uuid AND kind='erase_contact' AND origin<>'host' AND state='succeeded' AND greatest(admitted_at,finished_at)>sqlc.arg(reset_at)::timestamptz AND greatest(admitted_at,finished_at)>=sqlc.arg(day_since)::timestamptz
)
SELECT coalesce(sum(units) FILTER(WHERE pending OR admitted_at>=sqlc.arg(hour_since)::timestamptz),0)::bigint AS hourly,
 coalesce(sum(units),0)::bigint AS daily FROM counted;

-- The merchant's erasure queue, oldest first: those waiting, and those a
-- crash left started before stuck_before.
-- name: ListErasureQueue :many
SELECT * FROM billing.destructive_actions
WHERE merchant_id=sqlc.arg(merchant_id)::uuid AND kind='erase_contact'
 AND (state='reserved' OR (state='started' AND started_at<sqlc.arg(stuck_before)::timestamptz))
ORDER BY admission_sequence LIMIT sqlc.arg(row_limit)::int;

-- name: ErasureQueuedBefore :one
SELECT EXISTS(SELECT 1 FROM billing.destructive_actions WHERE merchant_id=sqlc.arg(merchant_id)::uuid AND kind='erase_contact'
 AND state='reserved' AND admission_sequence<sqlc.arg(admission_sequence)::bigint)::boolean AS queued;

-- name: RememberConfigurationAttempt :execrows
UPDATE billing.destructive_actions SET result=sqlc.narg(result)::text
WHERE merchant_id=sqlc.arg(merchant_id)::uuid AND id=sqlc.arg(id)::uuid
 AND kind='configuration_change' AND state='started';

-- name: ListConfigurationAttempts :many
SELECT * FROM billing.destructive_actions
WHERE merchant_id=sqlc.arg(merchant_id)::uuid AND kind='configuration_change'
 AND (sqlc.narg(target)::text IS NULL OR target=sqlc.narg(target)::text)
 AND state IN ('started','uncertain') AND result IS NOT NULL
ORDER BY admission_sequence;
