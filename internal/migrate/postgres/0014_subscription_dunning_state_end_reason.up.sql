-- Replace sub_status and cancel_type (plus provider_schedules.cancel_kind)
-- with orthogonal dunning_state (past_due recovery phase) and end_reason
-- (why an ended or period-end-canceling subscription ends).

-- 1. billing.subscriptions: add dunning_state & end_reason, backfill in place,
--    drop old index/constraints/columns, and enforce orthogonal CHECK invariants.
ALTER TABLE billing.subscriptions
    ADD COLUMN dunning_state text,
    ADD COLUMN end_reason text;

UPDATE billing.subscriptions
SET dunning_state = CASE
        WHEN status = 'past_due'
         AND sub_status IN ('retrying', 'awaiting_method', 'resumed_backlog', 'issuer_deferred')
        THEN sub_status
        ELSE NULL
    END,
    end_reason = CASE
        WHEN status = 'ended' OR cancel_at_period_end THEN
            CASE
                WHEN sub_status = 'user_cancel' THEN 'user'
                WHEN sub_status = 'merchant_cancel' THEN 'merchant'
                WHEN sub_status = 'dunning_exhausted' THEN 'dunning_exhausted'
                WHEN sub_status = 'unpaid_cutoff' THEN 'unpaid_cutoff'
                WHEN sub_status = 'provider_ended' THEN 'provider_ended'
                WHEN sub_status = 'chargeback' THEN 'chargeback'
                WHEN sub_status = 'refund' THEN 'refund'
                WHEN sub_status = 'upgrade' THEN 'upgrade'
                ELSE
                    CASE cancel_type
                        WHEN 'user' THEN 'user'
                        WHEN 'merchant' THEN 'merchant'
                        WHEN 'expired' THEN 'dunning_exhausted'
                        WHEN 'chargeback' THEN 'chargeback'
                        WHEN 'upgrade' THEN 'upgrade'
                        WHEN 'provider' THEN 'provider_ended'
                        WHEN 'abandoned' THEN 'abandoned'
                        ELSE 'unknown'
                    END
            END
        ELSE NULL
    END
WHERE status IN ('past_due', 'ended')
   OR cancel_at_period_end;

DROP INDEX billing.subscriptions_current_period_ends_at_engine_due_global_idx;

ALTER TABLE billing.subscriptions
    DROP CONSTRAINT subscriptions_sub_status_check,
    DROP CONSTRAINT subscriptions_cancel_type_check,
    DROP CONSTRAINT subscriptions_canceled_has_type_check,
    DROP CONSTRAINT subscriptions_cancel_at_period_end_check,
    DROP COLUMN sub_status,
    DROP COLUMN cancel_type,
    ADD CONSTRAINT subscriptions_dunning_state_check CHECK (
        (status = 'past_due' AND (dunning_state IS NULL OR dunning_state IN ('retrying', 'awaiting_method', 'resumed_backlog', 'issuer_deferred')))
        OR (status <> 'past_due' AND dunning_state IS NULL)
    ),
    ADD CONSTRAINT subscriptions_end_reason_check CHECK (
        ((status = 'ended' OR cancel_at_period_end) AND end_reason IS NOT NULL AND end_reason IN (
            'user', 'merchant', 'dunning_exhausted', 'unpaid_cutoff',
            'provider_ended', 'chargeback', 'refund', 'upgrade', 'abandoned', 'unknown'
        ))
        OR (status <> 'ended' AND NOT cancel_at_period_end AND end_reason IS NULL)
    ),
    ADD CONSTRAINT subscriptions_cancel_at_period_end_check CHECK (
        NOT cancel_at_period_end
        OR (status = 'active' AND canceled_at IS NOT NULL AND end_reason IS NOT NULL AND ended_at IS NULL AND current_period_ends_at IS NOT NULL)
    );

