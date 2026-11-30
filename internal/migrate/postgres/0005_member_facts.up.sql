-- Every cancel decision is recorded however its subscription arrived: one
-- inserted canceled (an import) records its decision, dated when made, or
-- when recorded while its access still runs. An ended one whose decision
-- date its source did not record has none to count. Status changes are dated
-- by the writer's clock, as decisions are.

CREATE OR REPLACE FUNCTION billing.subscriptions_track_cancellations() RETURNS trigger
LANGUAGE plpgsql SET search_path TO 'pg_catalog', 'billing', 'pg_temp' AS $$
BEGIN
    IF billing.billing_restore_active(NEW.merchant_id) THEN
        RETURN NULL;
    END IF;
    IF TG_OP = 'INSERT' THEN
        IF NEW.status = 'canceled' AND NEW.deleted_at IS NULL AND (NEW.canceled_at IS NOT NULL OR NEW.ended_at > NEW.updated_at) THEN
            INSERT INTO billing.subscription_cancellations (merchant_id, subscription_id, cancel_type, decided_at)
            VALUES (NEW.merchant_id, NEW.id, NEW.cancel_type, COALESCE(NEW.canceled_at, NEW.updated_at));
        END IF;
    ELSIF NEW.status = 'canceled' THEN
        INSERT INTO billing.subscription_cancellations (merchant_id, subscription_id, cancel_type, decided_at)
        VALUES (NEW.merchant_id, NEW.id, NEW.cancel_type, NEW.updated_at);
    ELSIF OLD.status = 'canceled' THEN
        UPDATE billing.subscription_cancellations SET reversed_at = NEW.updated_at
         WHERE merchant_id = NEW.merchant_id AND subscription_id = NEW.id AND reversed_at IS NULL;
    END IF;
    RETURN NULL;
END;
$$;
COMMENT ON FUNCTION billing.subscriptions_track_cancellations() IS 'Records a subscription''s move into canceled as a cancel decision dated by its updated_at, and a move out of canceled as that decision''s reversal. One inserted canceled records its decision at canceled_at, else at its updated_at while its access runs past it; an ended one with no decision date records none.';

CREATE TRIGGER trg_subscriptions_track_inserted_cancellations AFTER INSERT ON billing.subscriptions
    FOR EACH ROW WHEN (NEW.status = 'canceled') EXECUTE FUNCTION billing.subscriptions_track_cancellations();

INSERT INTO billing.subscription_cancellations (merchant_id, subscription_id, cancel_type, decided_at)
SELECT s.merchant_id, s.id, s.cancel_type, COALESCE(s.canceled_at, s.updated_at)
  FROM billing.subscriptions s
 WHERE s.status = 'canceled' AND s.deleted_at IS NULL AND (s.canceled_at IS NOT NULL OR s.ended_at > now())
   AND NOT EXISTS (SELECT 1 FROM billing.subscription_cancellations c WHERE c.merchant_id = s.merchant_id AND c.subscription_id = s.id);

-- A status change is dated by its writer's clock, as the cancel decisions and
-- the MRR movements are: the members read and unconfirmed MRR follow each
-- subscription's status as of an instant.
CREATE OR REPLACE FUNCTION billing.subscriptions_record_status_transition() RETURNS trigger
LANGUAGE plpgsql AS $$
DECLARE a jsonb;
BEGIN
    IF billing.billing_restore_active(NEW.merchant_id) THEN RETURN NEW; END IF;
    IF TG_OP='INSERT' THEN
        a := billing.subscription_history_attribution(NEW.merchant_id,NEW.id,'insert',0);
        INSERT INTO billing.subscription_status_transitions
            (merchant_id,subscription_id,to_status,cancel_type,occurred_at,decision,to_current_period_ends_at,origin,actor,executor,operation_id)
        VALUES (NEW.merchant_id,NEW.id,NEW.status,NEW.cancel_type,NEW.updated_at,'created',NEW.current_period_ends_at,
            a->>'origin',a->>'actor',a->>'executor',(a->>'operation_id')::uuid);
    ELSIF OLD.status IS DISTINCT FROM NEW.status OR OLD.current_period_ends_at IS DISTINCT FROM NEW.current_period_ends_at THEN
        a := billing.subscription_history_attribution(NEW.merchant_id,NEW.id,'update',OLD.row_version);
        INSERT INTO billing.subscription_status_transitions
            (merchant_id,subscription_id,from_status,to_status,cancel_type,occurred_at,decision,from_current_period_ends_at,to_current_period_ends_at,origin,actor,executor,operation_id)
        VALUES (NEW.merchant_id,NEW.id,OLD.status,NEW.status,NEW.cancel_type,NEW.updated_at,a->>'decision',OLD.current_period_ends_at,NEW.current_period_ends_at,
            a->>'origin',a->>'actor',a->>'executor',(a->>'operation_id')::uuid);
    END IF;
    RETURN NEW;
END;
$$;
COMMENT ON COLUMN billing.subscription_status_transitions.occurred_at IS 'When the change was made, by its writer''s clock (the subscription''s updated_at): an import''s at the instant it records.';

-- The members read finds open-ended windows (grants, renewal grace held
-- indefinitely) without scanning every window.
CREATE INDEX product_access_open_idx ON billing.product_access (merchant_id, starts_at)
    WHERE ends_at IS NULL AND revoked_at IS NULL AND deleted_at IS NULL;
COMMENT ON INDEX billing.product_access_open_idx IS 'Windows with no end and not revoked: the members read takes them with the windows closing in its range (product_access_closed_at_idx).';
