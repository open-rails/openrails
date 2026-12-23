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

-- name: EraseUsageBackfillPreviewRefusalDetails :exec
-- Preview refusals have no customer ID, and diagnostics can echo event data.
WITH jobs AS (
    SELECT merchant_id, id
    FROM billing.usage_backfill_jobs
    WHERE merchant_id = sqlc.arg(merchant_id)::uuid
      AND closed_period_mode = 'preview'
      AND refused_details @? '$[*].error ? (@.message != @.code || exists (@.param) || exists (@.metadata))'
    ORDER BY id
    FOR UPDATE
)
UPDATE billing.usage_backfill_jobs j
SET refused_details = (
    SELECT jsonb_agg(refusal || jsonb_build_object('error', jsonb_build_object(
        'type', refusal->'error'->'type', 'code', refusal->'error'->'code', 'message', refusal->'error'->'code'
    )) ORDER BY position)
    FROM jsonb_array_elements(j.refused_details) WITH ORDINALITY AS r(refusal, position)
)
FROM jobs
WHERE j.merchant_id = jobs.merchant_id AND j.id = jobs.id;

-- name: GetUsageBackfillJobForUpdate :one
SELECT * FROM billing.usage_backfill_jobs
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND id = sqlc.arg(id)::uuid
FOR UPDATE;

-- name: GetUsageBackfillJobByIdempotencyKey :one
SELECT * FROM billing.usage_backfill_jobs
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND idempotency_key = sqlc.arg(idempotency_key)::text;

