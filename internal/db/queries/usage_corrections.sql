-- Usage event amendments, voids, and backfill job queries.

-- name: GetUsageEventCorrectionByIdempotencyKey :one
SELECT * FROM billing.usage_event_corrections
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND idempotency_key = sqlc.arg(idempotency_key)::text;

-- name: GetLatestUsageEventCorrection :one
SELECT * FROM billing.usage_event_corrections
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND root_event_id = sqlc.arg(root_event_id)::uuid
ORDER BY revision DESC
LIMIT 1;

-- name: InsertUsageEventCorrection :one
INSERT INTO billing.usage_event_corrections (
    merchant_id, id, root_event_id, source, external_id, customer_id, revision,
    action, reason, before_snapshot, after_snapshot, neg_event_id, pos_event_id,
    idempotency_key, request_digest, created_at
) VALUES (
    sqlc.arg(merchant_id)::uuid, sqlc.arg(id)::uuid, sqlc.arg(root_event_id)::uuid,
    sqlc.arg(source)::text, sqlc.arg(external_id)::text, sqlc.arg(customer_id)::uuid,
    sqlc.arg(revision)::integer, sqlc.arg(action)::text, sqlc.arg(reason)::text,
    sqlc.arg(before_snapshot)::jsonb, sqlc.narg(after_snapshot)::jsonb,
    sqlc.arg(neg_event_id)::uuid, sqlc.narg(pos_event_id)::uuid,
    sqlc.arg(idempotency_key)::text, sqlc.arg(request_digest)::bytea,
    sqlc.arg(created_at)::timestamptz
)
RETURNING *;

-- name: EraseCustomerUsageCorrections :exec
-- Scrubs personal invoker and properties fields from stored correction
-- snapshots when a customer is erased, while preserving financial charges,
-- limits, audit reason, and revision history.
UPDATE billing.usage_event_corrections
SET before_snapshot = before_snapshot - ARRAY['invoker', 'properties'],
    after_snapshot = CASE WHEN after_snapshot IS NULL THEN NULL ELSE after_snapshot - ARRAY['invoker', 'properties'] END
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND customer_id = sqlc.arg(customer_id)::uuid
  AND (before_snapshot ?| ARRAY['invoker', 'properties']
       OR (after_snapshot IS NOT NULL AND after_snapshot ?| ARRAY['invoker', 'properties']));

-- name: GetUsageBackfillJob :one
SELECT * FROM billing.usage_backfill_jobs
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND id = sqlc.arg(id)::uuid;

-- name: GetUsageBackfillJobByIdempotencyKey :one
SELECT * FROM billing.usage_backfill_jobs
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND idempotency_key = sqlc.arg(idempotency_key)::text;

-- name: InsertUsageBackfillJob :one
INSERT INTO billing.usage_backfill_jobs (
    merchant_id, id, reason, status, total_events, accepted_count, refused_count,
    refused_details, idempotency_key, request_digest, created_at, started_at, completed_at, last_error
) VALUES (
    sqlc.arg(merchant_id)::uuid, sqlc.arg(id)::uuid, sqlc.arg(reason)::text,
    sqlc.arg(status)::text, sqlc.arg(total_events)::integer, sqlc.arg(accepted_count)::integer,
    sqlc.arg(refused_count)::integer, sqlc.arg(refused_details)::jsonb,
    sqlc.narg(idempotency_key)::text, sqlc.narg(request_digest)::bytea,
    sqlc.arg(created_at)::timestamptz, sqlc.narg(started_at)::timestamptz,
    sqlc.narg(completed_at)::timestamptz, sqlc.narg(last_error)::text
)
RETURNING *;

-- name: StartUsageBackfillJob :one
UPDATE billing.usage_backfill_jobs
SET status = 'running',
    started_at = COALESCE(started_at, sqlc.arg(now)::timestamptz),
    last_error = NULL
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND id = sqlc.arg(id)::uuid
  AND status IN ('queued', 'running')
RETURNING *;

-- name: CompleteUsageBackfillJob :one
UPDATE billing.usage_backfill_jobs
SET status = 'completed',
    accepted_count = sqlc.arg(accepted_count)::integer,
    refused_count = sqlc.arg(refused_count)::integer,
    refused_details = sqlc.arg(refused_details)::jsonb,
    completed_at = sqlc.arg(now)::timestamptz,
    last_error = NULL
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND id = sqlc.arg(id)::uuid
  AND status IN ('queued', 'running')
RETURNING *;

-- name: FailUsageBackfillJob :exec
UPDATE billing.usage_backfill_jobs
SET status = sqlc.arg(status)::text,
    last_error = sqlc.arg(last_error)::text,
    completed_at = CASE WHEN sqlc.arg(status)::text = 'failed' THEN sqlc.arg(now)::timestamptz ELSE completed_at END
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND id = sqlc.arg(id)::uuid
  AND status IN ('queued', 'running');

-- CROSS-MERCHANT: nonterminal usage backfill jobs older than cutoff for
-- orphan reconciliation against River.
-- name: ListStaleNonterminalUsageBackfillJobs :many
SELECT merchant_id, id
FROM billing.usage_backfill_jobs
WHERE status IN ('queued', 'running')
  AND COALESCE(started_at, created_at) < sqlc.arg(cutoff)::timestamptz
ORDER BY COALESCE(started_at, created_at), merchant_id, id
LIMIT sqlc.arg(row_limit)::int;
