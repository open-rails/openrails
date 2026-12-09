-- Drop billing.subscriptions.sync_status, billing.subscriptions.provider_ended_at,
-- and billing.subscription_changes.{from_sync_status,to_sync_status}.
-- Provider truth now lives in billing.provider_schedules and unread imported
-- subscriptions are identified directly by provider_read_at IS NULL.

-- 1. Backfill provider_read_at on live non-engine subscriptions that were
--    previously marked sync_status = 'verified' without a read timestamp.
UPDATE billing.subscriptions
SET provider_read_at = COALESCE(provider_read_at, updated_at)
WHERE collection_policy <> 'engine'
  AND provider_read_at IS NULL
  AND sync_status = 'verified'
  AND status <> 'ended';

-- 2. Drop sync_status and provider_ended_at from billing.subscriptions and
--    update partial indexes.
DROP INDEX billing.subscriptions_sync_status_unverified_idx;

DROP INDEX billing.subscriptions_current_period_ends_at_period_overdue_idx;
CREATE INDEX subscriptions_current_period_ends_at_period_overdue_idx
    ON billing.subscriptions (current_period_ends_at)
    WHERE status = 'active' AND (collection_policy = 'engine' OR provider_read_at IS NOT NULL);

ALTER TABLE billing.subscriptions
    DROP CONSTRAINT subscriptions_sync_status_check,
    DROP CONSTRAINT subscriptions_provider_ended_canceled_check,
    DROP COLUMN sync_status,
    DROP COLUMN provider_ended_at;

-- 3. Drop sync_status transition columns and index from billing.subscription_changes.
DROP INDEX billing.subscription_changes_unverified_status_idx;

ALTER TABLE billing.subscription_changes
    DROP CONSTRAINT subscription_changes_from_sync_status_check,
    DROP CONSTRAINT subscription_changes_to_sync_status_check,
    DROP CONSTRAINT subscription_changes_real_transition_check;

ALTER TABLE billing.subscription_changes DISABLE TRIGGER immutable_subscription_changes;
ALTER TABLE billing.subscription_changes DISABLE TRIGGER retained_subscription_changes;

DELETE FROM billing.subscription_changes
WHERE kind = 'status'
  AND from_status IS NOT DISTINCT FROM to_status
  AND from_sub_status IS NOT DISTINCT FROM to_sub_status
  AND from_current_period_ends_at IS NOT DISTINCT FROM to_current_period_ends_at
  AND (decision IS NULL OR decision NOT IN ('cancel', 'resume', 'reinstate'))
  AND cancel_type IS NULL;

ALTER TABLE billing.subscription_changes ENABLE TRIGGER retained_subscription_changes;
ALTER TABLE billing.subscription_changes ENABLE TRIGGER immutable_subscription_changes;

ALTER TABLE billing.subscription_changes
    DROP COLUMN from_sync_status,
    DROP COLUMN to_sync_status,
    ADD CONSTRAINT subscription_changes_real_transition_check CHECK (
        kind <> 'status'
        OR from_status IS DISTINCT FROM to_status
        OR from_sub_status IS DISTINCT FROM to_sub_status
        OR from_current_period_ends_at IS DISTINCT FROM to_current_period_ends_at
        OR decision IN ('cancel', 'resume', 'reinstate')
        OR cancel_type IS NOT NULL
    );