CREATE INDEX subscriptions_current_period_ends_at_engine_due_global_idx
    ON billing.subscriptions (current_period_ends_at, merchant_id)
    WHERE collection_policy = 'engine'
      AND (status = 'active' OR (status = 'past_due' AND dunning_state = 'awaiting_method'))
      AND deleted_at IS NULL;

COMMENT ON COLUMN billing.subscriptions.dunning_state IS 'Recovery phase while status = past_due: retrying, awaiting_method, resumed_backlog or issuer_deferred; NULL otherwise.';
COMMENT ON COLUMN billing.subscriptions.end_reason IS 'Why an ended or cancel_at_period_end subscription ends: user, merchant, dunning_exhausted, unpaid_cutoff, provider_ended, chargeback, refund, upgrade, abandoned or unknown; NULL otherwise.';

-- 2. billing.subscription_changes: replace from_sub_status/to_sub_status/cancel_type
--    with from_dunning_state/to_dunning_state/end_reason.
ALTER TABLE billing.subscription_changes
    ADD COLUMN from_dunning_state text,
    ADD COLUMN to_dunning_state text,
    ADD COLUMN end_reason text;

ALTER TABLE billing.subscription_changes DISABLE TRIGGER immutable_subscription_changes;

UPDATE billing.subscription_changes
SET from_dunning_state = CASE
        WHEN from_sub_status IN ('retrying', 'awaiting_method', 'resumed_backlog', 'issuer_deferred')
        THEN from_sub_status
        ELSE NULL
    END,
    to_dunning_state = CASE
        WHEN to_sub_status IN ('retrying', 'awaiting_method', 'resumed_backlog', 'issuer_deferred')
        THEN to_sub_status
        ELSE NULL
    END,
    end_reason = CASE
        WHEN to_sub_status = 'user_cancel' THEN 'user'
        WHEN to_sub_status = 'merchant_cancel' THEN 'merchant'
        WHEN to_sub_status = 'dunning_exhausted' THEN 'dunning_exhausted'
        WHEN to_sub_status = 'unpaid_cutoff' THEN 'unpaid_cutoff'
        WHEN to_sub_status = 'provider_ended' THEN 'provider_ended'
        WHEN to_sub_status = 'chargeback' THEN 'chargeback'
        WHEN to_sub_status = 'refund' THEN 'refund'
        WHEN to_sub_status = 'upgrade' THEN 'upgrade'
        WHEN cancel_type IS NOT NULL THEN
            CASE cancel_type
                WHEN 'user' THEN 'user'
                WHEN 'merchant' THEN 'merchant'
                WHEN 'expired' THEN 'dunning_exhausted'
                WHEN 'chargeback' THEN 'chargeback'
                WHEN 'upgrade' THEN 'upgrade'
                WHEN 'provider' THEN 'provider_ended'
                WHEN 'abandoned' THEN 'abandoned'
                ELSE 'unknown'
            END
        WHEN to_sub_status = 'legacy_unknown' THEN 'unknown'
        ELSE NULL
    END
WHERE from_sub_status IS NOT NULL
   OR to_sub_status IS NOT NULL
   OR cancel_type IS NOT NULL;

ALTER TABLE billing.subscription_changes ENABLE TRIGGER immutable_subscription_changes;

