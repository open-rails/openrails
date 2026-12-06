-- Pluggable TaxCalculator support, manual per-merchant tax rates, frozen
-- checkout session tax lines, immutable invoice tax lines, product/customer
-- tax metadata, and refund/credit-note tax reversal tracking.

-- Fail, and run again at the next start, rather than queue traffic behind a lock.
SET LOCAL lock_timeout = '5s';

-- Take ACCESS EXCLUSIVE locks upfront before backfilling/altering so weaker
-- locks cannot upgrade and deadlock with concurrent readers/writers.
LOCK TABLE billing.products,
           billing.customers,
           billing.checkout_sessions,
           billing.checkout_session_lines,
           billing.invoices,
           billing.invoice_lines,
           billing.payments,
           billing.credit_notes,
           billing.credit_note_lines,
           billing.merchant_config_changes
    IN ACCESS EXCLUSIVE MODE;

-- ---------------------------------------------------------------------------
-- Product and customer tax metadata
-- ---------------------------------------------------------------------------

ALTER TABLE billing.products
    ADD COLUMN tax_code text CHECK (btrim(tax_code) = tax_code AND octet_length(tax_code) BETWEEN 1 AND 64);

COMMENT ON COLUMN billing.products.tax_code IS 'Optional vendor-neutral tax category code passed to external tax calculators.';

ALTER TABLE billing.customers
    ADD COLUMN tax_address jsonb CHECK (tax_address IS NULL OR jsonb_typeof(tax_address) = 'object'),
    ADD COLUMN tax_id_type text CHECK (btrim(tax_id_type) = tax_id_type AND octet_length(tax_id_type) BETWEEN 1 AND 64),
    ADD COLUMN tax_id_value text CHECK (btrim(tax_id_value) = tax_id_value AND octet_length(tax_id_value) BETWEEN 1 AND 128),
    ADD COLUMN tax_exempt text NOT NULL DEFAULT 'none' CHECK (tax_exempt IN ('none', 'exempt', 'reverse')),
    ADD CONSTRAINT customers_tax_id_pair_check CHECK ((tax_id_type IS NULL) = (tax_id_value IS NULL));

COMMENT ON COLUMN billing.customers.tax_address IS 'Customer tax jurisdiction address (country, optional state, postal_code, city, line1). Cleared on customer erasure.';
COMMENT ON COLUMN billing.customers.tax_id_type IS 'Customer tax identifier kind (e.g. eu_vat, us_ein); set together with tax_id_value. Cleared on customer erasure.';
COMMENT ON COLUMN billing.customers.tax_id_value IS 'Customer tax identifier value; set together with tax_id_type. Cleared on customer erasure.';
COMMENT ON COLUMN billing.customers.tax_exempt IS 'Customer tax exemption posture: none (standard taxation), exempt (0 tax), or reverse (reverse-charge 0 tax).';

-- ---------------------------------------------------------------------------
-- Manual per-merchant tax rates
-- ---------------------------------------------------------------------------

CREATE TABLE billing.tax_rates (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    id uuid NOT NULL DEFAULT uuidv7(),
    display_name text NOT NULL CHECK (btrim(display_name) <> '' AND octet_length(display_name) BETWEEN 1 AND 200),
    jurisdiction text CHECK (jurisdiction IS NULL OR (btrim(jurisdiction) <> '' AND octet_length(jurisdiction) BETWEEN 1 AND 128)),
    country text NOT NULL CHECK (country ~ '^[A-Z]{2}$'),
    state text CHECK (state IS NULL OR (btrim(state) = state AND octet_length(state) BETWEEN 1 AND 32)),
    postal_code_prefix text CHECK (postal_code_prefix IS NULL OR (btrim(postal_code_prefix) = postal_code_prefix AND octet_length(postal_code_prefix) BETWEEN 1 AND 32)),
    tax_type text NOT NULL CHECK (tax_type IN ('sales_tax', 'vat', 'gst', 'hst', 'pst', 'qst', 'other')),
    rate_ppm integer NOT NULL CHECK (rate_ppm BETWEEN 0 AND 1000000),
    inclusive boolean NOT NULL DEFAULT false,
    active boolean NOT NULL DEFAULT true,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (merchant_id, id)
);

