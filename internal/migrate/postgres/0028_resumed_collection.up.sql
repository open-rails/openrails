-- A renewal missed while OpenRails was not collecting (paused, down, or
-- before an import's cutover) is dunned as a resumed case once a provider read
-- newer than the pause finds it unpaid on a live schedule: its window runs
-- from OpenRails' own first attempt, never from the earlier declines.
ALTER TABLE billing.subscriptions
    ADD COLUMN resumed_at timestamptz,
    ADD CONSTRAINT subscriptions_resumed_case_check CHECK (resumed_at IS NULL OR status IN ('past_due', 'awaiting_method'));
COMMENT ON COLUMN billing.subscriptions.resumed_at IS 'A resumed dunning case: a renewal missed while OpenRails was not collecting, which a provider read newer than the pause found unpaid on a live schedule. The case''s window runs from this instant: when the case opened, then its first own attempt once that is admitted. NULL for a case opened on time, whose window runs from its renewal''s due date, and outside dunning.';

CREATE INDEX subscriptions_resumed_due_idx ON billing.subscriptions (merchant_id, next_retry_at)
    WHERE resumed_at IS NOT NULL AND deleted_at IS NULL;
