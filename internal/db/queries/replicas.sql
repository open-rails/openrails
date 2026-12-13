-- billing.replicas: deployment-global, no merchant scope.

-- name: BeatReplica :exec
-- Registers the process or renews its heartbeat; redis_since moves only when
-- the Redis it reports changes.
INSERT INTO billing.replicas (id, version, redis, redis_since, event_store, merchant_configs, merchant_config_default, public_url, seen_at)
VALUES (sqlc.arg(id)::uuid, sqlc.arg(version)::text, sqlc.narg(redis)::text,
    CASE WHEN sqlc.narg(redis)::text IS NULL THEN NULL ELSE now() END,
    sqlc.arg(event_store)::text, sqlc.arg(merchant_configs)::jsonb, sqlc.arg(merchant_config_default)::text, sqlc.narg(public_url)::text, now())
ON CONFLICT (id) DO UPDATE SET
    redis = EXCLUDED.redis,
    redis_since = CASE WHEN billing.replicas.redis IS NOT DISTINCT FROM EXCLUDED.redis THEN billing.replicas.redis_since ELSE EXCLUDED.redis_since END,
    merchant_configs = CASE WHEN billing.replicas.merchant_configs IS DISTINCT FROM EXCLUDED.merchant_configs THEN EXCLUDED.merchant_configs ELSE billing.replicas.merchant_configs END,
    seen_at = now();

-- name: ForgetReplica :exec
-- A process that stops leaves the set at once.
DELETE FROM billing.replicas WHERE id = sqlc.arg(id)::uuid;

-- name: DeleteStaleReplicas :execrows
-- A process that died without leaving: unseen for 10 minutes.
DELETE FROM billing.replicas WHERE seen_at < now() - interval '10 minutes';

-- name: ListLiveReplicas :many
-- The replicas seen within a minute, oldest first.
SELECT * FROM billing.replicas WHERE seen_at > now() - interval '1 minute' ORDER BY started_at, id;

-- name: ReplicaSetDisagreement :one
-- What the live replicas disagree on that every merchant's provider writes
-- depend on ('' when they agree): GetMerchantControls' deployment-wide part.
-- versions lists their OpenRails versions when they differ, which holds
-- nothing. without_redis counts the replicas settled on no Redis while no
-- live one reports a Redis: each keeps its abuse state in its own memory,
-- which holds nothing either (0 when any live replica has or may have one).
SELECT concat_ws(', ',
    CASE WHEN count(DISTINCT r.redis) FILTER (WHERE r.redis_since <= now() - interval '5 minutes') > 1 THEN 'Redis' END,
    CASE WHEN count(DISTINCT r.event_store) FILTER (WHERE r.started_at <= now() - interval '5 minutes') > 1 THEN 'event store' END)::text AS disagreement,
    CASE WHEN count(DISTINCT r.version) FILTER (WHERE r.started_at <= now() - interval '5 minutes') > 1
        THEN string_agg(DISTINCT r.version, ', ' ORDER BY r.version) FILTER (WHERE r.started_at <= now() - interval '5 minutes') ELSE '' END::text AS versions,
    CASE WHEN count(*) FILTER (WHERE r.redis IS DISTINCT FROM 'none') = 0
        THEN count(*) FILTER (WHERE r.redis_since <= now() - interval '5 minutes') ELSE 0 END::int AS without_redis
FROM billing.replicas r WHERE r.seen_at > now() - interval '1 minute';

-- name: ListLivePublicURLs :many
-- The live replicas' public URLs: a provider callback registered at any of
-- them is kept.
SELECT DISTINCT public_url::text FROM billing.replicas
WHERE seen_at > now() - interval '1 minute' AND public_url IS NOT NULL
ORDER BY 1;

-- name: ListReplicaSetMerchants :many
-- The merchants the live replicas declare, and the ones a replica-set finding
-- is open on.
SELECT m.id, m.slug, m.environment,
    EXISTS (SELECT 1 FROM billing.incidents f
        WHERE f.merchant_id = m.id AND f.type = sqlc.arg(type)::text AND f.state = 'open')::boolean AS has_open_incident
FROM billing.merchants m
WHERE m.deleted_at IS NULL AND (
    m.slug IN (SELECT jsonb_object_keys(r.merchant_configs) FROM billing.replicas r WHERE r.seen_at > now() - interval '1 minute')
    OR (m.environment = 'test' AND (m.slug || ':test') IN (SELECT jsonb_object_keys(r.merchant_configs) FROM billing.replicas r WHERE r.seen_at > now() - interval '1 minute'))
    OR EXISTS (SELECT 1 FROM billing.incidents f
        WHERE f.merchant_id = m.id AND f.type = sqlc.arg(type)::text AND f.state = 'open'))
ORDER BY m.slug;
