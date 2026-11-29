-- An import's claims settle only on its provider's evidence, and what the
-- source did not record stays unknown.

-- A historical sale whose price its source never recorded names the product
-- it sold: a catalog line names its product, and its price when known.
ALTER TABLE billing.invoice_lines DROP CONSTRAINT invoice_lines_source_check;
ALTER TABLE billing.invoice_lines ADD CONSTRAINT invoice_lines_source_check CHECK (
    (source IS NULL) = (product_id IS NOT NULL AND ownership IS NOT NULL)
    AND (source IS NULL OR price_id IS NULL)
    AND source <> ''
);
COMMENT ON COLUMN billing.invoice_lines.price_id IS 'The price the line was sold at. NULL on a source line, and on an imported sale whose source recorded no price (it names its product).';
COMMENT ON COLUMN billing.unpriced_purchases.lines IS 'The lines as sold, without amounts: [{price_id, product_id, quantity, description, access_ends_at}]; price_id is absent on a line its source recorded no price for.';

-- An end the source recorded without its date. ended_at then holds the
-- latest evidence OpenRails holds that it was live (a charge, its paid-through,
-- its cancel, else its start), so every reader keeps one meaning: it had not
-- ended before then.
ALTER TABLE billing.subscriptions ADD COLUMN end_known boolean NOT NULL DEFAULT true;
ALTER TABLE billing.subscriptions ADD CONSTRAINT subscriptions_end_known_canceled_check CHECK (end_known OR status = 'canceled');
COMMENT ON COLUMN billing.subscriptions.end_known IS 'false: its source recorded that it ended, not when. ended_at is then the latest evidence OpenRails holds that it was live (its last recorded charge, its paid-through, its cancel, else its start); it adds no MRR and no churn, and the API shows no end, until its provider''s record or a later book dates it.';

-- A paid period's start the import derived (the paid-through less one cycle,
-- or the book's as_of), not one a receipt states. Any later write of the
-- period states it.
ALTER TABLE billing.subscriptions ADD COLUMN period_start_known boolean NOT NULL DEFAULT true;
COMMENT ON COLUMN billing.subscriptions.period_start_known IS 'false: current_period_starts_at is what an import derived (the paid-through less one cycle of its price, or the book''s as_of for a period the member is in), not a provider receipt''s: access runs from it, and no reader takes it for a paid cycle''s start. The next write of the period clears it.';

-- A later write that states what an import left unknown clears its marker:
-- a period start moved, an end dated or undone.
CREATE FUNCTION billing.subscriptions_unknowns_stated() RETURNS trigger
LANGUAGE plpgsql SET search_path TO 'pg_catalog', 'billing', 'pg_temp' AS $$
BEGIN
    IF NOT OLD.period_start_known AND NOT NEW.period_start_known
       AND NEW.current_period_starts_at IS DISTINCT FROM OLD.current_period_starts_at THEN
        NEW.period_start_known := true;
    END IF;
    IF NOT OLD.end_known AND NOT NEW.end_known
       AND (NEW.status <> 'canceled' OR NEW.ended_at IS DISTINCT FROM OLD.ended_at) THEN
        NEW.end_known := true;
    END IF;
    RETURN NEW;
END;
$$;
COMMENT ON FUNCTION billing.subscriptions_unknowns_stated() IS 'What an import left unknown and a later write states is the writer''s: a derived period start it moves, an undated end it dates or undoes, become known.';
CREATE TRIGGER trg_subscriptions_unknowns_stated BEFORE UPDATE OF current_period_starts_at, ended_at, status ON billing.subscriptions
    FOR EACH ROW EXECUTE FUNCTION billing.subscriptions_unknowns_stated();

-- An undated end adds no MRR until it is dated.
CREATE OR REPLACE FUNCTION billing.subscriptions_track_mrr() RETURNS trigger
LANGUAGE plpgsql SET search_path TO 'pg_catalog', 'billing', 'pg_temp' AS $$
BEGIN
    IF NEW.price_id IS NULL OR NOT NEW.end_known OR TG_OP = 'UPDATE' AND ROW(OLD.status, OLD.price_id, OLD.product_id, OLD.quantity, OLD.ended_at,
            OLD.current_period_starts_at, OLD.current_period_ends_at, OLD.deleted_at, OLD.cancel_type, OLD.end_known)
        IS NOT DISTINCT FROM ROW(NEW.status, NEW.price_id, NEW.product_id, NEW.quantity, NEW.ended_at,
            NEW.current_period_starts_at, NEW.current_period_ends_at, NEW.deleted_at, NEW.cancel_type, NEW.end_known) THEN
        RETURN NULL;
    END IF;
    IF billing.billing_restore_active(NEW.merchant_id) THEN
        RETURN NULL;
    END IF;
    PERFORM billing.refresh_subscription_mrr(NEW, NEW.updated_at, CASE
        WHEN current_setting('openrails.mrr_cause', true) = 'undo' THEN 'undo'
        WHEN TG_OP = 'UPDATE' AND OLD.deleted_at IS DISTINCT FROM NEW.deleted_at THEN CASE WHEN NEW.deleted_at IS NULL THEN 'undo' ELSE 'prune' END
        WHEN NEW.status = 'canceled' THEN billing.mrr_cancel_cause(NEW.cancel_type)
        WHEN TG_OP = 'INSERT' THEN 'subscribed'
        WHEN OLD.price_id IS DISTINCT FROM NEW.price_id THEN 'price_change'
        WHEN OLD.quantity IS DISTINCT FROM NEW.quantity THEN 'seat_change'
        WHEN OLD.status = 'canceled' THEN 'resumed'
        WHEN OLD.status = 'pending' THEN 'subscribed'
        ELSE 'renewed'
    END);
    RETURN NULL;
END;
$$;
DROP TRIGGER trg_subscriptions_track_mrr ON billing.subscriptions;
CREATE TRIGGER trg_subscriptions_track_mrr AFTER INSERT OR UPDATE OF status, price_id, product_id, quantity, ended_at, current_period_starts_at, current_period_ends_at, deleted_at, cancel_type, end_known ON billing.subscriptions
    FOR EACH ROW EXECUTE FUNCTION billing.subscriptions_track_mrr();

-- A transaction known by id belongs to the subscription its provider's
-- record ties it to, before the one its book names.
COMMENT ON COLUMN billing.provider_charge_attributions.subscription_id IS 'The subscription the charge belongs to: the one its provider''s record ties it to, else the one its book declared; NULL when neither does (it is recorded as the customer''s payment).';