COMMENT ON TABLE billing.tax_rates IS 'Merchant-configured manual tax rates keyed by jurisdiction scope (country, optional state, optional postal code prefix, and tax type); financial terms are immutable once created and only display_name and active may change. Retention: permanent, never pruned.';
COMMENT ON COLUMN billing.tax_rates.rate_ppm IS 'Tax rate in parts per million (0..1000000, e.g. 8.875% = 88750).';
COMMENT ON COLUMN billing.tax_rates.inclusive IS 'Whether the tax rate is included in the catalog price (true) or added on top of it (false).';

CREATE UNIQUE INDEX tax_rates_active_scope_key ON billing.tax_rates (merchant_id, country, state, postal_code_prefix, tax_type) NULLS NOT DISTINCT WHERE active;
CREATE INDEX tax_rates_lookup_idx ON billing.tax_rates (merchant_id, country, state) WHERE active;
CREATE INDEX tax_rates_created_idx ON billing.tax_rates (merchant_id, created_at DESC, id DESC);

CREATE TRIGGER immutable_tax_rates BEFORE DELETE OR UPDATE ON billing.tax_rates
    FOR EACH ROW EXECUTE FUNCTION billing.guard_billing_fact_columns('display_name', 'active', 'updated_at');
CREATE TRIGGER immutable_tax_rates_truncate BEFORE TRUNCATE ON billing.tax_rates
    FOR EACH STATEMENT EXECUTE FUNCTION billing.reject_immutable_billing_fact();

-- ---------------------------------------------------------------------------
-- Checkout session tax columns and frozen tax lines
-- ---------------------------------------------------------------------------

ALTER TABLE billing.checkout_sessions
    ADD COLUMN tax_amount bigint CHECK (tax_amount >= 0),
    ADD COLUMN tax_inclusive_amount bigint CHECK (tax_inclusive_amount >= 0),
    ADD COLUMN tax_provider text CHECK (tax_provider IN ('none', 'manual', 'external')),
    ADD COLUMN tax_calculation_id text CHECK (tax_calculation_id <> ''),
    ADD COLUMN tax_address jsonb CHECK (tax_address IS NULL OR jsonb_typeof(tax_address) = 'object'),
    ADD COLUMN tax_exempt text CHECK (tax_exempt IN ('none', 'exempt', 'reverse')),
    ADD COLUMN customer_tax_id jsonb CHECK (customer_tax_id IS NULL OR jsonb_typeof(customer_tax_id) = 'object');

UPDATE billing.checkout_sessions
SET tax_amount = 0,
    tax_inclusive_amount = 0,
    tax_provider = 'none',
    tax_exempt = 'none'
WHERE status <> 'draft';

ALTER TABLE billing.checkout_sessions
    DROP CONSTRAINT checkout_sessions_draft_check,
    ADD CONSTRAINT checkout_sessions_draft_check CHECK (
        (status = 'draft') = (draft_lines IS NOT NULL)
        AND (status = 'draft') = (currency IS NULL)
        AND (status = 'draft') = (subtotal IS NULL)
        AND (status = 'draft') = (discount_amount IS NULL)
        AND (status = 'draft') = (tax_amount IS NULL)
        AND (status = 'draft') = (tax_inclusive_amount IS NULL)
        AND (status = 'draft') = (tax_provider IS NULL)
        AND (status = 'draft') = (tax_exempt IS NULL)
        AND (status = 'draft') = (total IS NULL)
        AND (status = 'draft' OR (total = subtotal - discount_amount + tax_amount AND draft_discount_code IS NULL))
        AND (status <> 'draft' OR (origin = 'customer' AND idempotency_key IS NULL AND lines_digest IS NULL
            AND collection_id IS NULL AND payment_id IS NULL AND pay_url_secret_hash IS NULL AND purchase_number IS NULL
            AND discount_id IS NULL AND discount_code_id IS NULL AND tax_calculation_id IS NULL AND customer_tax_id IS NULL))
    );

