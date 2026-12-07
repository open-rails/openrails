-- Retire built-in manual tax rates (billing.tax_rates and tax_provider = 'manual'),
-- remove tax_rate_id foreign keys from tax line tables, tighten tax_provider
-- checks to ('none', 'external'), add immutable-once-finalized tax_provider_key,
-- tax_behavior, and tax_valuation snapshots on checkout_sessions and invoices,
-- and replace 'tax_rate' with 'tax_provider' in merchant_config_changes.
--
-- Owner decision (2026-12-06): OpenRails is a plug-in host for external
-- tax-remittance providers, never a built-in tax-rate management service.
--
-- Historical billing.merchant_config_changes rows with object_type = 'tax_rate'
-- are preserved intact (the table is append-only under immutable_merchant_config_changes);
-- the updated CHECK constraint is added NOT VALID to reject new 'tax_rate' writes
-- without breaking existing audit history.

-- Fail, and run again at the next start, rather than queue traffic behind a lock.
SET LOCAL lock_timeout = '5s';

-- Take ACCESS EXCLUSIVE locks upfront before altering so weaker locks cannot
-- upgrade and deadlock with concurrent readers/writers.
LOCK TABLE billing.checkout_sessions,
           billing.checkout_session_tax_lines,
           billing.invoices,
           billing.invoice_tax_lines,
           billing.merchant_config_changes
    IN ACCESS EXCLUSIVE MODE;

-- ---------------------------------------------------------------------------
-- Drop tax_rate_id references and billing.tax_rates
-- ---------------------------------------------------------------------------

ALTER TABLE billing.checkout_session_tax_lines DROP CONSTRAINT checkout_session_tax_lines_rate_fkey;
ALTER TABLE billing.checkout_session_tax_lines DROP COLUMN tax_rate_id;

ALTER TABLE billing.invoice_tax_lines DROP CONSTRAINT invoice_tax_lines_rate_fkey;
ALTER TABLE billing.invoice_tax_lines DROP COLUMN tax_rate_id;

DROP TABLE IF EXISTS billing.tax_rates;

-- ---------------------------------------------------------------------------
-- Checkout sessions: tighten tax_provider and add provider key, behavior, valuation
-- ---------------------------------------------------------------------------

UPDATE billing.checkout_sessions
SET tax_provider = 'none'
WHERE tax_provider = 'manual';

ALTER TABLE billing.checkout_sessions
    DROP CONSTRAINT checkout_sessions_tax_provider_check,
    ADD CONSTRAINT checkout_sessions_tax_provider_check CHECK (tax_provider IN ('none', 'external')),
    ADD COLUMN tax_provider_key text CHECK (tax_provider_key IS NULL OR tax_provider_key <> ''),
    ADD COLUMN tax_behavior text CHECK (tax_behavior IS NULL OR tax_behavior IN ('exclusive', 'inclusive')),
    ADD COLUMN tax_valuation jsonb CHECK (tax_valuation IS NULL OR jsonb_typeof(tax_valuation) = 'object'),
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
        AND (status = 'draft' OR (total = subtotal - discount_amount + shipping_amount + tax_amount AND draft_discount_code IS NULL))
        AND (status <> 'draft' OR (origin = 'customer' AND idempotency_key IS NULL AND lines_digest IS NULL
            AND collection_id IS NULL AND payment_id IS NULL AND pay_url_secret_hash IS NULL AND purchase_number IS NULL
            AND discount_id IS NULL AND discount_code_id IS NULL AND tax_calculation_id IS NULL AND customer_tax_id IS NULL
            AND tax_provider_key IS NULL AND tax_behavior IS NULL AND tax_valuation IS NULL
            AND shipping_amount = 0 AND shipping_provider = 'none'))
    );

COMMENT ON COLUMN billing.checkout_sessions.tax_provider IS 'Tax engine used when freezing the checkout session: none or external.';
COMMENT ON COLUMN billing.checkout_sessions.tax_provider_key IS 'Per-merchant Vault tax_providers/<key> identifier that calculated tax for this checkout session; NULL when none or host-embedded.';
COMMENT ON COLUMN billing.checkout_sessions.tax_behavior IS 'Frozen tax behavior applied when pricing this checkout session: exclusive or inclusive.';
COMMENT ON COLUMN billing.checkout_sessions.tax_valuation IS 'Frozen sale-time currency valuation snapshot (e.g. SOL to USD via Pyth) used to calculate, commit, and reverse tax.';

