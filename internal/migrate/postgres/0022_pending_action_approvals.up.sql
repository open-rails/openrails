-- A person's approval of a waiting system-initiated provider operation: the
-- operation then runs as that person's request once writes allow it.
ALTER TABLE billing.provider_intents
    ADD COLUMN approved_at timestamptz,
    ADD COLUMN approved_by text CHECK (approved_by <> ''),
    ADD CONSTRAINT provider_intents_approval_check CHECK ((approved_at IS NULL) = (approved_by IS NULL) AND (approved_at IS NULL OR origin = 'system'));
COMMENT ON COLUMN billing.provider_intents.approved_at IS 'When a person approved this system-origin operation; it then executes as a person''s request (under a limited write posture, and not held by held rebills). NULL until approved. The approval and its reason are an operations-history entry.';
COMMENT ON COLUMN billing.provider_intents.approved_by IS 'Who approved this system-origin operation, as the operations history names a staff actor. NULL until approved.';

-- The approval is an operations-history entry of its own.
ALTER TABLE billing.operation_log DROP CONSTRAINT operation_log_action_check;
ALTER TABLE billing.operation_log ADD CONSTRAINT operation_log_action_check
    CHECK (action IN ('attempting', 'succeeded', 'failed', 'unknown', 'parked', 'canceled', 'approved'));
COMMENT ON TABLE billing.operation_log IS 'Operations history: each phase of each provider operation OpenRails ran (attempting before the provider call, then its result or a hold), and an operator''s approval or cancel of one waiting; who wanted it and where it was sent. Attempting and result entries are written ahead, on their own, and never rolled back; a hold, an approval or a cancel commits with the intent''s transition. Append-only: update and truncate are refused, and a delete is refused unless retention or a merchant purge makes it (billing.guard_operation_log_delete). Retention: rows are deleted 25 months (761 days) after occurred_at.';