ALTER TABLE billing.subscription_changes
    DROP CONSTRAINT subscription_changes_from_sub_status_check,
    DROP CONSTRAINT subscription_changes_to_sub_status_check,
    DROP CONSTRAINT subscription_changes_cancel_type_check,
    DROP CONSTRAINT subscription_changes_real_transition_check,
    DROP COLUMN from_sub_status,
    DROP COLUMN to_sub_status,
    DROP COLUMN cancel_type,
    ADD CONSTRAINT subscription_changes_from_dunning_state_check CHECK (
        from_dunning_state IN ('retrying', 'awaiting_method', 'resumed_backlog', 'issuer_deferred')
    ),
    ADD CONSTRAINT subscription_changes_to_dunning_state_check CHECK (
        to_dunning_state IN ('retrying', 'awaiting_method', 'resumed_backlog', 'issuer_deferred')
    ),
    ADD CONSTRAINT subscription_changes_end_reason_check CHECK (
        end_reason IN (
            'user', 'merchant', 'dunning_exhausted', 'unpaid_cutoff',
            'provider_ended', 'chargeback', 'refund', 'upgrade', 'abandoned', 'unknown'
        )
    ),
    ADD CONSTRAINT subscription_changes_real_transition_check CHECK (
        kind <> 'status'
        OR from_status IS DISTINCT FROM to_status
        OR from_dunning_state IS DISTINCT FROM to_dunning_state
        OR from_current_period_ends_at IS DISTINCT FROM to_current_period_ends_at
        OR decision IN ('cancel', 'resume', 'reinstate')
        OR end_reason IS NOT NULL
    );

COMMENT ON COLUMN billing.subscription_changes.end_reason IS 'The subscription''s end_reason at transition time; on a held provider cancel notice (decision notice_disputed), the reason that notice stated, with its detail in reason, kept for the end the provider''s read confirms.';

-- 3. billing.mrr_log: replace cancel_type with end_reason.
ALTER TABLE billing.mrr_log ADD COLUMN end_reason text;

ALTER TABLE billing.mrr_log DISABLE TRIGGER immutable_mrr_log;

UPDATE billing.mrr_log l
SET end_reason = CASE l.cancel_type
        WHEN 'user' THEN 'user'
        WHEN 'merchant' THEN CASE WHEN s.end_reason = 'refund' THEN 'refund' ELSE 'merchant' END
        WHEN 'expired' THEN CASE WHEN s.end_reason = 'unpaid_cutoff' THEN 'unpaid_cutoff' ELSE 'dunning_exhausted' END
        WHEN 'chargeback' THEN 'chargeback'
        WHEN 'upgrade' THEN 'upgrade'
        WHEN 'provider' THEN 'provider_ended'
        WHEN 'abandoned' THEN 'abandoned'
        ELSE 'unknown'
    END
FROM billing.subscriptions s
WHERE l.cancel_type IS NOT NULL
  AND s.merchant_id = l.merchant_id
  AND s.id = l.subscription_id;

ALTER TABLE billing.mrr_log ENABLE TRIGGER immutable_mrr_log;

DROP INDEX billing.mrr_log_subscription_id_idx;

ALTER TABLE billing.mrr_log
    DROP CONSTRAINT mrr_log_cancel_check,
    DROP CONSTRAINT mrr_log_cancel_type_check,
    DROP COLUMN cancel_type,
    ADD CONSTRAINT mrr_log_end_reason_check CHECK (
        end_reason IN (
            'user', 'merchant', 'dunning_exhausted', 'unpaid_cutoff',
            'provider_ended', 'chargeback', 'refund', 'upgrade', 'abandoned', 'unknown'
        )
    ),
    ADD CONSTRAINT mrr_log_cancel_check CHECK (CASE WHEN kind = 'cancel'
        THEN action IS NOT NULL AND (action = 'reversed') = (end_reason IS NULL) AND (action = 'reversed') = (decided_at IS NULL)
            AND (action <> 'reversed' OR num_nonnulls(ends_at, reason) = 0) AND (ends_at IS NULL OR ends_at >= decided_at)
        ELSE num_nonnulls(action, end_reason, decided_at, ends_at, reason, actor, origin) = 0 END);

CREATE INDEX mrr_log_subscription_id_idx ON billing.mrr_log (merchant_id, subscription_id, occurred_at, id)
    INCLUDE (subscription_item_id, customer_id, kind, change_id, currency, product_id, price_id, mrr_before, mrr, cause, imported, returned, action, end_reason, decided_at, ends_at, risk_reason);

