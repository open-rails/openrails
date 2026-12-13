-- Collapse the 10-table MRR pipeline and remove the mutable mrr_log seam.
-- MRR is derived deterministically from primary truth (subscriptions,
-- subscription_items, subscription_changes, paid invoices, prices) into 2
-- discardable/rebuildable projection tables: billing.mrr_movements and
-- billing.mrr_movement_lines.

-- 1. Extend billing.subscription_changes to carry cancel episodes, seat
--    from_quantity, unverified risk transitions, and native tx_xid grouping.
ALTER TABLE billing.subscription_changes
    ADD COLUMN cancel_action text,
    ADD COLUMN to_canceled_at timestamptz,
    ADD COLUMN to_ended_at timestamptz,
    ADD COLUMN from_quantity integer CHECK (from_quantity BETWEEN 1 AND 10000),
    ADD COLUMN risk_reason text,
    ADD COLUMN tx_xid xid8 NOT NULL DEFAULT pg_current_xact_id(),
    DROP CONSTRAINT subscription_changes_kind_check,
    ADD CONSTRAINT subscription_changes_kind_check CHECK (
        kind IN (
            'status', 'card_selection', 'default_card', 'access', 'price',
            'renewal_missed', 'terms', 'price_migration_blocked',
            'pending_change', 'item_added', 'item_updated', 'item_removed',
            'reactivation', 'risk'
        )
    ),
    ADD CONSTRAINT subscription_changes_cancel_action_check CHECK (
        cancel_action IN ('decided', 'amended', 'reversed')
    ),
    ADD CONSTRAINT subscription_changes_cancel_check CHECK (
        CASE WHEN cancel_action IS NOT NULL THEN
            kind = 'status'
            AND (cancel_action = 'reversed') = (end_reason IS NULL)
            AND (cancel_action = 'reversed') = (to_canceled_at IS NULL)
            AND (cancel_action <> 'reversed' OR to_ended_at IS NULL)
            AND (to_ended_at IS NULL OR to_ended_at >= to_canceled_at)
        ELSE
            to_canceled_at IS NULL AND to_ended_at IS NULL
        END
    ),
    ADD CONSTRAINT subscription_changes_risk_reason_check CHECK (
        risk_reason IN ('unverified')
    ),
    ADD CONSTRAINT subscription_changes_risk_check CHECK (
        kind = 'risk' OR risk_reason IS NULL
    ),
    DROP CONSTRAINT subscription_changes_real_transition_check,
    ADD CONSTRAINT subscription_changes_real_transition_check CHECK (
        kind <> 'status'
        OR from_status IS DISTINCT FROM to_status
        OR from_dunning_state IS DISTINCT FROM to_dunning_state
        OR from_current_period_ends_at IS DISTINCT FROM to_current_period_ends_at
        OR decision IN ('cancel', 'resume', 'reinstate')
        OR end_reason IS NOT NULL
        OR cancel_action IS NOT NULL
    );

COMMENT ON COLUMN billing.subscription_changes.cancel_action IS 'Cancel episode action on a status change: decided, amended or reversed; NULL when the cancel decision did not change.';
COMMENT ON COLUMN billing.subscription_changes.to_canceled_at IS 'When the cancel was decided (decided_at); NULL on reversals and non-cancel changes.';
COMMENT ON COLUMN billing.subscription_changes.to_ended_at IS 'When the canceled subscription''s MRR ends; NULL when undated or on reversals.';
COMMENT ON COLUMN billing.subscription_changes.from_quantity IS 'Seat quantity before a price or item_updated change; NULL when unchanged or unknown.';
COMMENT ON COLUMN billing.subscription_changes.risk_reason IS 'Non-status MRR risk reason entered on kind = risk (unverified); NULL when cleared or on other kinds.';
COMMENT ON COLUMN billing.subscription_changes.tx_xid IS 'PostgreSQL transaction id (pg_current_xact_id()) grouping same-transaction subscription changes without session GUCs.';

CREATE INDEX subscription_changes_cancel_episodes_idx
    ON billing.subscription_changes (merchant_id, subscription_id, occurred_at, id)
    INCLUDE (cancel_action, end_reason, to_canceled_at, to_ended_at, reason, actor, origin, tx_xid)
    WHERE kind = 'status' AND cancel_action IS NOT NULL;

CREATE INDEX subscription_changes_risk_idx
    ON billing.subscription_changes (merchant_id, subscription_id, occurred_at, id)
    INCLUDE (kind, to_status, to_dunning_state, risk_reason, end_reason)
    WHERE kind = 'risk'
       OR (kind = 'status' AND (from_status = 'past_due' OR to_status = 'past_due'));

-- 2. Backfill historical cancel and unverified risk rows from billing.mrr_log
--    before dropping the retired MRR tables.
INSERT INTO billing.subscription_changes (
    merchant_id, subscription_id, occurred_at, kind, decision,
    to_status, cancel_action, end_reason, to_canceled_at, to_ended_at,
    reason, actor, origin
)
SELECT l.merchant_id, l.subscription_id, l.occurred_at, 'status', 'mrr_log_migrated',
       CASE WHEN l.action = 'reversed' THEN 'active' ELSE 'ended' END,
       l.action, l.end_reason, l.decided_at, l.ends_at,
       l.reason, l.actor, l.origin
FROM billing.mrr_log l
WHERE l.kind = 'cancel'
ORDER BY l.occurred_at, l.id;

