-- Bi-temporal effective windows on metered prices and immutable per-customer
-- negotiated metered rate overrides.

-- ---------------------------------------------------------------------------
-- Effective-time windows on metered billing.prices
-- ---------------------------------------------------------------------------

ALTER TABLE billing.prices
    ADD COLUMN effective_from timestamptz,
    ADD COLUMN effective_until timestamptz,
    ADD CONSTRAINT prices_effective_window_check CHECK (
        effective_from IS NULL OR effective_until IS NULL OR effective_until > effective_from
    ),
    ADD CONSTRAINT prices_effective_metered_only_check CHECK (
        kind = 'metered' OR (effective_from IS NULL AND effective_until IS NULL)
    );

COMMENT ON COLUMN billing.prices.effective_from IS 'Inclusive start of when a metered price version rates usage; NULL means unbounded in the past. Always NULL on fixed prices.';
COMMENT ON COLUMN billing.prices.effective_until IS 'Exclusive end of when a metered price version rates usage; NULL means open-ended. Always NULL on fixed prices.';

DROP INDEX billing.prices_key_key;
CREATE UNIQUE INDEX prices_key_key ON billing.prices (merchant_id, product_id, key)
    WHERE kind = 'fixed' AND NOT archived;

CREATE INDEX prices_metered_key_window_idx
    ON billing.prices (merchant_id, product_id, key, effective_from)
    WHERE kind = 'metered' AND NOT archived;

DROP INDEX billing.prices_active_meter_idx;
CREATE INDEX prices_active_meter_idx
    ON billing.prices (merchant_id, meter_key, product_id, effective_from)
    WHERE kind = 'metered' AND NOT archived;

CREATE FUNCTION billing.guard_price_terms() RETURNS trigger
LANGUAGE plpgsql SET search_path TO 'pg_catalog', 'billing', 'pg_temp' AS $$
DECLARE
    mutable_cols text[];
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'immutable billing facts in % cannot be rewritten', TG_TABLE_NAME
            USING ERRCODE = '23514';
    END IF;
    IF OLD.kind = 'metered' THEN
        mutable_cols := ARRAY['archived', 'updated_at', 'deleted_at', 'sell_via', 'edits', 'effective_until'];
    ELSE
        mutable_cols := ARRAY['archived', 'updated_at', 'deleted_at', 'sell_via', 'edits'];
    END IF;
    IF (to_jsonb(NEW) - mutable_cols) IS DISTINCT FROM (to_jsonb(OLD) - mutable_cols) THEN
        RAISE EXCEPTION 'immutable billing facts in % cannot be rewritten', TG_TABLE_NAME
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;
COMMENT ON FUNCTION billing.guard_price_terms() IS 'Keeps all price financial and identity terms strictly immutable (including effective_from), while permitting effective_until updates on metered prices alongside lifecycle/metadata edits.';
REVOKE ALL ON FUNCTION billing.guard_price_terms() FROM PUBLIC;

DROP TRIGGER immutable_price_terms ON billing.prices;
CREATE TRIGGER immutable_price_terms BEFORE DELETE OR UPDATE ON billing.prices
    FOR EACH ROW EXECUTE FUNCTION billing.guard_price_terms();

CREATE FUNCTION billing.guard_metered_price_window_overlap() RETURNS trigger
LANGUAGE plpgsql SET search_path TO 'pg_catalog', 'billing', 'pg_temp' AS $$
DECLARE
    new_range tstzrange;
    h1 bigint;
    h2 bigint;
