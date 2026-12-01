-- Converge-enforce reversibility: before-images captured inside the run right
-- before each update, and the provider writes it queued. Prune reverses by
-- clearing deleted_at.

-- name: CaptureSubscriptionBeforeImage :execrows
-- The row verbatim, server-side, so the image cannot drift from the table.
-- ON CONFLICT DO NOTHING: the FIRST capture inside a run is the state the run
-- inherited; a later one would be the run's own write.
INSERT INTO billing.destructive_run_before_images (
    merchant_id, destructive_run_id, table_name, row_id, before, captured_at
)
SELECT s.merchant_id, sqlc.arg(run_id)::uuid, 'subscriptions', s.id, to_jsonb(s), sqlc.arg(now)::timestamptz
FROM billing.subscriptions s
WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid
  AND s.id = sqlc.arg(subscription_id)::uuid
  -- A pruned row is prune's to reverse, never converge's.
  AND s.deleted_at IS NULL
ON CONFLICT (merchant_id, destructive_run_id, table_name, row_id) DO NOTHING;

-- name: CaptureSubscriptionAccessBeforeImages :execrows
-- Every live access window the transition is about to revoke or bound. The
-- reverse gives a bounded window its end back; a revoked or removed one is a
-- recorded termination and stays. They show which windows a bad pass closed.
INSERT INTO billing.destructive_run_before_images (
    merchant_id, destructive_run_id, table_name, row_id, before, captured_at
)
SELECT e.merchant_id, sqlc.arg(run_id)::uuid, 'product_access', e.id, to_jsonb(e), sqlc.arg(now)::timestamptz
FROM billing.product_access e
WHERE e.merchant_id = sqlc.arg(merchant_id)::uuid
  AND e.source_type = 'subscription'
  AND e.source_id = sqlc.arg(subscription_id)::uuid::text
  AND e.revoked_at IS NULL
  AND e.deleted_at IS NULL
ON CONFLICT (merchant_id, destructive_run_id, table_name, row_id) DO NOTHING;

-- name: StampProviderIntentsForRun :execrows
-- Attributes to the run the provider writes it queued for one subscription:
-- unattributed intents created since its before-image (`since`).
UPDATE billing.provider_intents
SET destructive_run_id = sqlc.arg(run_id)::uuid
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND subscription_id = sqlc.arg(subscription_id)::uuid
  AND destructive_run_id IS NULL
  AND created_at >= sqlc.arg(since)::timestamptz;

-- name: SupersedeUnfiredProviderIntentsForRun :many
-- First step of the reverse, racing the intent runner: supersedes the run's
-- unfired intents (pending, failed_retryable). in_flight and
-- unknown_needs_verify may have reached the provider and are reported instead.
-- Row locks decide the race with the executor's claim: under READ COMMITTED the
-- loser re-checks its WHERE and matches nothing, so each intent ends superseded
-- or in_flight, never both. The merchant's destructive stop, tripped
-- beforehand, keeps new claims from starting.
UPDATE billing.provider_intents
SET status = 'superseded',
    last_failure_reason = sqlc.arg(reason)::text,
    lease_expires_at = NULL,
    updated_at = now()
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND destructive_run_id = sqlc.arg(run_id)::uuid
  AND status IN ('pending', 'failed_retryable')
RETURNING id, intent_type, subscription_id, rail;

-- name: ListProviderIntentsForRun :many
-- The divergence manifest, read after the supersede: superseded = neutralised;
-- succeeded = reached the provider, irreversible; in_flight /
-- unknown_needs_verify = may have reached it.
SELECT id, intent_type, status, subscription_id, rail, executed_at, last_failure_reason
FROM billing.provider_intents
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND destructive_run_id = sqlc.arg(run_id)::uuid
ORDER BY created_at;

-- name: StampSubscriptionAfterImage :execrows
-- Right after the run's own write: the revision the reverse requires to find.
UPDATE billing.destructive_run_before_images b
SET after_lifecycle_rev = s.lifecycle_rev
FROM billing.subscriptions s
WHERE b.merchant_id = sqlc.arg(merchant_id)::uuid
  AND b.destructive_run_id = sqlc.arg(run_id)::uuid
  AND b.table_name = 'subscriptions'
  AND b.row_id = sqlc.arg(subscription_id)::uuid
  AND b.restored_at IS NULL
  AND s.merchant_id = b.merchant_id
  AND s.id = b.row_id
  AND s.deleted_at IS NULL;

-- name: ListRestorableSubscriptionIDs :many
-- The subscriptions RestoreSubscriptionsFromBeforeImages would restore.
SELECT b.row_id AS id
FROM billing.destructive_run_before_images b
JOIN billing.subscriptions s ON s.merchant_id = b.merchant_id AND s.id = b.row_id
WHERE b.merchant_id = sqlc.arg(merchant_id)::uuid
  AND b.destructive_run_id = sqlc.arg(run_id)::uuid
  AND b.table_name = 'subscriptions'
  AND b.restored_at IS NULL
  AND s.lifecycle_rev = b.after_lifecycle_rev
  AND s.deleted_at IS NULL;