COMMENT ON COLUMN billing.checkout_sessions.tax_amount IS 'Exclusive tax added to subtotal - discount_amount; 0 when tax is disabled or inclusive.';
COMMENT ON COLUMN billing.checkout_sessions.tax_inclusive_amount IS 'Inclusive tax already contained within subtotal - discount_amount; never added to total.';
COMMENT ON COLUMN billing.checkout_sessions.tax_provider IS 'Tax engine used when freezing the checkout session: none, manual, or external.';
COMMENT ON COLUMN billing.checkout_sessions.tax_calculation_id IS 'Opaque calculation reference returned by an external TaxCalculator.';
COMMENT ON COLUMN billing.checkout_sessions.tax_address IS 'Tax jurisdiction address supplied on the draft or frozen onto the checkout session.';
COMMENT ON COLUMN billing.checkout_sessions.tax_exempt IS 'Frozen customer tax exemption posture at checkout creation: none, exempt, or reverse.';
COMMENT ON COLUMN billing.checkout_sessions.customer_tax_id IS 'Frozen customer tax identifier ({type, value}) at checkout creation; cleared on customer erasure.';

ALTER TABLE billing.checkout_session_lines
    ADD COLUMN tax_amount bigint NOT NULL DEFAULT 0 CHECK (tax_amount >= 0),
    ADD COLUMN tax_inclusive_amount bigint NOT NULL DEFAULT 0 CHECK (tax_inclusive_amount >= 0);

CREATE TABLE billing.checkout_session_tax_lines (
    merchant_id uuid NOT NULL,
    checkout_session_id uuid NOT NULL,
    "position" integer NOT NULL CHECK ("position" >= 0),
    line_position integer CHECK (line_position IS NULL OR (line_position >= 0 AND line_position < 100)),
    tax_rate_id uuid,
    display_name text NOT NULL CHECK (btrim(display_name) <> '' AND octet_length(display_name) <= 200),
    jurisdiction text CHECK (jurisdiction IS NULL OR (btrim(jurisdiction) <> '' AND octet_length(jurisdiction) <= 128)),
    tax_type text NOT NULL CHECK (tax_type IN ('sales_tax', 'vat', 'gst', 'hst', 'pst', 'qst', 'other')),
    rate_ppm integer NOT NULL CHECK (rate_ppm BETWEEN 0 AND 1000000),
    inclusive boolean NOT NULL DEFAULT false,
    taxable_amount bigint NOT NULL CHECK (taxable_amount >= 0),
    tax_amount bigint NOT NULL CHECK (tax_amount >= 0),
    taxability_reason text NOT NULL DEFAULT 'standard' CHECK (taxability_reason IN ('standard', 'zero_rated', 'exempt', 'reverse_charge', 'not_subject_to_tax')),
    provider_ref text CHECK (provider_ref IS NULL OR provider_ref <> ''),
    PRIMARY KEY (merchant_id, checkout_session_id, "position"),
    CONSTRAINT checkout_session_tax_lines_session_fkey FOREIGN KEY (merchant_id, checkout_session_id) REFERENCES billing.checkout_sessions (merchant_id, id) ON DELETE CASCADE,
    CONSTRAINT checkout_session_tax_lines_line_fkey FOREIGN KEY (merchant_id, checkout_session_id, line_position) REFERENCES billing.checkout_session_lines (merchant_id, checkout_session_id, "position") ON DELETE CASCADE,
    CONSTRAINT checkout_session_tax_lines_rate_fkey FOREIGN KEY (merchant_id, tax_rate_id) REFERENCES billing.tax_rates (merchant_id, id) ON DELETE RESTRICT
);

COMMENT ON TABLE billing.checkout_session_tax_lines IS 'Frozen tax breakdown lines copied to invoice_tax_lines at checkout settlement. Retention: deleted with their checkout session.';

-- ---------------------------------------------------------------------------
-- Invoice tax columns and immutable invoice_tax_lines
-- ---------------------------------------------------------------------------