BEGIN
    IF NEW.kind <> 'metered' OR NEW.archived THEN
        RETURN NEW;
    END IF;

    h1 := hashtextextended('openrails.metered_price_key_window:' || NEW.merchant_id::text || ':' || NEW.product_id::text || ':' || NEW.key, 0);
    h2 := hashtextextended('openrails.metered_price_meter_window:' || NEW.merchant_id::text || ':' || NEW.product_id::text || ':' || NEW.meter_key, 0);
    IF h1 <= h2 THEN
        PERFORM pg_advisory_xact_lock(h1);
        IF h2 <> h1 THEN
            PERFORM pg_advisory_xact_lock(h2);
        END IF;
    ELSE
        PERFORM pg_advisory_xact_lock(h2);
        PERFORM pg_advisory_xact_lock(h1);
    END IF;

    new_range := pg_catalog.tstzrange(
        COALESCE(NEW.effective_from, '-infinity'::timestamptz),
        COALESCE(NEW.effective_until, 'infinity'::timestamptz),
        '[)'
    );

    IF EXISTS (
        SELECT 1 FROM billing.prices p
        WHERE p.merchant_id = NEW.merchant_id
          AND p.product_id = NEW.product_id
          AND p.key = NEW.key
          AND p.kind = 'metered'
          AND NOT p.archived
          AND p.id <> NEW.id
          AND pg_catalog.tstzrange(
              COALESCE(p.effective_from, '-infinity'::timestamptz),
              COALESCE(p.effective_until, 'infinity'::timestamptz),
              '[)'
          ) && new_range
    ) THEN
        RAISE EXCEPTION 'overlapping effective windows for metered price key % on product %', NEW.key, NEW.product_id
            USING ERRCODE = '23P01', CONSTRAINT = 'prices_metered_key_window_excl';
    END IF;

    IF EXISTS (
        SELECT 1 FROM billing.prices p
        WHERE p.merchant_id = NEW.merchant_id
          AND p.product_id = NEW.product_id
          AND p.meter_key = NEW.meter_key
          AND p.kind = 'metered'
          AND NOT p.archived
          AND p.id <> NEW.id
          AND pg_catalog.tstzrange(
              COALESCE(p.effective_from, '-infinity'::timestamptz),
              COALESCE(p.effective_until, 'infinity'::timestamptz),
              '[)'
          ) && new_range
    ) THEN
        RAISE EXCEPTION 'overlapping effective windows for metered price on meter % and product %', NEW.meter_key, NEW.product_id
            USING ERRCODE = '23P01', CONSTRAINT = 'prices_metered_meter_window_excl';
    END IF;

    RETURN NEW;
END;
$$;
COMMENT ON FUNCTION billing.guard_metered_price_window_overlap() IS 'Prevents overlapping [effective_from, effective_until) windows among non-archived metered prices for the same (merchant, product, key) or (merchant, product, meter_key).';
REVOKE ALL ON FUNCTION billing.guard_metered_price_window_overlap() FROM PUBLIC;

CREATE TRIGGER guard_metered_price_window_overlap BEFORE INSERT OR UPDATE ON billing.prices
    FOR EACH ROW EXECUTE FUNCTION billing.guard_metered_price_window_overlap();

-- ---------------------------------------------------------------------------
-- Bi-temporal per-customer negotiated metered rate overrides
-- ---------------------------------------------------------------------------

CREATE TABLE billing.customer_price_overrides (
    id uuid NOT NULL DEFAULT uuidv7(),
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    customer_id uuid NOT NULL,
    meter_key text NOT NULL CHECK (btrim(meter_key) <> ''),
    currency text CHECK (currency ~ '^[A-Z0-9]{3,12}$'),
    dimension_filter jsonb NOT NULL DEFAULT '{}'::jsonb CHECK (jsonb_typeof(dimension_filter) = 'object'),
    pricing jsonb NOT NULL CHECK (jsonb_typeof(pricing) = 'object'),
    effective_from timestamptz NOT NULL,
    effective_until timestamptz,
    superseded_at timestamptz,
    superseded_by uuid,
    reason text CHECK (reason IS NULL OR (btrim(reason) <> '' AND octet_length(reason) <= 1024)),
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (merchant_id, id),
    CONSTRAINT customer_price_overrides_customer_fkey FOREIGN KEY (merchant_id, customer_id) REFERENCES billing.customers (merchant_id, id) ON DELETE RESTRICT,
    CONSTRAINT customer_price_overrides_meter_fkey FOREIGN KEY (merchant_id, meter_key) REFERENCES billing.catalog_meters (merchant_id, key) ON DELETE RESTRICT,
    CONSTRAINT customer_price_overrides_superseded_by_fkey FOREIGN KEY (merchant_id, superseded_by) REFERENCES billing.customer_price_overrides (merchant_id, id) ON DELETE RESTRICT DEFERRABLE INITIALLY DEFERRED,
    CONSTRAINT customer_price_overrides_window_check CHECK (effective_until IS NULL OR effective_until > effective_from),
    CONSTRAINT customer_price_overrides_superseded_check CHECK (superseded_by IS NULL OR superseded_at IS NOT NULL),
    CONSTRAINT customer_price_overrides_not_self_superseded_check CHECK (superseded_by IS NULL OR superseded_by <> id)
);

