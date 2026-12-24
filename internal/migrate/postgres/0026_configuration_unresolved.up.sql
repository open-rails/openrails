ALTER TABLE billing.destructive_actions
    DROP CONSTRAINT destructive_actions_state_check,
    DROP CONSTRAINT destructive_actions_lifecycle_check,
    ADD CONSTRAINT destructive_actions_state_check CHECK (
        state IN ('reserved', 'started', 'succeeded', 'no_effect', 'uncertain')
        OR (state = 'unresolved' AND kind = 'configuration_change')
    ),
    ADD CONSTRAINT destructive_actions_lifecycle_check CHECK (
        (state = 'reserved' AND started_at IS NULL AND finished_at IS NULL)
        OR (state IN ('started', 'uncertain') AND started_at IS NOT NULL AND finished_at IS NULL)
        OR (state IN ('succeeded', 'unresolved') AND started_at IS NOT NULL AND finished_at IS NOT NULL)
        OR (state = 'no_effect' AND finished_at IS NOT NULL)
    );

CREATE OR REPLACE FUNCTION billing.guard_destructive_action_state() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
 IF OLD.state IN ('succeeded','no_effect','unresolved') AND NEW IS DISTINCT FROM OLD THEN
   RAISE EXCEPTION 'destructive action is final' USING ERRCODE='23514';
 END IF;
 IF OLD.started_at IS NOT NULL AND NEW.started_at IS DISTINCT FROM OLD.started_at THEN
   RAISE EXCEPTION 'destructive action start is immutable' USING ERRCODE='23514';
 END IF;
 IF OLD.state <> 'reserved' AND NEW.state='reserved' THEN
   RAISE EXCEPTION 'destructive action cannot be unstarted' USING ERRCODE='23514';
 END IF;
 RETURN NEW;
END; $$;
