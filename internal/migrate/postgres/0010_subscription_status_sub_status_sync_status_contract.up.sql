-- Replace the 6-value subscription status enum (pending, active, past_due,
-- awaiting_method, canceled, unverified) and unverified_reason with 3
-- top-level lifecycle statuses (active, past_due, ended), nullable sub_status
-- for granular detail, and orthogonal sync_status (verified, unverified,
-- unconfirmed).

-- 1. Add sub_status and sync_status to billing.subscriptions, convert existing
--    rows in place, drop unverified_reason, and update CHECK constraints.
ALTER TABLE billing.subscriptions
    ADD COLUMN sub_status text,
    ADD COLUMN sync_status text NOT NULL DEFAULT 'verified',
    DROP CONSTRAINT subscriptions_status_check,
    DROP CONSTRAINT subscriptions_canceled_has_type_check,
    DROP CONSTRAINT subscriptions_canceled_ended_check,
    DROP CONSTRAINT subscriptions_provider_ended_canceled_check,
    DROP CONSTRAINT subscriptions_stop_pending_canceled_check,
    DROP CONSTRAINT subscriptions_unverified_reason_check;

UPDATE billing.subscriptions
SET
    sync_status = CASE
        WHEN status = 'unverified' AND unverified_reason = 'unconfirmed' THEN 'unconfirmed'
        WHEN status = 'unverified' THEN 'unverified'
        ELSE 'verified'
    END,
    sub_status = CASE
        WHEN status = 'awaiting_method' THEN 'awaiting_method'
        WHEN status = 'past_due' THEN 'retrying'
        WHEN status = 'canceled' THEN CASE cancel_type
            WHEN 'user' THEN 'user_cancel'
            WHEN 'merchant' THEN 'merchant_cancel'
            WHEN 'expired' THEN 'dunning_exhausted'
            WHEN 'chargeback' THEN 'chargeback'
            WHEN 'upgrade' THEN 'upgrade'
            WHEN 'provider' THEN 'provider_ended'
            ELSE 'legacy_unknown'
        END
        WHEN status = 'pending' THEN 'legacy_unknown'
        ELSE NULL
    END,
    cancel_type = CASE
        WHEN status = 'pending' THEN COALESCE(cancel_type, 'unknown')
        ELSE cancel_type
    END,
    ended_at = CASE
        WHEN status = 'pending' THEN COALESCE(ended_at, updated_at)
        ELSE ended_at
    END,
    current_period_ends_at = CASE
        WHEN status = 'awaiting_method' AND current_period_ends_at IS NULL THEN updated_at
        ELSE current_period_ends_at
    END,
    status = CASE
        WHEN status = 'canceled' THEN 'ended'
        WHEN status = 'awaiting_method' THEN 'past_due'
        WHEN status = 'unverified' THEN 'active'
        WHEN status = 'pending' THEN 'ended'
        ELSE status
    END;

ALTER TABLE billing.subscriptions
    DROP COLUMN unverified_reason,
    ADD CONSTRAINT subscriptions_status_check
        CHECK (status IN ('active', 'past_due', 'ended')),
    ADD CONSTRAINT subscriptions_sub_status_check CHECK (
        (status = 'active' AND sub_status IS NULL)
        OR (status = 'past_due' AND (sub_status IS NULL OR sub_status IN ('retrying', 'awaiting_method', 'resumed_backlog', 'issuer_deferred')))
        OR (status = 'ended' AND sub_status IN ('user_cancel', 'merchant_cancel', 'dunning_exhausted', 'unpaid_cutoff', 'provider_ended', 'chargeback', 'refund', 'upgrade', 'legacy_unknown'))
    ),
    ADD CONSTRAINT subscriptions_sync_status_check
        CHECK (sync_status IN ('verified', 'unverified', 'unconfirmed')),
    ADD CONSTRAINT subscriptions_canceled_has_type_check
        CHECK ((status <> 'ended' AND NOT cancel_at_period_end) OR cancel_type IS NOT NULL),
    ADD CONSTRAINT subscriptions_canceled_ended_check
        CHECK (status <> 'ended' OR ended_at IS NOT NULL OR provider_read_at IS NULL),
    ADD CONSTRAINT subscriptions_provider_ended_canceled_check
        CHECK (status = 'ended' OR cancel_at_period_end OR provider_ended_at IS NULL),
    ADD CONSTRAINT subscriptions_stop_pending_canceled_check
        CHECK (status = 'ended' OR cancel_at_period_end OR deletion_scheduled_at IS NULL);

