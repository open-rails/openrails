-- Multi-PSP cascading failover linkage on billing.actions and billing.payment_attempts.
-- One immutable billing.actions row per failover hop; each hop carries its own
-- deterministic operation identity and links back to the prior hop.

ALTER TABLE billing.actions
    ADD COLUMN failover_group_id uuid,
    ADD COLUMN failover_hop smallint NOT NULL DEFAULT 0 CHECK (failover_hop BETWEEN 0 AND 2),
    ADD COLUMN failover_from_action_id uuid,
    ADD CONSTRAINT actions_failover_from_fkey
        FOREIGN KEY (merchant_id, failover_from_action_id)
        REFERENCES billing.actions (merchant_id, id)
        ON DELETE SET NULL (failover_from_action_id),
    ADD CONSTRAINT actions_failover_hop_consistency_check CHECK (
        (failover_hop = 0 AND failover_from_action_id IS NULL)
        OR (failover_hop > 0 AND failover_group_id IS NOT NULL AND failover_from_action_id IS NOT NULL)
    );

COMMENT ON COLUMN billing.actions.failover_group_id IS 'Logical failover chain shared by hop 0 and any cascaded follow-up actions.';
COMMENT ON COLUMN billing.actions.failover_hop IS 'Zero-based hop ordinal within failover_group_id (0 = primary, 1..2 = cascaded backup).';
COMMENT ON COLUMN billing.actions.failover_from_action_id IS 'The terminal prior-hop action that authorized cascading to this hop.';

CREATE UNIQUE INDEX actions_failover_group_hop_key
    ON billing.actions (merchant_id, failover_group_id, failover_hop)
    WHERE failover_group_id IS NOT NULL;

ALTER TABLE billing.payment_attempts
    ADD COLUMN failover_group_id uuid,
    ADD COLUMN attempt_index smallint NOT NULL DEFAULT 0 CHECK (attempt_index >= 0),
    ADD COLUMN failover_from_attempt_id uuid,
    ADD COLUMN outcome_certainty text NOT NULL DEFAULT 'definitive'
        CHECK (outcome_certainty IN ('definitive', 'pre_dispatch_refused', 'unknown')),
    ADD CONSTRAINT payment_attempts_failover_from_fkey
        FOREIGN KEY (merchant_id, failover_from_attempt_id)
        REFERENCES billing.payment_attempts (merchant_id, id),
    ADD CONSTRAINT payment_attempts_failover_index_check CHECK (
        (attempt_index = 0 AND failover_from_attempt_id IS NULL)
        OR (attempt_index > 0 AND failover_group_id IS NOT NULL)
    );

COMMENT ON COLUMN billing.payment_attempts.failover_group_id IS 'Logical failover chain shared across attempts of one cascading charge.';
COMMENT ON COLUMN billing.payment_attempts.attempt_index IS 'Zero-based attempt position within failover_group_id.';
COMMENT ON COLUMN billing.payment_attempts.failover_from_attempt_id IS 'Prior attempt in failover_group_id whose refusal triggered this attempt.';
COMMENT ON COLUMN billing.payment_attempts.outcome_certainty IS 'Certainty of the recorded outcome: definitive, pre_dispatch_refused, or unknown.';

CREATE INDEX payment_attempts_failover_group_idx
    ON billing.payment_attempts (merchant_id, failover_group_id, attempt_index)
    WHERE failover_group_id IS NOT NULL;
