-- Revert 0010_subscription_status_sub_status_sync_status_contract.up.sql.

-- 4. Restore billing.subscription_changes indexes, CHECK constraints, and old status values.
DROP INDEX billing.subscription_changes_customer_cancel_idx;
CREATE INDEX subscription_changes_customer_cancel_idx
    ON billing.subscription_changes (occurred_at, merchant_id)
    WHERE kind = 'status' AND to_status = 'canceled' AND origin = 'user';

DROP INDEX billing.subscription_changes_unverified_status_idx;
CREATE INDEX subscription_changes_unverified_status_idx
    ON billing.subscription_changes (merchant_id, subscription_id)
    WHERE kind = 'status' AND to_status = 'unverified';
COMMENT ON INDEX billing.subscription_changes_unverified_status_idx IS 'Subscriptions ever recorded as unverified, for unconfirmed MRR snapshots.';

ALTER TABLE billing.subscription_changes
    DROP CONSTRAINT subscription_changes_real_transition_check,
    DROP CONSTRAINT subscription_changes_to_sync_status_check,
    DROP CONSTRAINT subscription_changes_from_sync_status_check,
    DROP CONSTRAINT subscription_changes_to_sub_status_check,
    DROP CONSTRAINT subscription_changes_from_sub_status_check,
    DROP CONSTRAINT subscription_changes_to_status_check,
    DROP CONSTRAINT subscription_changes_from_status_check;

ALTER TABLE billing.subscription_changes DISABLE TRIGGER immutable_subscription_changes;

UPDATE billing.subscription_changes
SET
    from_status = CASE
        WHEN from_sync_status IN ('unverified', 'unconfirmed') THEN 'unverified'
        WHEN from_status = 'past_due' AND from_sub_status = 'awaiting_method' THEN 'awaiting_method'
        WHEN from_status = 'ended' THEN 'canceled'
        ELSE from_status
    END,
    to_status = CASE
        WHEN to_sync_status IN ('unverified', 'unconfirmed') THEN 'unverified'
        WHEN to_status = 'past_due' AND to_sub_status = 'awaiting_method' THEN 'awaiting_method'
        WHEN to_status = 'ended' THEN 'canceled'
        ELSE to_status
    END
WHERE kind = 'status';

ALTER TABLE billing.subscription_changes ENABLE TRIGGER immutable_subscription_changes;

ALTER TABLE billing.subscription_changes
    DROP COLUMN to_sync_status,
    DROP COLUMN from_sync_status,
    DROP COLUMN to_sub_status,
    DROP COLUMN from_sub_status,
    ADD CONSTRAINT subscription_changes_from_status_check
        CHECK (from_status IN ('pending', 'active', 'past_due', 'awaiting_method', 'canceled', 'unverified')),
    ADD CONSTRAINT subscription_changes_to_status_check
        CHECK (to_status IN ('pending', 'active', 'past_due', 'awaiting_method', 'canceled', 'unverified')),
    ADD CONSTRAINT subscription_changes_real_transition_check CHECK (
        kind <> 'status'
        OR from_status IS DISTINCT FROM to_status
        OR from_current_period_ends_at IS DISTINCT FROM to_current_period_ends_at
        OR decision IN ('cancel', 'resume', 'reinstate')
        OR cancel_type IS NOT NULL
    );

-- 3. Restore billing.subscription_is_live_engine.
CREATE OR REPLACE FUNCTION billing.subscription_is_live_engine(
    p_policy text,
    p_status text,
    p_deleted_at timestamptz,
    p_deletion_scheduled_at timestamptz
) RETURNS boolean
LANGUAGE sql IMMUTABLE PARALLEL SAFE AS $$
    SELECT p_policy = 'engine'
       AND p_deleted_at IS NULL
       AND (p_status IN ('active', 'pending', 'past_due', 'awaiting_method', 'unverified')
            OR p_deletion_scheduled_at IS NOT NULL);
$$;

-- 2. Restore billing.subscriptions partial indexes and drop sync_status index.
DROP INDEX billing.subscriptions_sync_status_unverified_idx;

DROP INDEX billing.subscriptions_status_idx;
CREATE INDEX subscriptions_status_idx
    ON billing.subscriptions (merchant_id, status, current_period_ends_at)
    WHERE deleted_at IS NULL AND status <> 'canceled';

DROP INDEX billing.subscriptions_payment_method_id_current_period_ends_at_idx;
CREATE INDEX subscriptions_payment_method_id_current_period_ends_at_idx
    ON billing.subscriptions (merchant_id, payment_method_id, current_period_ends_at)
    WHERE deleted_at IS NULL
      AND payment_method_id IS NOT NULL
      AND status IN ('active', 'past_due', 'awaiting_method');