COMMENT ON TABLE billing.customer_price_overrides IS 'Bi-temporal per-customer negotiated metered rate overrides. Rows are immutable once written; retiring or replacing stamps superseded_at and optional superseded_by. Retention: permanent, never pruned.';
COMMENT ON COLUMN billing.customer_price_overrides.currency IS 'Currency of the override''s amounts; NULL only for dynamic pricing.';
COMMENT ON COLUMN billing.customer_price_overrides.dimension_filter IS 'Optional dimension predicate (canonicalized sorted values) narrowing which meter events this override matches; {} matches all events on the meter.';
COMMENT ON COLUMN billing.customer_price_overrides.pricing IS 'Rate card pricing terms (ratecard.RatePrice) in native units.';
COMMENT ON COLUMN billing.customer_price_overrides.effective_from IS 'Inclusive valid-time start for events rated by this override.';
COMMENT ON COLUMN billing.customer_price_overrides.effective_until IS 'Exclusive valid-time end for events rated by this override; NULL means open-ended.';
COMMENT ON COLUMN billing.customer_price_overrides.superseded_at IS 'Transaction-time instant when this override was superseded; NULL while active.';
COMMENT ON COLUMN billing.customer_price_overrides.superseded_by IS 'Optional replacement override that superseded this row.';

CREATE INDEX customer_price_overrides_rating_idx
    ON billing.customer_price_overrides (merchant_id, customer_id, meter_key, effective_from)
    WHERE superseded_at IS NULL;

CREATE INDEX customer_price_overrides_bitemporal_idx
    ON billing.customer_price_overrides (merchant_id, customer_id, meter_key, created_at, superseded_at);

CREATE INDEX customer_price_overrides_customer_created_idx
    ON billing.customer_price_overrides (merchant_id, customer_id, created_at DESC, id DESC);

CREATE FUNCTION billing.guard_customer_price_override_facts() RETURNS trigger
LANGUAGE plpgsql SET search_path TO 'pg_catalog', 'billing', 'pg_temp' AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'immutable billing facts in % cannot be rewritten', TG_TABLE_NAME
            USING ERRCODE = '23514';
    END IF;
    IF (to_jsonb(NEW) - ARRAY['superseded_at', 'superseded_by', 'updated_at'])
        IS DISTINCT FROM (to_jsonb(OLD) - ARRAY['superseded_at', 'superseded_by', 'updated_at']) THEN
        RAISE EXCEPTION 'immutable billing facts in % cannot be rewritten', TG_TABLE_NAME
            USING ERRCODE = '23514';
    END IF;
    IF OLD.superseded_at IS NOT NULL AND (
        NEW.superseded_at IS DISTINCT FROM OLD.superseded_at
        OR NEW.superseded_by IS DISTINCT FROM OLD.superseded_by
    ) THEN
        RAISE EXCEPTION 'superseded customer price override cannot be modified'
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;
COMMENT ON FUNCTION billing.guard_customer_price_override_facts() IS 'Keeps customer price override terms strictly immutable while allowing one-time superseding via superseded_at and superseded_by.';
REVOKE ALL ON FUNCTION billing.guard_customer_price_override_facts() FROM PUBLIC;

CREATE TRIGGER guard_customer_price_override_facts BEFORE DELETE OR UPDATE ON billing.customer_price_overrides
    FOR EACH ROW EXECUTE FUNCTION billing.guard_customer_price_override_facts();

CREATE TRIGGER no_customer_price_overrides_truncate BEFORE TRUNCATE ON billing.customer_price_overrides
    FOR EACH STATEMENT EXECUTE FUNCTION billing.reject_immutable_billing_fact();

CREATE FUNCTION billing.guard_customer_price_override_overlap() RETURNS trigger
LANGUAGE plpgsql SET search_path TO 'pg_catalog', 'billing', 'pg_temp' AS $$
DECLARE
    new_range tstzrange;
BEGIN
    IF NEW.superseded_at IS NOT NULL THEN
        RETURN NEW;
    END IF;

    PERFORM pg_advisory_xact_lock(
        hashtextextended('openrails.customer_price_override:' || NEW.merchant_id::text || ':' || NEW.customer_id::text || ':' || NEW.meter_key, 0)
    );

    new_range := pg_catalog.tstzrange(
        NEW.effective_from,
        COALESCE(NEW.effective_until, 'infinity'::timestamptz),
        '[)'
    );

    IF EXISTS (
        SELECT 1 FROM billing.customer_price_overrides o
        WHERE o.merchant_id = NEW.merchant_id
          AND o.customer_id = NEW.customer_id
          AND o.meter_key = NEW.meter_key
          AND o.currency IS NOT DISTINCT FROM NEW.currency
          AND o.dimension_filter = NEW.dimension_filter
          AND o.superseded_at IS NULL
          AND o.id <> NEW.id
          AND pg_catalog.tstzrange(o.effective_from, COALESCE(o.effective_until, 'infinity'::timestamptz), '[)') && new_range
    ) THEN
        RAISE EXCEPTION 'overlapping effective windows for customer price override on meter %', NEW.meter_key
            USING ERRCODE = '23P01', CONSTRAINT = 'customer_price_overrides_window_excl';
    END IF;

    RETURN NEW;