COMMENT ON COLUMN billing.subscriptions.status IS 'Top-level lifecycle: active = live paid term (will not renew when cancel_at_period_end is true); past_due = renewal unpaid, in recovery; ended = permanently over, never rebills again. Provider vocabulary is mapped onto this set at the boundary.';
COMMENT ON COLUMN billing.subscriptions.sub_status IS 'Granular detail within status: NULL on active; retrying, awaiting_method, resumed_backlog or issuer_deferred on past_due; user_cancel, merchant_cancel, dunning_exhausted, unpaid_cutoff, provider_ended, chargeback, refund, upgrade or legacy_unknown on ended.';
COMMENT ON COLUMN billing.subscriptions.sync_status IS 'Orthogonal provider-sync posture: verified = confirmed against the PSP or engine-owned; unverified = imported or flagged dirty and awaiting a PSP read; unconfirmed = PSP read ran but the schedule was paused, ambiguous or errored.';

-- 2. Update billing.subscriptions partial indexes and add sync_status Ops index.
DROP INDEX billing.subscriptions_current_period_ends_at_engine_due_global_idx;
CREATE INDEX subscriptions_current_period_ends_at_engine_due_global_idx
    ON billing.subscriptions (current_period_ends_at, merchant_id)
    WHERE collection_policy = 'engine'
      AND (status = 'active' OR (status = 'past_due' AND sub_status = 'awaiting_method'))
      AND deleted_at IS NULL;

DROP INDEX billing.subscriptions_current_period_ends_at_period_overdue_idx;
CREATE INDEX subscriptions_current_period_ends_at_period_overdue_idx
    ON billing.subscriptions (current_period_ends_at)
    WHERE status = 'active' AND sync_status = 'verified';

DROP INDEX billing.subscriptions_customer_id_product_id_key;
CREATE UNIQUE INDEX subscriptions_customer_id_product_id_key
    ON billing.subscriptions (merchant_id, customer_id, product_id)
    WHERE collection_policy = 'engine'
      AND deleted_at IS NULL
      AND (status IN ('active', 'past_due') OR deletion_scheduled_at IS NOT NULL);

DROP INDEX billing.subscriptions_customer_id_tier_group_key;
CREATE UNIQUE INDEX subscriptions_customer_id_tier_group_key
    ON billing.subscriptions (merchant_id, customer_id, tier_group)
    WHERE collection_policy = 'engine'
      AND tier_group IS NOT NULL
      AND deleted_at IS NULL
      AND (status IN ('active', 'past_due') OR deletion_scheduled_at IS NOT NULL);

DROP INDEX billing.subscriptions_payment_method_id_current_period_ends_at_idx;
CREATE INDEX subscriptions_payment_method_id_current_period_ends_at_idx
    ON billing.subscriptions (merchant_id, payment_method_id, current_period_ends_at)
    WHERE deleted_at IS NULL
      AND payment_method_id IS NOT NULL
      AND status IN ('active', 'past_due');

DROP INDEX billing.subscriptions_status_idx;
CREATE INDEX subscriptions_status_idx
    ON billing.subscriptions (merchant_id, status, current_period_ends_at)
    WHERE deleted_at IS NULL AND status <> 'ended';

CREATE INDEX subscriptions_sync_status_unverified_idx
    ON billing.subscriptions (merchant_id, sync_status, updated_at)
    WHERE sync_status <> 'verified' AND deleted_at IS NULL;
COMMENT ON INDEX billing.subscriptions_sync_status_unverified_idx IS 'Subscriptions awaiting provider verification or confirmation, for Ops and health queries.';

-- 3. Update billing.subscription_is_live_engine to the 3-status lifecycle.
CREATE OR REPLACE FUNCTION billing.subscription_is_live_engine(
    p_policy text,
    p_status text,
    p_deleted_at timestamptz,
    p_deletion_scheduled_at timestamptz
) RETURNS boolean
LANGUAGE sql IMMUTABLE PARALLEL SAFE AS $$
    SELECT p_policy = 'engine'
       AND p_deleted_at IS NULL
       AND (p_status IN ('active', 'past_due')
            OR p_deletion_scheduled_at IS NOT NULL);
$$;