-- name: InsertUsageBackfillJob :one
INSERT INTO billing.usage_backfill_jobs (
    merchant_id, id, reason, status, closed_period_mode, total_events, accepted_count, refused_count,
    refused_details, idempotency_key, request_digest, diff_digest, created_at, started_at, completed_at, last_error
) VALUES (
    sqlc.arg(merchant_id)::uuid, sqlc.arg(id)::uuid, sqlc.arg(reason)::text,
    sqlc.arg(status)::text, sqlc.arg(closed_period_mode)::text, sqlc.arg(total_events)::integer, sqlc.arg(accepted_count)::integer,
    sqlc.arg(refused_count)::integer, sqlc.arg(refused_details)::jsonb,
    sqlc.narg(idempotency_key)::text, sqlc.narg(request_digest)::bytea, sqlc.narg(diff_digest)::bytea,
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

-- name: ParkUsageBackfillJobPendingConfirmation :one
UPDATE billing.usage_backfill_jobs
SET status = 'pending_confirmation',
    accepted_count = sqlc.arg(accepted_count)::integer,
    refused_count = sqlc.arg(refused_count)::integer,
    refused_details = sqlc.arg(refused_details)::jsonb,
    diff_digest = sqlc.arg(diff_digest)::bytea,
    open_event_count = sqlc.arg(open_event_count)::integer,
    staged_open_events = sqlc.arg(staged_open_events)::jsonb,
    last_error = NULL
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND id = sqlc.arg(id)::uuid
  AND status IN ('queued', 'running')
RETURNING *;

-- name: LockUsageBackfillPreviewCreationForErasure :one
-- Wait for in-flight previews before reading the pending jobs.
SELECT id FROM billing.merchants
WHERE id = sqlc.arg(merchant_id)::uuid
FOR NO KEY UPDATE;

-- name: LockPendingUsageBackfillOpenEvents :exec
SELECT id FROM billing.usage_backfill_jobs
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND status = 'pending_confirmation'
  AND open_event_count > 0
ORDER BY id
FOR UPDATE;

-- name: DropErasedCustomerBackfillOpenEvents :exec
WITH remaining AS (
    SELECT job.id, COALESCE(filtered.events, '[]'::jsonb) AS events
    FROM billing.usage_backfill_jobs AS job
    CROSS JOIN LATERAL (
        SELECT jsonb_agg(event ORDER BY position) AS events
        FROM jsonb_array_elements(job.staged_open_events) WITH ORDINALITY AS staged(event, position)
        WHERE event->>'customer_id' IS DISTINCT FROM (sqlc.arg(customer_id)::uuid)::text
          AND (event->>'customer_id' IS NOT NULL
               OR sqlc.arg(customer_key)::text = ''
               OR event->>'customer_key' IS DISTINCT FROM sqlc.arg(customer_key)::text)
    ) AS filtered
    WHERE job.merchant_id = sqlc.arg(merchant_id)::uuid
      AND job.status = 'pending_confirmation'
      AND job.open_event_count > 0
)
UPDATE billing.usage_backfill_jobs AS job
SET staged_open_events = remaining.events,
    open_event_count = jsonb_array_length(remaining.events)
FROM remaining
WHERE job.merchant_id = sqlc.arg(merchant_id)::uuid
  AND job.id = remaining.id
  AND job.open_event_count <> jsonb_array_length(remaining.events);

-- name: ConfirmUsageBackfillJob :one
UPDATE billing.usage_backfill_jobs
SET status = 'completed',
    confirmed_at = sqlc.arg(now)::timestamptz,
    staged_open_events = '[]'::jsonb,
    completed_at = COALESCE(completed_at, sqlc.arg(now)::timestamptz),
    last_error = NULL
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND id = sqlc.arg(id)::uuid
  AND status = 'pending_confirmation'
RETURNING *;

-- name: DiscardUsageBackfillJob :one
UPDATE billing.usage_backfill_jobs
SET status = 'discarded',
    discarded_at = sqlc.arg(now)::timestamptz,
    staged_open_events = '[]'::jsonb,
    completed_at = COALESCE(completed_at, sqlc.arg(now)::timestamptz)
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND id = sqlc.arg(id)::uuid
  AND status = 'pending_confirmation'
RETURNING *;

-- name: FailUsageBackfillJob :exec
UPDATE billing.usage_backfill_jobs
SET status = sqlc.arg(status)::text,
    last_error = sqlc.arg(last_error)::text,
    completed_at = CASE WHEN sqlc.arg(status)::text = 'failed' THEN sqlc.arg(now)::timestamptz ELSE completed_at END
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND id = sqlc.arg(id)::uuid
  AND status IN ('queued', 'running');

-- name: InsertUsageBackfillDiff :one
INSERT INTO billing.usage_backfill_diffs (
    merchant_id, id, backfill_id, customer_id, currency,
    period_starts_at, period_ends_at, target_invoice_id,
    billed_amount, expected_amount, diff_amount,
    lines, staged_events, resolution, created_at
) VALUES (
    sqlc.arg(merchant_id)::uuid, sqlc.arg(id)::uuid, sqlc.arg(backfill_id)::uuid,
    sqlc.arg(customer_id)::uuid, sqlc.arg(currency)::text,
    sqlc.arg(period_starts_at)::timestamptz, sqlc.arg(period_ends_at)::timestamptz,
    sqlc.arg(target_invoice_id)::uuid,
    sqlc.arg(billed_amount)::bigint, sqlc.arg(expected_amount)::bigint, sqlc.arg(diff_amount)::bigint,
    sqlc.arg(lines)::jsonb, sqlc.arg(staged_events)::jsonb, sqlc.arg(resolution)::text,
    sqlc.arg(created_at)::timestamptz
)
RETURNING *;

-- name: ListUsageBackfillDiffs :many
SELECT * FROM billing.usage_backfill_diffs
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND backfill_id = sqlc.arg(backfill_id)::uuid
ORDER BY customer_id, currency, period_starts_at, id;

-- name: EraseCustomerUsageBackfillDiffs :exec
UPDATE billing.usage_backfill_diffs
SET staged_events = (
    SELECT jsonb_agg(event - ARRAY['Invoker', 'Properties'] ORDER BY position)
    FROM jsonb_array_elements(staged_events) WITH ORDINALITY AS e(event, position)
)
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND customer_id = sqlc.arg(customer_id)::uuid
  AND staged_events @? '$[*] ? (exists (@.Invoker) || exists (@.Properties))';

-- name: ListUsageBackfillDiffsForUpdate :many
SELECT * FROM billing.usage_backfill_diffs
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND backfill_id = sqlc.arg(backfill_id)::uuid
ORDER BY customer_id, currency, period_starts_at, id
FOR UPDATE;

-- name: MarkUsageBackfillDiffApplied :one
UPDATE billing.usage_backfill_diffs
SET credit_note_id = COALESCE(sqlc.narg(credit_note_id)::uuid, credit_note_id),
    adjustment_invoice_id = COALESCE(sqlc.narg(adjustment_invoice_id)::uuid, adjustment_invoice_id),
    applied_at = sqlc.arg(now)::timestamptz
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND id = sqlc.arg(id)::uuid
  AND applied_at IS NULL
RETURNING *;

-- name: SumAppliedBackfillDiffsForInvoice :one
SELECT COALESCE(SUM(diff_amount), 0)::bigint AS applied_diff
FROM billing.usage_backfill_diffs
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND target_invoice_id = sqlc.arg(target_invoice_id)::uuid
  AND applied_at IS NOT NULL;

-- name: FindClosedUsageInvoiceForInstant :one
SELECT * FROM billing.invoices
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND customer_id = sqlc.arg(customer_id)::uuid
  AND currency = sqlc.arg(currency)::text
  AND origin = 'usage'
  AND status NOT IN ('draft', 'void')
  AND reopens_payment_id IS NULL
  AND period_starts_at <= sqlc.arg(at)::timestamptz
  AND period_ends_at > sqlc.arg(at)::timestamptz
ORDER BY period_starts_at DESC, id DESC
LIMIT 1;

-- name: ListClosedUsageInvoicesInWindow :many
SELECT * FROM billing.invoices
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND origin = 'usage'
  AND status NOT IN ('draft', 'void')
  AND reopens_payment_id IS NULL
  AND period_starts_at < sqlc.arg(window_to)::timestamptz
  AND period_ends_at > sqlc.arg(window_from)::timestamptz
  AND (sqlc.narg(customer_ids)::uuid[] IS NULL OR customer_id = ANY(sqlc.narg(customer_ids)::uuid[]))
ORDER BY customer_id, currency, period_starts_at, id;

-- name: ListUsageInvoiceMeteredLines :many
SELECT id, source, price_id, customer_price_override_id, cell, period_starts_at, period_ends_at, metered_quantity, amount
FROM billing.invoice_lines
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND invoice_id = sqlc.arg(invoice_id)::uuid
  AND (metered_quantity IS NOT NULL OR usage_session_id IS NOT NULL OR source = 'price_drop')
ORDER BY "position", id;

-- name: CreateBackfillAdjustmentInvoiceLine :exec
INSERT INTO billing.invoice_lines (
    merchant_id, id, invoice_id, customer_id, "position", description,
    quantity, unit_amount, amount, discount_amount, tax_amount, tax_inclusive_amount,
    source, service_starts_at, service_ends_at, created_at
) VALUES (
    sqlc.arg(merchant_id)::uuid, sqlc.arg(id)::uuid, sqlc.arg(invoice_id)::uuid, sqlc.arg(customer_id)::uuid,
    sqlc.arg(position)::int, sqlc.arg(description)::text,
    1, sqlc.arg(amount)::bigint, sqlc.arg(amount)::bigint, 0, 0, 0,
    'backfill_adjustment', sqlc.arg(service_starts_at)::timestamptz, sqlc.arg(service_ends_at)::timestamptz, sqlc.arg(now)::timestamptz
);

-- CROSS-MERCHANT: nonterminal usage backfill jobs older than cutoff for
-- orphan reconciliation against River.
-- name: ListStaleNonterminalUsageBackfillJobs :many
SELECT merchant_id, id
FROM billing.usage_backfill_jobs
WHERE status IN ('queued', 'running')
  AND COALESCE(started_at, created_at) < sqlc.arg(cutoff)::timestamptz
ORDER BY COALESCE(started_at, created_at), merchant_id, id
LIMIT sqlc.arg(row_limit)::int;
