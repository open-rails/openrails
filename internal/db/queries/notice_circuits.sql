-- A merchant's notice destination that fails: one probe notice calls it on
-- backoff, the rest wait for the probe (notificationinbox).

-- name: AdmitNoticeCall :one
-- Whether a notice may call the endpoint at digest: no circuit is open on it
-- at that configuration, or the notice holds its probe, or takes over one no
-- notice holds or whose holder has not called for stale_seconds.
WITH taken AS (
    UPDATE billing.notice_circuits SET probe_event_id = sqlc.arg(probe)::text, probed_at = now()
    WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND endpoint = sqlc.arg(endpoint)::text
      AND digest IS NOT DISTINCT FROM sqlc.narg(digest)::text
      AND (probe_event_id IS NULL OR probe_event_id = sqlc.arg(probe)::text
           OR probed_at < now() - make_interval(secs => sqlc.arg(stale_seconds)::float8))
    RETURNING 1
)
SELECT (EXISTS (SELECT 1 FROM taken) OR NOT EXISTS (
    SELECT 1 FROM billing.notice_circuits c WHERE c.merchant_id = sqlc.arg(merchant_id)::uuid AND c.endpoint = sqlc.arg(endpoint)::text
      AND c.digest IS NOT DISTINCT FROM sqlc.narg(digest)::text))::boolean AS admitted;

-- name: OpenNoticeCircuit :one
-- Open, or keep open, the endpoint's circuit at digest after the notice's
-- call failed. The notice is its probe when it held it, none did, its holder
-- has not called for stale_seconds, or the circuit was of another
-- configuration, which it replaces. late: it opened late_seconds ago or more.
INSERT INTO billing.notice_circuits AS c (merchant_id, endpoint, digest, probe_event_id, probed_at)
VALUES (sqlc.arg(merchant_id)::uuid, sqlc.arg(endpoint)::text, sqlc.narg(digest)::text, sqlc.arg(probe)::text, now())
ON CONFLICT (merchant_id, endpoint) DO UPDATE SET
    probe_event_id = CASE WHEN c.digest IS DISTINCT FROM EXCLUDED.digest OR c.probe_event_id IS NULL OR c.probe_event_id = EXCLUDED.probe_event_id
        OR c.probed_at < now() - make_interval(secs => sqlc.arg(stale_seconds)::float8) THEN EXCLUDED.probe_event_id ELSE c.probe_event_id END,
    probed_at = CASE WHEN c.digest IS DISTINCT FROM EXCLUDED.digest OR c.probe_event_id IS NULL OR c.probe_event_id = EXCLUDED.probe_event_id
        OR c.probed_at < now() - make_interval(secs => sqlc.arg(stale_seconds)::float8) THEN now() ELSE c.probed_at END,
    opened_at = CASE WHEN c.digest IS DISTINCT FROM EXCLUDED.digest THEN now() ELSE c.opened_at END,
    digest = EXCLUDED.digest
RETURNING (probe_event_id IS NOT DISTINCT FROM sqlc.arg(probe)::text)::boolean AS probe,
    (opened_at <= now() - make_interval(secs => sqlc.arg(late_seconds)::float8))::boolean AS late;

-- name: CloseNoticeCircuit :execrows
-- The endpoint took a call: its circuit closes.
DELETE FROM billing.notice_circuits WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND endpoint = sqlc.arg(endpoint)::text;

-- name: ReleaseNoticeProbe :execrows
-- The probe's notice ended without an answer from its endpoint: the probe is
-- free for a waiting notice to take.
UPDATE billing.notice_circuits SET probe_event_id = NULL
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND probe_event_id = sqlc.arg(probe)::text;

-- name: ListNoticeCircuits :many
SELECT * FROM billing.notice_circuits WHERE merchant_id = sqlc.arg(merchant_id)::uuid ORDER BY endpoint;

-- name: DeleteNoticeCircuit :execrows
-- A configuration change: the circuit of the endpoint's old configuration goes.
DELETE FROM billing.notice_circuits
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND endpoint = sqlc.arg(endpoint)::text
  AND digest IS NOT DISTINCT FROM sqlc.narg(digest)::text;