END;
$$;
COMMENT ON FUNCTION billing.guard_customer_price_override_overlap() IS 'Prevents overlapping effective windows among non-superseded customer price overrides sharing the same customer, meter, currency, and dimension filter.';
REVOKE ALL ON FUNCTION billing.guard_customer_price_override_overlap() FROM PUBLIC;

CREATE TRIGGER guard_customer_price_override_overlap BEFORE INSERT OR UPDATE ON billing.customer_price_overrides
    FOR EACH ROW EXECUTE FUNCTION billing.guard_customer_price_override_overlap();

-- ---------------------------------------------------------------------------
-- Allow usage_totals and invoice_lines to commit override-rated usage
-- ---------------------------------------------------------------------------

ALTER TABLE billing.usage_totals
    DROP CONSTRAINT usage_totals_price_id_fkey;

COMMENT ON COLUMN billing.usage_totals.price_id IS 'The immutable metered price version or customer price override in force for the usage: posting prices the period''s quantity with its terms, so a later version never re-rates it.';

CREATE FUNCTION billing.guard_usage_totals_price_ref() RETURNS trigger
LANGUAGE plpgsql SET search_path TO 'pg_catalog', 'billing', 'pg_temp' AS $$
BEGIN
    IF NOT EXISTS (
        SELECT 1 FROM billing.prices p
        WHERE p.merchant_id = NEW.merchant_id AND p.id = NEW.price_id AND p.kind = 'metered'
    ) AND NOT EXISTS (
        SELECT 1 FROM billing.customer_price_overrides o
        WHERE o.merchant_id = NEW.merchant_id AND o.id = NEW.price_id
    ) THEN
        RAISE EXCEPTION 'usage_totals price_id % does not reference a metered price or customer price override', NEW.price_id
            USING ERRCODE = '23503', CONSTRAINT = 'usage_totals_price_ref';
    END IF;
    RETURN NEW;
END;
$$;
COMMENT ON FUNCTION billing.guard_usage_totals_price_ref() IS 'Verifies usage_totals.price_id references either a metered billing.prices row or a billing.customer_price_overrides row for the same merchant.';
REVOKE ALL ON FUNCTION billing.guard_usage_totals_price_ref() FROM PUBLIC;

CREATE TRIGGER guard_usage_totals_price_ref BEFORE INSERT OR UPDATE OF merchant_id, price_id ON billing.usage_totals
    FOR EACH ROW EXECUTE FUNCTION billing.guard_usage_totals_price_ref();

ALTER TABLE billing.invoice_lines
    ADD COLUMN customer_price_override_id uuid,
    ADD CONSTRAINT invoice_lines_customer_price_override_fkey
        FOREIGN KEY (merchant_id, customer_price_override_id)
        REFERENCES billing.customer_price_overrides (merchant_id, id) ON DELETE RESTRICT,
    DROP CONSTRAINT invoice_lines_usage_check,
    ADD CONSTRAINT invoice_lines_usage_check CHECK (
        (metered_quantity IS NOT NULL) = (source LIKE 'metered:%')
        AND (metered_quantity IS NULL OR (((price_id IS NOT NULL) <> (customer_price_override_id IS NOT NULL)) AND period_starts_at IS NOT NULL))
        AND (customer_price_override_id IS NULL OR metered_quantity IS NOT NULL)
        AND (cell IS NULL OR metered_quantity IS NOT NULL)
        AND (usage_session_id IS NOT NULL) = (source = 'usage_session' AND period_starts_at IS NOT NULL)
        AND (period_starts_at IS NULL) = (metered_quantity IS NULL AND usage_session_id IS NULL)
        AND (period_starts_at IS NULL) = (period_ends_at IS NULL) AND period_ends_at > period_starts_at
    );

COMMENT ON COLUMN billing.invoice_lines.customer_price_override_id IS 'The customer price override that priced a metered usage line; NULL on catalog-priced and non-metered lines.';

CREATE INDEX invoice_lines_customer_price_override_id_idx
    ON billing.invoice_lines (merchant_id, customer_price_override_id)
    WHERE customer_price_override_id IS NOT NULL;

DROP INDEX billing.invoice_lines_metered_key;
CREATE UNIQUE INDEX invoice_lines_metered_key
    ON billing.invoice_lines (merchant_id, invoice_id, period_starts_at, price_id, customer_price_override_id, cell) NULLS NOT DISTINCT
    WHERE metered_quantity IS NOT NULL;
