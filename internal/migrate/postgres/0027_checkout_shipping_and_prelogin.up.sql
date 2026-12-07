-- Pre-login checkout sessions (nullable customer_id while open/unbound),
-- shipping & address snapshots on checkout_sessions and invoices, and
-- Discounts -> Shipping -> Tax algebraic total enforcement (#1651 PR 3).
-- Owner decision (2026-12-06): Checkout sessions support pre-login merchant
-- creation, pluggable shipping calculation with cached options, and immutable
-- shipping/address snapshots copied to invoices (with PII scrubbed on erasure).

-- Fail, and run again at the next start, rather than queue traffic behind a lock.
SET LOCAL lock_timeout = '5s';

-- Take ACCESS EXCLUSIVE locks upfront before altering so weaker locks cannot
-- upgrade and deadlock with concurrent readers/writers.
LOCK TABLE billing.checkout_sessions,
           billing.invoices
    IN ACCESS EXCLUSIVE MODE;

-- ---------------------------------------------------------------------------
-- Checkout sessions: nullable pre-login customer_id + shipping & address state
-- ---------------------------------------------------------------------------

ALTER TABLE billing.checkout_sessions
    ALTER COLUMN customer_id DROP NOT NULL,
    ADD COLUMN collect_shipping boolean NOT NULL DEFAULT false,
    ADD COLUMN shipping_address jsonb CHECK (shipping_address IS NULL OR jsonb_typeof(shipping_address) = 'object'),
    ADD COLUMN billing_address jsonb CHECK (billing_address IS NULL OR jsonb_typeof(billing_address) = 'object'),
    ADD COLUMN shipping_options jsonb CHECK (shipping_options IS NULL OR jsonb_typeof(shipping_options) = 'array'),
    ADD COLUMN shipping_option jsonb CHECK (shipping_option IS NULL OR jsonb_typeof(shipping_option) = 'object'),
    ADD COLUMN shipping_amount bigint NOT NULL DEFAULT 0 CHECK (shipping_amount >= 0),
    ADD COLUMN shipping_provider text NOT NULL DEFAULT 'none' CHECK (shipping_provider IN ('none', 'manual', 'external')),
    ADD COLUMN shipping_quote_id text CHECK (shipping_quote_id IS NULL OR shipping_quote_id <> ''),
    ADD COLUMN shipping_quote_expires_at timestamptz,
    ADD CONSTRAINT checkout_sessions_customer_id_check CHECK (
        customer_id IS NOT NULL
        OR (
            origin = 'merchant'
            AND status IN ('open', 'expired')
            AND payment_status = 'requires_payment_method'
            AND collection_id IS NULL
            AND payment_id IS NULL
            AND payment_method_id IS NULL
            AND invoice_id IS NULL
        )
    ),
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
            AND shipping_amount = 0 AND shipping_provider = 'none'))
    );

COMMENT ON COLUMN billing.checkout_sessions.collect_shipping IS 'True when this checkout session requires or collects a physical shipping address and shipping option.';
COMMENT ON COLUMN billing.checkout_sessions.shipping_address IS 'Destination shipping address snapshot on the draft or checkout session; cleared on customer erasure.';
COMMENT ON COLUMN billing.checkout_sessions.billing_address IS 'Optional billing address snapshot on the draft or checkout session; cleared on customer erasure.';
COMMENT ON COLUMN billing.checkout_sessions.shipping_options IS 'Cached quoted shipping options array reused for option switching while shipping_quote_expires_at is in the future.';
COMMENT ON COLUMN billing.checkout_sessions.shipping_option IS 'Selected shipping option snapshot (including carrier, service, code, amount, and delivery estimate).';
COMMENT ON COLUMN billing.checkout_sessions.shipping_amount IS 'Selected shipping charge added to subtotal - discount_amount before tax; 0 when no shipping applies.';
COMMENT ON COLUMN billing.checkout_sessions.shipping_provider IS 'Shipping engine used for this checkout session: none, manual, or external.';
COMMENT ON COLUMN billing.checkout_sessions.shipping_quote_id IS 'Opaque quote reference returned by an external ShippingCalculator.';
COMMENT ON COLUMN billing.checkout_sessions.shipping_quote_expires_at IS 'Timestamp after which an external shipping quote must be refreshed before payment.';

-- ---------------------------------------------------------------------------
-- Invoices: immutable shipping/address snapshots + algebraic total check
-- ---------------------------------------------------------------------------

ALTER TABLE billing.invoices
    ADD COLUMN shipping_address jsonb CHECK (shipping_address IS NULL OR jsonb_typeof(shipping_address) = 'object'),
    ADD COLUMN billing_address jsonb CHECK (billing_address IS NULL OR jsonb_typeof(billing_address) = 'object'),
    ADD COLUMN shipping_option jsonb CHECK (shipping_option IS NULL OR jsonb_typeof(shipping_option) = 'object'),
    ADD COLUMN shipping_amount bigint NOT NULL DEFAULT 0 CHECK (shipping_amount >= 0),
    ADD COLUMN shipping_provider text NOT NULL DEFAULT 'none' CHECK (shipping_provider IN ('none', 'manual', 'external')),
    DROP CONSTRAINT invoices_breakdown_check,
    ADD CONSTRAINT invoices_breakdown_check CHECK ((subtotal >= 0 OR origin = 'usage') AND total = subtotal - discount_amount + shipping_amount + tax_amount);

COMMENT ON COLUMN billing.invoices.shipping_address IS 'Destination shipping address snapshot copied at settlement; cleared on customer erasure.';
COMMENT ON COLUMN billing.invoices.billing_address IS 'Optional billing address snapshot copied at settlement; cleared on customer erasure.';
COMMENT ON COLUMN billing.invoices.shipping_option IS 'Immutable selected shipping option snapshot (including delivery estimate) frozen onto the invoice.';
COMMENT ON COLUMN billing.invoices.shipping_amount IS 'Immutable shipping charge added to subtotal - discount_amount before tax; 0 when no shipping applies.';
COMMENT ON COLUMN billing.invoices.shipping_provider IS 'Immutable shipping engine used for this invoice: none, manual, or external.';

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
COMMENT ON FUNCTION billing.guard_finalized_invoice_facts() IS 'Forbids reverting a finalized invoice to draft or mutating its number, finalized_at, currency, subtotal, discount_amount, shipping_amount, shipping_provider, shipping_option, tax_amount, tax_inclusive_amount, tax_provider, tax_calculation_id, write-once external tax IDs, or total (while preserving usage invoice write-downs and GDPR erasure of PII address snapshots).';