ALTER TABLE billing.invoices
    ADD COLUMN tax_amount bigint NOT NULL DEFAULT 0 CHECK (tax_amount >= 0),
    ADD COLUMN tax_inclusive_amount bigint NOT NULL DEFAULT 0 CHECK (tax_inclusive_amount >= 0),
    ADD COLUMN tax_provider text NOT NULL DEFAULT 'none' CHECK (tax_provider IN ('none', 'manual', 'external')),
    ADD COLUMN tax_calculation_id text CHECK (tax_calculation_id <> ''),
    ADD COLUMN external_tax_transaction_id text CHECK (external_tax_transaction_id <> ''),
    ADD COLUMN external_tax_void_reversal_id text CHECK (external_tax_void_reversal_id <> ''),
    ADD COLUMN tax_address jsonb CHECK (tax_address IS NULL OR jsonb_typeof(tax_address) = 'object'),
    ADD COLUMN tax_exempt text NOT NULL DEFAULT 'none' CHECK (tax_exempt IN ('none', 'exempt', 'reverse')),
    ADD COLUMN customer_tax_id jsonb CHECK (customer_tax_id IS NULL OR jsonb_typeof(customer_tax_id) = 'object'),
    DROP CONSTRAINT invoices_breakdown_check,
    ADD CONSTRAINT invoices_breakdown_check CHECK ((subtotal >= 0 OR origin = 'usage') AND total = subtotal - discount_amount + tax_amount);

COMMENT ON COLUMN billing.invoices.tax_amount IS 'Exclusive tax added to subtotal - discount_amount; 0 when tax is disabled or inclusive.';
COMMENT ON COLUMN billing.invoices.tax_inclusive_amount IS 'Inclusive tax contained within subtotal - discount_amount; never added to total.';
COMMENT ON COLUMN billing.invoices.tax_provider IS 'Tax engine used for this invoice: none, manual, or external.';
COMMENT ON COLUMN billing.invoices.tax_calculation_id IS 'Opaque calculation reference passed to an external TaxCalculator on commit.';
COMMENT ON COLUMN billing.invoices.external_tax_transaction_id IS 'External tax transaction id recorded write-once by the durable tax commit worker.';
COMMENT ON COLUMN billing.invoices.external_tax_void_reversal_id IS 'External tax reversal id recorded write-once when a committed externally-taxed invoice is voided.';
COMMENT ON COLUMN billing.invoices.tax_address IS 'Snapshot of the tax jurisdiction address applied when pricing this invoice; cleared on customer erasure.';
COMMENT ON COLUMN billing.invoices.tax_exempt IS 'Snapshot of customer tax exemption posture at invoice pricing: none, exempt, or reverse.';
COMMENT ON COLUMN billing.invoices.customer_tax_id IS 'Snapshot of customer tax identifier ({type, value}) applied to this invoice; cleared on customer erasure.';

CREATE OR REPLACE FUNCTION billing.guard_finalized_invoice_facts() RETURNS trigger
LANGUAGE plpgsql SET search_path TO 'pg_catalog', 'billing', 'pg_temp' AS $$
BEGIN
    IF OLD.status <> 'draft' THEN
        IF NEW.status = 'draft' THEN
            RAISE EXCEPTION 'finalized invoice cannot revert to draft' USING ERRCODE = '23514';
        END IF;
        IF NEW.number IS DISTINCT FROM OLD.number
           OR NEW.finalized_at IS DISTINCT FROM OLD.finalized_at
           OR NEW.currency IS DISTINCT FROM OLD.currency
           OR NEW.discount_amount IS DISTINCT FROM OLD.discount_amount
           OR NEW.tax_amount IS DISTINCT FROM OLD.tax_amount
           OR NEW.tax_inclusive_amount IS DISTINCT FROM OLD.tax_inclusive_amount
           OR NEW.tax_provider IS DISTINCT FROM OLD.tax_provider
           OR NEW.tax_calculation_id IS DISTINCT FROM OLD.tax_calculation_id
           OR (OLD.external_tax_transaction_id IS NOT NULL AND NEW.external_tax_transaction_id IS DISTINCT FROM OLD.external_tax_transaction_id)
           OR (OLD.external_tax_void_reversal_id IS NOT NULL AND NEW.external_tax_void_reversal_id IS DISTINCT FROM OLD.external_tax_void_reversal_id) THEN
            RAISE EXCEPTION 'immutable facts of finalized invoice cannot be modified' USING ERRCODE = '23514';
        END IF;
        IF NEW.subtotal IS DISTINCT FROM OLD.subtotal OR NEW.total IS DISTINCT FROM OLD.total THEN
            -- Issued usage invoices allow equal write-downs (price drops and won chargeback recoveries) while open or uncollectible.
            IF NOT (
                OLD.origin = 'usage'
                AND OLD.status IN ('open', 'uncollectible')
                AND NEW.subtotal < OLD.subtotal
                AND (OLD.subtotal - NEW.subtotal) = (OLD.total - NEW.total)
            ) THEN
                RAISE EXCEPTION 'immutable amounts of finalized invoice cannot be modified' USING ERRCODE = '23514';
            END IF;
        END IF;
    END IF;
    RETURN NEW;
