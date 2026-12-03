-- Merchant configuration lives in a file or Vault; these are the Postgres
-- side effects of serving it.

-- name: TimeZoneKnown :one
-- Whether PostgreSQL's zone database names zone (pg_timezone_names reads its
-- zone files, so a merchant configuration load asks, never a query).
SELECT EXISTS (SELECT 1 FROM pg_catalog.pg_timezone_names WHERE name = sqlc.arg(zone)::text) AS known;