-- 4. billing.mrr_cancel_episodes: replace cancel_type with end_reason.
ALTER TABLE billing.mrr_cancel_episodes ADD COLUMN end_reason text;

UPDATE billing.mrr_cancel_episodes e
SET end_reason = CASE e.cancel_type
        WHEN 'user' THEN 'user'
        WHEN 'merchant' THEN CASE WHEN s.end_reason = 'refund' THEN 'refund' ELSE 'merchant' END
        WHEN 'expired' THEN CASE WHEN s.end_reason = 'unpaid_cutoff' THEN 'unpaid_cutoff' ELSE 'dunning_exhausted' END
        WHEN 'chargeback' THEN 'chargeback'
        WHEN 'upgrade' THEN 'upgrade'
        WHEN 'provider' THEN 'provider_ended'
        WHEN 'abandoned' THEN 'abandoned'
        ELSE 'unknown'
    END
FROM billing.subscriptions s
WHERE s.merchant_id = e.merchant_id
  AND s.id = e.subscription_id;

UPDATE billing.mrr_cancel_episodes
SET end_reason = CASE cancel_type
        WHEN 'user' THEN 'user'
        WHEN 'merchant' THEN 'merchant'
        WHEN 'expired' THEN 'dunning_exhausted'
        WHEN 'chargeback' THEN 'chargeback'
        WHEN 'upgrade' THEN 'upgrade'
        WHEN 'provider' THEN 'provider_ended'
        WHEN 'abandoned' THEN 'abandoned'
        ELSE 'unknown'
    END
WHERE end_reason IS NULL;

ALTER TABLE billing.mrr_cancel_episodes
    ALTER COLUMN end_reason SET NOT NULL,
    DROP COLUMN cancel_type,
    ADD CONSTRAINT mrr_cancel_episodes_end_reason_check CHECK (
        end_reason IN (
            'user', 'merchant', 'dunning_exhausted', 'unpaid_cutoff',
            'provider_ended', 'chargeback', 'refund', 'upgrade', 'abandoned', 'unknown'
        )
    );

-- 5. billing.provider_schedules: replace cancel_kind with end_reason.
ALTER TABLE billing.provider_schedules ADD COLUMN end_reason text;

UPDATE billing.provider_schedules
SET end_reason = CASE cancel_kind
        WHEN 'user' THEN 'user'
        WHEN 'merchant' THEN 'merchant'
        WHEN 'expired' THEN 'dunning_exhausted'
        WHEN 'chargeback' THEN 'chargeback'
        WHEN 'provider' THEN 'provider_ended'
        WHEN 'unknown' THEN 'unknown'
        ELSE NULL
    END
WHERE cancel_kind IS NOT NULL;

ALTER TABLE billing.provider_schedules
    DROP CONSTRAINT provider_schedules_cancel_kind_check,
    DROP COLUMN cancel_kind,
    ADD CONSTRAINT provider_schedules_end_reason_check CHECK (
        end_reason IN (
            'user', 'merchant', 'dunning_exhausted', 'unpaid_cutoff',
            'provider_ended', 'chargeback', 'refund', 'upgrade', 'abandoned', 'unknown'
        )
    );

-- 6. billing.import_records.pending_end: rewrite JSONB key cancel_type -> end_reason.
UPDATE billing.import_records
SET pending_end = (pending_end - 'cancel_type') || jsonb_build_object(
        'end_reason',
        CASE pending_end->>'cancel_type'
            WHEN 'user' THEN 'user'
            WHEN 'merchant' THEN 'merchant'
            WHEN 'expired' THEN 'dunning_exhausted'
            WHEN 'chargeback' THEN 'chargeback'
            WHEN 'upgrade' THEN 'upgrade'
            WHEN 'provider' THEN 'provider_ended'
            WHEN 'abandoned' THEN 'abandoned'
            ELSE 'unknown'
        END
    )
WHERE pending_end IS NOT NULL
  AND pending_end ? 'cancel_type';
