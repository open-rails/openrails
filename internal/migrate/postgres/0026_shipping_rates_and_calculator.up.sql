-- Pluggable ShippingCalculator support, immutable manual per-merchant shipping
-- zone rates, and product shipping metadata (shipping_profile, shipping_spec).

-- Fail, and run again at the next start, rather than queue traffic behind a lock.
SET LOCAL lock_timeout = '5s';

-- Take ACCESS EXCLUSIVE locks upfront before altering so weaker locks cannot
-- upgrade and deadlock with concurrent readers/writers.
LOCK TABLE billing.products,
           billing.merchant_config_changes
    IN ACCESS EXCLUSIVE MODE;

-- ---------------------------------------------------------------------------
-- Product shipping metadata
-- ---------------------------------------------------------------------------

ALTER TABLE billing.products
    ADD COLUMN shipping_profile text CHECK (shipping_profile IS NULL OR (btrim(shipping_profile) = shipping_profile AND octet_length(shipping_profile) BETWEEN 1 AND 64)),
    ADD COLUMN shipping_spec jsonb CHECK (shipping_spec IS NULL OR jsonb_typeof(shipping_spec) = 'object');

COMMENT ON COLUMN billing.products.shipping_profile IS 'Optional shipping profile key (e.g. standard, heavy); NULL marks a digital/non-shippable product incurring zero shipping overhead.';
COMMENT ON COLUMN billing.products.shipping_spec IS 'Optional physical package metadata (weight_grams, length_mm, width_mm, height_mm, requires_signature) passed to external shipping calculators.';

-- ---------------------------------------------------------------------------
-- Manual per-merchant shipping zone rates
-- ---------------------------------------------------------------------------

CREATE TABLE billing.shipping_rates (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    id uuid NOT NULL DEFAULT uuidv7(),
    code text NOT NULL CHECK (btrim(code) = code AND octet_length(code) BETWEEN 1 AND 64),
    display_name text NOT NULL CHECK (btrim(display_name) = display_name AND octet_length(display_name) BETWEEN 1 AND 120),
    description text CHECK (description IS NULL OR (btrim(description) = description AND octet_length(description) BETWEEN 1 AND 240)),
    shipping_profile text CHECK (shipping_profile IS NULL OR (btrim(shipping_profile) = shipping_profile AND octet_length(shipping_profile) BETWEEN 1 AND 64)),
    currency text NOT NULL CHECK (currency ~ '^[A-Z]{3}$'),
    country text NOT NULL CHECK (country = '*' OR country ~ '^[A-Z]{2}$'),
    state text CHECK (state IS NULL OR (btrim(state) = state AND octet_length(state) BETWEEN 1 AND 64)),
    postal_code_prefix text CHECK (postal_code_prefix IS NULL OR (btrim(postal_code_prefix) = postal_code_prefix AND octet_length(postal_code_prefix) BETWEEN 1 AND 24)),
    base_amount bigint NOT NULL CHECK (base_amount >= 0),
    per_extra_unit_amount bigint NOT NULL DEFAULT 0 CHECK (per_extra_unit_amount >= 0),
    free_threshold_amount bigint CHECK (free_threshold_amount IS NULL OR free_threshold_amount >= 0),
    handling_days_min integer CHECK (handling_days_min IS NULL OR handling_days_min >= 0),
    handling_days_max integer CHECK (handling_days_max IS NULL OR handling_days_max >= 0),
    transit_days_min integer CHECK (transit_days_min IS NULL OR transit_days_min >= 0),
    transit_days_max integer CHECK (transit_days_max IS NULL OR transit_days_max >= 0),
    CHECK (handling_days_min IS NULL OR handling_days_max IS NULL OR handling_days_min <= handling_days_max),
    CHECK (transit_days_min IS NULL OR transit_days_max IS NULL OR transit_days_min <= transit_days_max),
    active boolean NOT NULL DEFAULT true,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (merchant_id, id)
);

COMMENT ON TABLE billing.shipping_rates IS 'Merchant-configured manual shipping zone rates keyed by speed tier code, optional shipping profile, currency, and destination scope; pricing, scope, and delivery-day terms are immutable once created and only display_name, description, and active may change. Retention: permanent, never pruned.';
COMMENT ON COLUMN billing.shipping_rates.code IS 'Stable speed tier identifier (e.g. standard, express) preserved when buyers change addresses.';
COMMENT ON COLUMN billing.shipping_rates.shipping_profile IS 'Optional product shipping_profile this rate targets; NULL acts as a catch-all rate for any shippable profile.';
COMMENT ON COLUMN billing.shipping_rates.base_amount IS 'Base shipping charge in currency native units (micros for fiat) for the first shippable unit.';
COMMENT ON COLUMN billing.shipping_rates.per_extra_unit_amount IS 'Incremental shipping charge in currency native units for each additional shippable unit beyond the first.';
COMMENT ON COLUMN billing.shipping_rates.free_threshold_amount IS 'Order subtotal threshold (evaluated per shipping.free_shipping_basis) at or above which this rate charges 0.';

CREATE UNIQUE INDEX shipping_rates_active_scope_key
    ON billing.shipping_rates (merchant_id, code, shipping_profile, currency, country, state, postal_code_prefix)
    NULLS NOT DISTINCT
    WHERE active;
CREATE INDEX shipping_rates_lookup_idx
    ON billing.shipping_rates (merchant_id, currency, country, state)
    WHERE active;
CREATE INDEX shipping_rates_created_idx
    ON billing.shipping_rates (merchant_id, created_at DESC, id DESC);

CREATE TRIGGER immutable_shipping_rates BEFORE DELETE OR UPDATE ON billing.shipping_rates
    FOR EACH ROW EXECUTE FUNCTION billing.guard_billing_fact_columns('display_name', 'description', 'active', 'updated_at');
CREATE TRIGGER immutable_shipping_rates_truncate BEFORE TRUNCATE ON billing.shipping_rates
    FOR EACH STATEMENT EXECUTE FUNCTION billing.reject_immutable_billing_fact();

-- ---------------------------------------------------------------------------
-- Configuration audit vocabulary
-- ---------------------------------------------------------------------------

ALTER TABLE billing.merchant_config_changes DROP CONSTRAINT merchant_config_changes_object_type_check;
ALTER TABLE billing.merchant_config_changes ADD CONSTRAINT merchant_config_changes_object_type_check
    CHECK (object_type IN ('product', 'price', 'meter', 'allowance', 'grant', 'merchant', 'messages', 'psp', 'custodian', 'controls', 'customer', 'discount', 'discount_code', 'tax_rate', 'shipping_rate')) NOT VALID;