END;
$$;
COMMENT ON FUNCTION billing.guard_finalized_invoice_facts() IS 'Forbids reverting a finalized invoice to draft or mutating its number, finalized_at, currency, subtotal, discount_amount, tax_amount, tax_inclusive_amount, tax_provider, tax_calculation_id, write-once external tax IDs, or total (while preserving usage invoice write-downs).';

ALTER TABLE billing.invoice_lines
    ADD COLUMN tax_amount bigint NOT NULL DEFAULT 0 CHECK (tax_amount >= 0),
    ADD COLUMN tax_inclusive_amount bigint NOT NULL DEFAULT 0 CHECK (tax_inclusive_amount >= 0);

CREATE TABLE billing.invoice_tax_lines (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    id uuid NOT NULL DEFAULT uuidv7(),
    invoice_id uuid NOT NULL,
    "position" integer NOT NULL CHECK ("position" >= 0),
    invoice_line_id uuid,
    tax_rate_id uuid,
    display_name text NOT NULL CHECK (btrim(display_name) <> '' AND octet_length(display_name) <= 200),
    jurisdiction text CHECK (jurisdiction IS NULL OR (btrim(jurisdiction) <> '' AND octet_length(jurisdiction) <= 128)),
    tax_type text NOT NULL CHECK (tax_type IN ('sales_tax', 'vat', 'gst', 'hst', 'pst', 'qst', 'other')),
    rate_ppm integer NOT NULL CHECK (rate_ppm BETWEEN 0 AND 1000000),
    inclusive boolean NOT NULL DEFAULT false,
    taxable_amount bigint NOT NULL CHECK (taxable_amount >= 0),
    tax_amount bigint NOT NULL CHECK (tax_amount >= 0),
    taxability_reason text NOT NULL DEFAULT 'standard' CHECK (taxability_reason IN ('standard', 'zero_rated', 'exempt', 'reverse_charge', 'not_subject_to_tax')),
    provider_ref text CHECK (provider_ref IS NULL OR provider_ref <> ''),
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (merchant_id, id),
    CONSTRAINT invoice_tax_lines_invoice_position_key UNIQUE (merchant_id, invoice_id, "position"),
    CONSTRAINT invoice_tax_lines_invoice_fkey FOREIGN KEY (merchant_id, invoice_id) REFERENCES billing.invoices (merchant_id, id) ON DELETE RESTRICT,
    CONSTRAINT invoice_tax_lines_invoice_line_fkey FOREIGN KEY (merchant_id, invoice_line_id) REFERENCES billing.invoice_lines (merchant_id, id) ON DELETE RESTRICT,
    CONSTRAINT invoice_tax_lines_rate_fkey FOREIGN KEY (merchant_id, tax_rate_id) REFERENCES billing.tax_rates (merchant_id, id) ON DELETE RESTRICT
);

COMMENT ON TABLE billing.invoice_tax_lines IS 'Immutable tax breakdown lines recorded when an invoice is finalized or settled. Retention: permanent, never pruned.';

CREATE INDEX invoice_tax_lines_invoice_idx ON billing.invoice_tax_lines (merchant_id, invoice_id, "position");
CREATE INDEX invoice_tax_lines_invoice_line_idx ON billing.invoice_tax_lines (merchant_id, invoice_line_id) WHERE invoice_line_id IS NOT NULL;

CREATE TRIGGER immutable_invoice_tax_lines BEFORE DELETE OR UPDATE ON billing.invoice_tax_lines
    FOR EACH ROW EXECUTE FUNCTION billing.reject_immutable_billing_fact();
