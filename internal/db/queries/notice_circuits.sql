-- A merchant's notice destination that fails: one notice at a time calls it,
-- on backoff, each in turn; the rest wait for its next call
-- (notificationinbox).

-- name: AdmitNoticeCall :one
-- Whether the notice probe may call the endpoint at digest now: no circuit
-- is open on it at that configuration, or its next call is due and the
-- notice takes it, holding it lease_seconds. The notice that called last
-- takes it only yield_seconds after it is due, so another goes first.
-- wait_seconds is how long a notice not admitted waits for the next call.
WITH c AS (
    SELECT next_call_at, last_probe_event_id FROM billing.notice_circuits
    WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND endpoint = sqlc.arg(endpoint)::text
      AND digest IS NOT DISTINCT FROM sqlc.narg(digest)::text
), taken AS (
    UPDATE billing.notice_circuits
    SET next_call_at = now() + make_interval(secs => sqlc.arg(lease_seconds)::float8), last_probe_event_id = sqlc.arg(probe)::text
    WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND endpoint = sqlc.arg(endpoint)::text
      AND digest IS NOT DISTINCT FROM sqlc.narg(digest)::text
      AND next_call_at <= now() - CASE WHEN last_probe_event_id = sqlc.arg(probe)::text
          THEN make_interval(secs => sqlc.arg(yield_seconds)::float8) ELSE interval '0' END
    RETURNING 1
)
SELECT (EXISTS (SELECT 1 FROM taken) OR NOT EXISTS (SELECT 1 FROM c))::boolean AS admitted,
    COALESCE((SELECT extract(epoch FROM c.next_call_at - now())::float8
        + CASE WHEN c.last_probe_event_id = sqlc.arg(probe)::text THEN sqlc.arg(yield_seconds)::float8 ELSE 0 END FROM c), 0)::float8 AS wait_seconds;

-- name: OpenNoticeCircuit :one
-- Open, or keep open, the endpoint's circuit at digest after the notice
-- probe's call failed: its next call waits first_seconds, doubling with each
-- failure in a row at this configuration, to cap_seconds. A configuration
-- change restarts the backoff but keeps opened_at. late: it opened
-- late_seconds ago or more. wait_seconds is how long until its next call.
INSERT INTO billing.notice_circuits AS c (merchant_id, endpoint, digest, failures, next_call_at, last_probe_event_id)
VALUES (sqlc.arg(merchant_id)::uuid, sqlc.arg(endpoint)::text, sqlc.narg(digest)::text, 1,
    now() + make_interval(secs => sqlc.arg(first_seconds)::float8), sqlc.arg(probe)::text)
ON CONFLICT (merchant_id, endpoint) DO UPDATE SET
    failures = CASE WHEN c.digest IS DISTINCT FROM EXCLUDED.digest THEN 1 ELSE c.failures + 1 END,
    next_call_at = now() + make_interval(secs => CASE WHEN c.digest IS DISTINCT FROM EXCLUDED.digest THEN sqlc.arg(first_seconds)::float8
        ELSE LEAST(sqlc.arg(first_seconds)::float8 * power(2, LEAST(c.failures, 30)), sqlc.arg(cap_seconds)::float8) END),
    digest = EXCLUDED.digest,
    last_probe_event_id = EXCLUDED.last_probe_event_id
RETURNING (opened_at <= now() - make_interval(secs => sqlc.arg(late_seconds)::float8))::boolean AS late,
    extract(epoch FROM next_call_at - now())::float8 AS wait_seconds;

-- name: CloseNoticeCircuit :execrows
-- A call at digest succeeded: the circuit at that configuration closes. A
-- process on another configuration closes none.
DELETE FROM billing.notice_circuits
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND endpoint = sqlc.arg(endpoint)::text
  AND digest IS NOT DISTINCT FROM sqlc.narg(digest)::text;

-- name: ListNoticeCircuits :many
SELECT * FROM billing.notice_circuits WHERE merchant_id = sqlc.arg(merchant_id)::uuid ORDER BY endpoint;

-- name: DeleteNoticeCircuit :execrows
-- A configuration change: the circuit of the endpoint's old configuration goes.
DELETE FROM billing.notice_circuits
WHERE merchant_id = sqlc.arg(merchant_id)::uuid AND endpoint = sqlc.arg(endpoint)::text
  AND digest IS NOT DISTINCT FROM sqlc.narg(digest)::text;

-- name: CloseMerchantNoticeCircuits :execrows
-- A person closed the merchant's notices.endpoint incident: every notice may
-- call its endpoint again at once.
DELETE FROM billing.notice_circuits WHERE merchant_id = sqlc.arg(merchant_id)::uuid;