-- ---------------------------------------------------------------------------
-- Invoices: tighten tax_provider, add immutable provider key, behavior, valuation
-- ---------------------------------------------------------------------------

ALTER TABLE billing.invoices DISABLE TRIGGER guard_finalized_invoice_facts;
UPDATE billing.invoices
SET tax_provider = 'none'
WHERE tax_provider = 'manual';
ALTER TABLE billing.invoices ENABLE TRIGGER guard_finalized_invoice_facts;

ALTER TABLE billing.invoices
    DROP CONSTRAINT invoices_tax_provider_check,
    ADD CONSTRAINT invoices_tax_provider_check CHECK (tax_provider IN ('none', 'external')),
    ADD COLUMN tax_provider_key text CHECK (tax_provider_key IS NULL OR tax_provider_key <> ''),
    ADD COLUMN tax_behavior text CHECK (tax_behavior IS NULL OR tax_behavior IN ('exclusive', 'inclusive')),
    ADD COLUMN tax_valuation jsonb CHECK (tax_valuation IS NULL OR jsonb_typeof(tax_valuation) = 'object');

COMMENT ON COLUMN billing.invoices.tax_provider IS 'Tax engine used for this invoice: none or external.';
COMMENT ON COLUMN billing.invoices.tax_provider_key IS 'Immutable per-merchant Vault tax_providers/<key> identifier that calculated tax for this invoice; routes Commit and Reverse even after archival.';
COMMENT ON COLUMN billing.invoices.tax_behavior IS 'Immutable tax behavior applied when pricing this invoice: exclusive or inclusive.';
COMMENT ON COLUMN billing.invoices.tax_valuation IS 'Immutable sale-time currency valuation snapshot (e.g. SOL to USD via Pyth) used by Commit and Reverse workers.';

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
           OR NEW.shipping_amount IS DISTINCT FROM OLD.shipping_amount
           OR NEW.shipping_provider IS DISTINCT FROM OLD.shipping_provider
           OR NEW.shipping_option IS DISTINCT FROM OLD.shipping_option
           OR NEW.tax_amount IS DISTINCT FROM OLD.tax_amount
           OR NEW.tax_inclusive_amount IS DISTINCT FROM OLD.tax_inclusive_amount
           OR NEW.tax_provider IS DISTINCT FROM OLD.tax_provider
           OR NEW.tax_provider_key IS DISTINCT FROM OLD.tax_provider_key
           OR NEW.tax_behavior IS DISTINCT FROM OLD.tax_behavior
           OR NEW.tax_valuation IS DISTINCT FROM OLD.tax_valuation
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
COMMENT ON FUNCTION billing.guard_finalized_invoice_facts() IS 'Forbids reverting a finalized invoice to draft or mutating its number, finalized_at, currency, subtotal, discount_amount, shipping_amount, shipping_provider, shipping_option, tax_amount, tax_inclusive_amount, tax_provider, tax_provider_key, tax_behavior, tax_valuation, tax_calculation_id, write-once external tax IDs, or total (while preserving usage invoice write-downs and GDPR erasure of PII address snapshots).';

-- ---------------------------------------------------------------------------
-- Configuration audit vocabulary: replace 'tax_rate' with 'tax_provider'
-- ---------------------------------------------------------------------------

ALTER TABLE billing.merchant_config_changes DROP CONSTRAINT merchant_config_changes_object_type_check;
ALTER TABLE billing.merchant_config_changes ADD CONSTRAINT merchant_config_changes_object_type_check
    CHECK (object_type IN ('product', 'price', 'meter', 'allowance', 'grant', 'merchant', 'messages', 'psp', 'custodian', 'controls', 'customer', 'discount', 'discount_code', 'tax_provider', 'shipping_rate')) NOT VALID;
