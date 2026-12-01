-- billing.run_leases: deployment-global, no merchant scope.

-- name: ClaimRunLease :execrows
-- Takes the lease on the key for the holder when it is free, expired or the
-- holder's own (a renewal); zero rows means another holder has it.
INSERT INTO billing.run_leases (key, holder, expires_at)
VALUES (sqlc.arg(key)::text, sqlc.arg(holder)::text, now() + make_interval(secs => sqlc.arg(ttl_seconds)::float8))
ON CONFLICT (key) DO UPDATE
SET holder = EXCLUDED.holder, expires_at = EXCLUDED.expires_at, claimed_at = now()
WHERE billing.run_leases.holder = EXCLUDED.holder OR billing.run_leases.expires_at <= now();

-- name: GetRunLeaseClaim :one
-- The fleet that last claimed the periodic kind, and when: the last to queue
-- its pass.
SELECT holder, claimed_at FROM billing.run_leases
WHERE key = sqlc.arg(key)::text;

-- name: ReleaseRunLease :exec
-- Ends the holder's lease on the key; another holder's is untouched.
DELETE FROM billing.run_leases
WHERE key = sqlc.arg(key)::text AND holder = sqlc.arg(holder)::text;