-- name: RestoreSubscriptionsFromBeforeImages :many
-- Re-asserts the columns an approval can move, only on rows
-- unchanged since the run's own write: a row a renewal, cancel or payment moved
-- later keeps its state (restoring could make a paid period due again) and its
-- image stays unrestored. Updates in place: identity, FK columns and
-- deleted_at/destructive_run_id (prune's) are never rewritten.
WITH restorable AS (
    SELECT b.id, b.row_id, b.before
    FROM billing.destructive_run_before_images b
    JOIN billing.subscriptions s ON s.merchant_id = b.merchant_id AND s.id = b.row_id
    WHERE b.merchant_id = sqlc.arg(merchant_id)::uuid
      AND b.destructive_run_id = sqlc.arg(run_id)::uuid
      AND b.table_name = 'subscriptions'
      AND b.restored_at IS NULL
      AND s.lifecycle_rev = b.after_lifecycle_rev
      -- A row prune has since tombstoned is prune's to reverse.
      AND s.deleted_at IS NULL
      AND s.id = ANY(sqlc.arg(ids)::uuid[])
    FOR NO KEY UPDATE OF s
), marked AS (
    UPDATE billing.destructive_run_before_images i
    SET restored_at = sqlc.arg(now)::timestamptz
    FROM restorable r
    WHERE i.merchant_id = sqlc.arg(merchant_id)::uuid AND i.id = r.id
)
UPDATE billing.subscriptions s
SET lifecycle_rev            = s.lifecycle_rev + 1,
    status                   = (b.before->>'status'),
    current_period_starts_at = (b.before->>'current_period_starts_at')::timestamptz,
    current_period_ends_at   = (b.before->>'current_period_ends_at')::timestamptz,
    ended_at                 = (b.before->>'ended_at')::timestamptz,
    grace_ends_at            = (b.before->>'grace_ends_at')::timestamptz,
    last_retry_at            = (b.before->>'last_retry_at')::timestamptz,
    retry_attempts           = (b.before->>'retry_attempts')::integer,
    next_retry_at            = (b.before->>'next_retry_at')::timestamptz,
    retry_advised_at         = (b.before->>'retry_advised_at')::timestamptz,
    resumed_at               = (b.before->>'resumed_at')::timestamptz,
    canceled_at             = (b.before->>'canceled_at')::timestamptz,
    cancel_type              = b.before->>'cancel_type',
    cancel_feedback          = b.before->>'cancel_feedback',
    deletion_scheduled_at    = (b.before->>'deletion_scheduled_at')::timestamptz,
    provider_ended_at        = (b.before->>'provider_ended_at')::timestamptz,
    -- A correction's price and start.
    price_id                 = (b.before->>'price_id')::uuid,
    product_id               = (b.before->>'product_id')::uuid,
    access_duration_hours_snapshot   = (b.before->>'access_duration_hours_snapshot')::integer,
    provider_access_default_snapshot = (b.before->>'provider_access_default_snapshot')::boolean,
    -- A start a read has settled stays: a read row always has one.
    started_at               = COALESCE((b.before->>'started_at')::timestamptz, CASE WHEN s.provider_read_at IS NOT NULL THEN s.started_at END),
    unverified_reason        = CASE WHEN b.before->>'status' = 'unverified'
        THEN COALESCE(CASE WHEN s.status = 'unverified' THEN s.unverified_reason END, 'awaiting_provider') END,
    tier_group               = (SELECT p.tier_group FROM billing.products p WHERE p.merchant_id = s.merchant_id AND p.id = (b.before->>'product_id')::uuid FOR SHARE),
    row_version              = s.row_version + 1,
    updated_at               = sqlc.arg(now)::timestamptz
FROM restorable b
WHERE s.merchant_id = sqlc.arg(merchant_id)::uuid
  AND s.id = b.row_id
RETURNING s.*;

-- name: RestoreAccessEndsFromBeforeImages :many
-- Gives the windows this run captured their end back, for the subscriptions
-- the reverse restored: only a window still live whose end the run shortened.
-- A revoked or removed window stays as it is.
WITH restorable AS (
    SELECT b.id, b.row_id, (b.before->>'ends_at')::timestamptz AS ends_at
    FROM billing.destructive_run_before_images b
    JOIN billing.destructive_run_before_images sub ON sub.merchant_id = b.merchant_id
      AND sub.destructive_run_id = b.destructive_run_id AND sub.table_name = 'subscriptions'
      AND sub.row_id::text = b.before->>'source_id' AND sub.restored_at IS NOT NULL
    JOIN billing.product_access e ON e.merchant_id = b.merchant_id AND e.id = b.row_id
    WHERE b.merchant_id = sqlc.arg(merchant_id)::uuid
      AND b.destructive_run_id = sqlc.arg(run_id)::uuid
      AND b.table_name = 'product_access'
      AND b.restored_at IS NULL
      AND e.revoked_at IS NULL AND e.deleted_at IS NULL
      AND e.ends_at IS NOT NULL
      AND (b.before->>'ends_at' IS NULL OR e.ends_at < (b.before->>'ends_at')::timestamptz)
    FOR UPDATE OF e
), marked AS (
    UPDATE billing.destructive_run_before_images i
    SET restored_at = sqlc.arg(now)::timestamptz
    FROM restorable r
    WHERE i.merchant_id = sqlc.arg(merchant_id)::uuid AND i.id = r.id
)
UPDATE billing.product_access e
SET ends_at = r.ends_at,
    updated_at = sqlc.arg(now)::timestamptz
FROM restorable r
WHERE e.merchant_id = sqlc.arg(merchant_id)::uuid AND e.id = r.row_id
RETURNING e.id;

-- name: CountBeforeImagesForRun :one
SELECT
    count(*) FILTER (WHERE table_name = 'subscriptions')::bigint AS subscriptions,
    count(*) FILTER (WHERE table_name = 'subscriptions' AND restored_at IS NULL)::bigint AS subscriptions_unrestored,
    count(*) FILTER (WHERE table_name = 'product_access')::bigint AS product_access
FROM billing.destructive_run_before_images
WHERE merchant_id = sqlc.arg(merchant_id)::uuid
  AND destructive_run_id = sqlc.arg(run_id)::uuid;