CREATE TRIGGER immutable_invoice_tax_lines_truncate BEFORE TRUNCATE ON billing.invoice_tax_lines
    FOR EACH STATEMENT EXECUTE FUNCTION billing.reject_immutable_billing_fact();

-- ---------------------------------------------------------------------------
-- Refund and credit note tax reversal tracking
-- ---------------------------------------------------------------------------

ALTER TABLE billing.payments
    ADD COLUMN tax_reversed_amount bigint CHECK (tax_reversed_amount IS NULL OR (reversal_kind = 'refund' AND tax_reversed_amount >= 0)),
    ADD COLUMN external_tax_reversal_id text CHECK (external_tax_reversal_id IS NULL OR (reversal_kind = 'refund' AND external_tax_reversal_id <> ''));

COMMENT ON COLUMN billing.payments.tax_reversed_amount IS 'Pro-rata tax portion reversed by a refund payment; NULL on non-refund rows.';
COMMENT ON COLUMN billing.payments.external_tax_reversal_id IS 'External tax reversal id recorded by the durable tax reversal worker for a standalone refund.';

ALTER TABLE billing.credit_notes
    ADD COLUMN tax_inclusive_amount bigint NOT NULL DEFAULT 0 CHECK (tax_inclusive_amount >= 0),
    ADD COLUMN external_tax_reversal_id text CHECK (external_tax_reversal_id <> '');

COMMENT ON COLUMN billing.credit_notes.tax_inclusive_amount IS 'Inclusive tax portion reversed within subtotal (not added to total); tracks pro-rata VAT/GST reversals with zero penny drift.';
COMMENT ON COLUMN billing.credit_notes.external_tax_reversal_id IS 'External tax reversal id recorded write-once by the durable tax reversal worker.';

ALTER TABLE billing.credit_note_lines
    ADD COLUMN tax_inclusive_amount bigint NOT NULL DEFAULT 0 CHECK (tax_inclusive_amount >= 0);

COMMENT ON COLUMN billing.credit_note_lines.tax_inclusive_amount IS 'Inclusive tax portion reversed within this credit note line amount (not added to total).';

CREATE FUNCTION billing.guard_credit_note_immutability() RETURNS trigger
LANGUAGE plpgsql SET search_path TO 'pg_catalog', 'billing', 'pg_temp' AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'immutable billing facts in % cannot be modified', TG_TABLE_NAME USING ERRCODE = '23514';
    END IF;
    IF OLD.external_tax_reversal_id IS NULL
       AND NEW.external_tax_reversal_id IS NOT NULL
       AND (to_jsonb(NEW) - 'external_tax_reversal_id') IS NOT DISTINCT FROM (to_jsonb(OLD) - 'external_tax_reversal_id') THEN
        RETURN NEW;
    END IF;
    RAISE EXCEPTION 'immutable billing facts in % cannot be modified', TG_TABLE_NAME USING ERRCODE = '23514';
END;
$$;
COMMENT ON FUNCTION billing.guard_credit_note_immutability() IS 'Keeps all credit note financial facts strictly immutable while permitting write-once recording of external_tax_reversal_id.';
REVOKE ALL ON FUNCTION billing.guard_credit_note_immutability() FROM PUBLIC;

DROP TRIGGER immutable_credit_notes ON billing.credit_notes;
CREATE TRIGGER immutable_credit_notes BEFORE DELETE OR UPDATE ON billing.credit_notes
    FOR EACH ROW EXECUTE FUNCTION billing.guard_credit_note_immutability();

-- ---------------------------------------------------------------------------
-- Configuration audit vocabulary
-- ---------------------------------------------------------------------------

ALTER TABLE billing.merchant_config_changes DROP CONSTRAINT merchant_config_changes_object_type_check;
ALTER TABLE billing.merchant_config_changes ADD CONSTRAINT merchant_config_changes_object_type_check
    CHECK (object_type IN ('product', 'price', 'meter', 'allowance', 'grant', 'merchant', 'messages', 'psp', 'custodian', 'controls', 'customer', 'webhook_endpoint', 'discount', 'discount_code', 'tax_rate'));
