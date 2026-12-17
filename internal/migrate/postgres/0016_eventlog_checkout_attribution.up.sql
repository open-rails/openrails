CREATE OR REPLACE FUNCTION billing.eventlog_immutable() RETURNS trigger
LANGUAGE plpgsql SET search_path TO 'pg_catalog', 'pg_temp' AS $$
BEGIN
    IF OLD.erased_at IS NULL AND NEW.erased_at IS NOT NULL AND NEW.subject_id IS NULL AND NEW.data = '{}'::jsonb
       AND to_jsonb(NEW) - ARRAY['erased_at', 'subject_id', 'data'] = to_jsonb(OLD) - ARRAY['erased_at', 'subject_id', 'data'] THEN
        RETURN NEW;
    END IF;
    IF OLD.source = 'host' AND OLD.event_type LIKE 'checkout.session.%'
       AND jsonb_typeof(OLD.data) = 'object' AND OLD.data ? 'attribution'
       AND NEW.data = OLD.data - 'attribution'
       AND to_jsonb(NEW) - 'data' = to_jsonb(OLD) - 'data' THEN
        RETURN NEW;
    END IF;
    RAISE EXCEPTION 'retained event facts are immutable';
END $$;

CREATE INDEX eventlog_host_position ON billing.eventlog_events (merchant_id, "position")
    WHERE source = 'host' AND erased_at IS NULL;