DROP INDEX billing.subscriptions_customer_id_tier_group_key;
CREATE UNIQUE INDEX subscriptions_customer_id_tier_group_key
    ON billing.subscriptions (merchant_id, customer_id, tier_group)
    WHERE collection_policy = 'engine'
      AND tier_group IS NOT NULL
      AND deleted_at IS NULL
      AND (status IN ('active', 'pending', 'past_due', 'awaiting_method', 'unverified') OR deletion_scheduled_at IS NOT NULL);

DROP INDEX billing.subscriptions_customer_id_product_id_key;
CREATE UNIQUE INDEX subscriptions_customer_id_product_id_key
    ON billing.subscriptions (merchant_id, customer_id, product_id)
    WHERE collection_policy = 'engine'
      AND deleted_at IS NULL
      AND (status IN ('active', 'pending', 'past_due', 'awaiting_method', 'unverified') OR deletion_scheduled_at IS NOT NULL);

DROP INDEX billing.subscriptions_current_period_ends_at_period_overdue_idx;
CREATE INDEX subscriptions_current_period_ends_at_period_overdue_idx
    ON billing.subscriptions (current_period_ends_at)
    WHERE status = 'active';

DROP INDEX billing.subscriptions_current_period_ends_at_engine_due_global_idx;
CREATE INDEX subscriptions_current_period_ends_at_engine_due_global_idx
    ON billing.subscriptions (current_period_ends_at, merchant_id)
    WHERE collection_policy = 'engine'
      AND status IN ('active', 'awaiting_method')
      AND deleted_at IS NULL;

-- 1. Restore unverified_reason and old 6-status CHECK constraints on billing.subscriptions.
ALTER TABLE billing.subscriptions
    ADD COLUMN unverified_reason text,
    DROP CONSTRAINT subscriptions_stop_pending_canceled_check,
    DROP CONSTRAINT subscriptions_provider_ended_canceled_check,
    DROP CONSTRAINT subscriptions_canceled_ended_check,
    DROP CONSTRAINT subscriptions_canceled_has_type_check,
    DROP CONSTRAINT subscriptions_sync_status_check,
    DROP CONSTRAINT subscriptions_sub_status_check,
    DROP CONSTRAINT subscriptions_status_check;

UPDATE billing.subscriptions
SET
    unverified_reason = CASE
        WHEN sync_status = 'unconfirmed' THEN 'unconfirmed'
        WHEN sync_status = 'unverified' THEN 'awaiting_provider'
        ELSE NULL
    END,
    status = CASE
        WHEN sync_status IN ('unverified', 'unconfirmed') THEN 'unverified'
        WHEN status = 'past_due' AND sub_status = 'awaiting_method' THEN 'awaiting_method'
        WHEN status = 'ended' THEN 'canceled'
        ELSE status
    END;

ALTER TABLE billing.subscriptions
    DROP COLUMN sync_status,
    DROP COLUMN sub_status,
    ADD CONSTRAINT subscriptions_status_check
        CHECK (status IN ('pending', 'active', 'past_due', 'awaiting_method', 'canceled', 'unverified')),
    ADD CONSTRAINT subscriptions_canceled_has_type_check
        CHECK ((status <> 'canceled' AND NOT cancel_at_period_end) OR cancel_type IS NOT NULL),
    ADD CONSTRAINT subscriptions_canceled_ended_check
        CHECK (status <> 'canceled' OR ended_at IS NOT NULL OR provider_read_at IS NULL),
    ADD CONSTRAINT subscriptions_provider_ended_canceled_check
        CHECK (status = 'canceled' OR cancel_at_period_end OR provider_ended_at IS NULL),
    ADD CONSTRAINT subscriptions_stop_pending_canceled_check
        CHECK (status = 'canceled' OR cancel_at_period_end OR deletion_scheduled_at IS NULL),
    ADD CONSTRAINT subscriptions_unverified_reason_check
        CHECK ((status = 'unverified') = (unverified_reason IS NOT NULL) AND (unverified_reason IS NULL OR unverified_reason IN ('awaiting_provider', 'unconfirmed')));

COMMENT ON COLUMN billing.subscriptions.status IS 'Local lifecycle: pending = not started; active = paid period running (will not renew when cancel_at_period_end is true); past_due/awaiting_method = renewal collection in progress; unverified = the provider must tell us; canceled = ended, never rebills again, with cancel_type saying why. Provider vocabulary is mapped onto this set at the boundary.';
COMMENT ON COLUMN billing.subscriptions.unverified_reason IS 'Why an unverified subscription is: awaiting_provider (no read of its provider since it became unverified: our record is stale) or unconfirmed (its provider was read and could not tell). NULL unless unverified.';
