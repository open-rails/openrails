-- Restore billing.subscriptions.{sync_status,provider_ended_at} and
-- billing.subscription_changes.{from_sync_status,to_sync_status}.

ALTER TABLE billing.subscription_changes
    ADD COLUMN from_sync_status text,
    ADD COLUMN to_sync_status text,
    DROP CONSTRAINT subscription_changes_real_transition_check,
    ADD CONSTRAINT subscription_changes_from_sync_status_check
        CHECK (from_sync_status IN ('verified', 'unverified', 'unconfirmed')),
    ADD CONSTRAINT subscription_changes_to_sync_status_check
        CHECK (to_sync_status IN ('verified', 'unverified', 'unconfirmed')),
    ADD CONSTRAINT subscription_changes_real_transition_check CHECK (
        kind <> 'status'
        OR from_status IS DISTINCT FROM to_status
        OR from_sub_status IS DISTINCT FROM to_sub_status
        OR from_sync_status IS DISTINCT FROM to_sync_status
        OR from_current_period_ends_at IS DISTINCT FROM to_current_period_ends_at
        OR decision IN ('cancel', 'resume', 'reinstate')
        OR cancel_type IS NOT NULL
    );

CREATE INDEX subscription_changes_unverified_status_idx
    ON billing.subscription_changes (merchant_id, subscription_id)
    WHERE kind = 'status' AND to_sync_status IN ('unverified', 'unconfirmed');
COMMENT ON INDEX billing.subscription_changes_unverified_status_idx IS 'Subscriptions ever recorded as unverified or unconfirmed, for unconfirmed MRR snapshots.';

ALTER TABLE billing.subscriptions
    ADD COLUMN sync_status text NOT NULL DEFAULT 'verified',
    ADD COLUMN provider_ended_at timestamptz,
    ADD CONSTRAINT subscriptions_sync_status_check
        CHECK (sync_status IN ('verified', 'unverified', 'unconfirmed')),
    ADD CONSTRAINT subscriptions_provider_ended_canceled_check
        CHECK (status = 'ended' OR cancel_at_period_end OR provider_ended_at IS NULL);

COMMENT ON COLUMN billing.subscriptions.sync_status IS 'Orthogonal provider-sync posture: verified = confirmed against the PSP or engine-owned; unverified = imported or flagged dirty and awaiting a PSP read; unconfirmed = PSP read ran but the schedule was paused, ambiguous or errored.';
COMMENT ON COLUMN billing.subscriptions.provider_ended_at IS 'When OpenRails ended the subscription at its provider ahead of its paid period''s end: a Stripe subscription canceled while not paid up, or found delinquent when its cancel is sent, is ended at once, which stops the retries of its open invoice. Set, the cancel is final; access still runs to current_period_ends_at or ended_at. NULL otherwise.';

DROP INDEX billing.subscriptions_current_period_ends_at_period_overdue_idx;
CREATE INDEX subscriptions_current_period_ends_at_period_overdue_idx
    ON billing.subscriptions (current_period_ends_at)
    WHERE status = 'active' AND sync_status = 'verified';

CREATE INDEX subscriptions_sync_status_unverified_idx
    ON billing.subscriptions (merchant_id, sync_status, updated_at)
    WHERE sync_status <> 'verified' AND deleted_at IS NULL;
COMMENT ON INDEX billing.subscriptions_sync_status_unverified_idx IS 'Subscriptions awaiting provider verification or confirmation, for Ops and health queries.';
