-- A person-requested action (staff refund or cancel) waiting only on disarmed
-- with a destructive_actions admission may be approved alone with destructive
-- confirmation, so approval is no longer limited to origin 'system'.

ALTER TABLE billing.actions DROP CONSTRAINT actions_approval_check;
ALTER TABLE billing.actions ADD CONSTRAINT actions_approval_check CHECK ((approved_at IS NULL) = (approved_by IS NULL) AND (approved_at IS NULL) = (approval_reason IS NULL) AND (approved_at IS NULL OR origin = 'system' OR destructive_action_id IS NOT NULL));