INSERT INTO billing.subscription_changes (
    merchant_id, subscription_id, occurred_at, kind, decision, risk_reason
)
SELECT l.merchant_id, l.subscription_id, l.occurred_at, 'risk', 'mrr_log_migrated', l.risk_reason
FROM billing.mrr_log l
WHERE l.kind = 'risk' AND (l.risk_reason = 'unverified' OR l.risk_reason IS NULL)
ORDER BY l.occurred_at, l.id;

-- 3. Upgrade the 2 surviving MRR projection tables with stated_at, seq, and
--    covering indexes for direct Index-Only Scans across all metrics families.
ALTER TABLE billing.mrr_movements
    ADD COLUMN stated_at timestamptz NOT NULL DEFAULT '-infinity';
UPDATE billing.mrr_movements SET stated_at = occurred_at WHERE stated_at = '-infinity';
ALTER TABLE billing.mrr_movements
    ALTER COLUMN stated_at DROP DEFAULT;

COMMENT ON TABLE billing.mrr_movements IS 'Rebuildable customer-level MRR movements derived deterministically from primary billing truth.';
COMMENT ON COLUMN billing.mrr_movements.stated_at IS 'When the movement was known/decided (<= occurred_at); enables exact as-of filtering on future scheduled movements.';

DROP INDEX billing.mrr_movements_occurred_idx;
DROP INDEX billing.mrr_movements_customer_idx;
DROP INDEX billing.mrr_movements_cohort_idx;

CREATE INDEX mrr_movements_occurred_idx
    ON billing.mrr_movements (merchant_id, occurred_at, id)
    INCLUDE (customer_id, currency, delta, mrr_before, mrr_after, logo_delta, customer_logo_delta, cohort_at, kind, voluntary, cause, scheduled, stated_at);

CREATE INDEX mrr_movements_cohort_idx
    ON billing.mrr_movements (merchant_id, cohort_at, occurred_at, id)
    INCLUDE (customer_id, currency, delta, logo_delta, stated_at);

CREATE INDEX mrr_movements_customer_idx
    ON billing.mrr_movements (merchant_id, customer_id, occurred_at, id)
    INCLUDE (currency, mrr_after, stated_at);

ALTER TABLE billing.mrr_movement_lines
    DROP COLUMN imported,
    DROP COLUMN returned,
    ADD COLUMN stated_at timestamptz NOT NULL DEFAULT '-infinity',
    ADD COLUMN seq smallint NOT NULL DEFAULT 0;
UPDATE billing.mrr_movement_lines SET stated_at = occurred_at WHERE stated_at = '-infinity';
ALTER TABLE billing.mrr_movement_lines
    ALTER COLUMN stated_at DROP DEFAULT;

COMMENT ON TABLE billing.mrr_movement_lines IS 'Rebuildable subscription-item MRR movement lines derived deterministically from primary billing truth.';
COMMENT ON COLUMN billing.mrr_movement_lines.stated_at IS 'When the line was known/decided (<= occurred_at); enables exact as-of filtering on future scheduled ends.';
COMMENT ON COLUMN billing.mrr_movement_lines.seq IS 'Same-instant tie-breaker (0 = leave/normal, 1 = enter) for in-place product or currency swaps.';

DROP INDEX billing.mrr_movement_lines_occurred_idx;
DROP INDEX billing.mrr_movement_lines_customer_idx;
DROP INDEX billing.mrr_movement_lines_product_idx;

CREATE INDEX mrr_movement_lines_occurred_idx
    ON billing.mrr_movement_lines (merchant_id, occurred_at, id)
    INCLUDE (movement_id, subscription_id, subscription_item_id, customer_id, psp_id, currency, product_id, price_id, mrr_before, mrr_after, delta, subscriber_delta, cause, scheduled, stated_at, seq);

CREATE INDEX mrr_movement_lines_product_idx
    ON billing.mrr_movement_lines (merchant_id, product_id, occurred_at, id)
    INCLUDE (customer_id, subscription_id, subscription_item_id, movement_id, currency, price_id, delta, subscriber_delta, mrr_before, mrr_after, cause, psp_id, scheduled, stated_at, seq);

CREATE INDEX mrr_movement_lines_sub_idx
    ON billing.mrr_movement_lines (merchant_id, subscription_id, subscription_item_id, occurred_at DESC, seq DESC, id DESC)
    INCLUDE (movement_id, customer_id, psp_id, currency, product_id, price_id, mrr_before, mrr_after, delta, subscriber_delta, cause, scheduled, stated_at);

CREATE INDEX mrr_movement_lines_psp_idx
    ON billing.mrr_movement_lines (merchant_id, psp_id)
    INCLUDE (subscription_id);

CREATE INDEX mrr_movement_lines_customer_idx
    ON billing.mrr_movement_lines (merchant_id, customer_id, occurred_at, id);

-- 4. Drop the retired MRR log triggers, guard function, and 8 retired tables.
DROP TRIGGER immutable_mrr_log ON billing.mrr_log;
DROP TRIGGER immutable_mrr_log_truncate ON billing.mrr_log;
DROP FUNCTION billing.guard_mrr_log();

DROP TABLE billing.mrr_log,
           billing.mrr_recompute_queue,
           billing.mrr_cancel_episodes,
           billing.mrr_rollup_hourly,
           billing.mrr_checkpoint_daily,
           billing.mrr_checkpoint_watermark,
           billing.mrr_cohort_monthly,
           billing.mrr_retention_monthly;