-- 4. Update billing.subscription_changes with sub_status and sync_status
--    columns, migrate existing transition rows, and update CHECKs and indexes.
ALTER TABLE billing.subscription_changes
    ADD COLUMN from_sub_status text,
    ADD COLUMN to_sub_status text,
    ADD COLUMN from_sync_status text,
    ADD COLUMN to_sync_status text,
    DROP CONSTRAINT subscription_changes_from_status_check,
    DROP CONSTRAINT subscription_changes_to_status_check,
    DROP CONSTRAINT subscription_changes_real_transition_check;

ALTER TABLE billing.subscription_changes DISABLE TRIGGER immutable_subscription_changes;

UPDATE billing.subscription_changes
SET
    from_sub_status = CASE
        WHEN from_status = 'awaiting_method' THEN 'awaiting_method'
        WHEN from_status = 'past_due' THEN 'retrying'
        ELSE NULL
    END,
    to_sub_status = CASE
        WHEN to_status = 'awaiting_method' THEN 'awaiting_method'
        WHEN to_status = 'past_due' THEN 'retrying'
        WHEN to_status = 'canceled' THEN CASE cancel_type
            WHEN 'user' THEN 'user_cancel'
            WHEN 'merchant' THEN 'merchant_cancel'
            WHEN 'expired' THEN 'dunning_exhausted'
            WHEN 'chargeback' THEN 'chargeback'
            WHEN 'upgrade' THEN 'upgrade'
            WHEN 'provider' THEN 'provider_ended'
            ELSE 'legacy_unknown'
        END
        WHEN to_status = 'pending' THEN 'legacy_unknown'
        ELSE NULL
    END,
    from_sync_status = CASE
        WHEN from_status = 'unverified' THEN 'unverified'
        WHEN from_status IS NOT NULL THEN 'verified'
        ELSE NULL
    END,
    to_sync_status = CASE
        WHEN to_status = 'unverified' THEN 'unverified'
        WHEN to_status IS NOT NULL THEN 'verified'
        ELSE NULL
    END,
    from_status = CASE from_status
        WHEN 'canceled' THEN 'ended'
        WHEN 'awaiting_method' THEN 'past_due'
        WHEN 'unverified' THEN 'active'
        WHEN 'pending' THEN 'ended'
        ELSE from_status
    END,
    to_status = CASE to_status
        WHEN 'canceled' THEN 'ended'
        WHEN 'awaiting_method' THEN 'past_due'
        WHEN 'unverified' THEN 'active'
        WHEN 'pending' THEN 'ended'
        ELSE to_status
    END
WHERE kind = 'status';

ALTER TABLE billing.subscription_changes ENABLE TRIGGER immutable_subscription_changes;

ALTER TABLE billing.subscription_changes
    ADD CONSTRAINT subscription_changes_from_status_check
        CHECK (from_status IN ('active', 'past_due', 'ended')),
    ADD CONSTRAINT subscription_changes_to_status_check
        CHECK (to_status IN ('active', 'past_due', 'ended')),
    ADD CONSTRAINT subscription_changes_from_sub_status_check
        CHECK (from_sub_status IN ('retrying', 'awaiting_method', 'resumed_backlog', 'issuer_deferred', 'user_cancel', 'merchant_cancel', 'dunning_exhausted', 'unpaid_cutoff', 'provider_ended', 'chargeback', 'refund', 'upgrade', 'legacy_unknown')),
    ADD CONSTRAINT subscription_changes_to_sub_status_check
        CHECK (to_sub_status IN ('retrying', 'awaiting_method', 'resumed_backlog', 'issuer_deferred', 'user_cancel', 'merchant_cancel', 'dunning_exhausted', 'unpaid_cutoff', 'provider_ended', 'chargeback', 'refund', 'upgrade', 'legacy_unknown')),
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

DROP INDEX billing.subscription_changes_unverified_status_idx;
CREATE INDEX subscription_changes_unverified_status_idx
    ON billing.subscription_changes (merchant_id, subscription_id)
    WHERE kind = 'status' AND to_sync_status IN ('unverified', 'unconfirmed');
COMMENT ON INDEX billing.subscription_changes_unverified_status_idx IS 'Subscriptions ever recorded as unverified or unconfirmed, for unconfirmed MRR snapshots.';

DROP INDEX billing.subscription_changes_customer_cancel_idx;
CREATE INDEX subscription_changes_customer_cancel_idx
    ON billing.subscription_changes (occurred_at, merchant_id)
    WHERE kind = 'status' AND to_status = 'ended' AND origin = 'user';
