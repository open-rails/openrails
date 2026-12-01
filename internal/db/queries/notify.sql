-- name: Notify :exec
-- A notification delivered when the transaction commits.
SELECT pg_notify(sqlc.arg(channel)::text, sqlc.arg(payload)::text);
