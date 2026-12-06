-- Reusable discounts, customer-facing promo codes, atomic discount redemptions,
-- recurring engine-subscription discounts, and checkout/invoice subtotal and
-- discount breakdowns.

CREATE TABLE billing.discounts (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    id uuid NOT NULL DEFAULT uuidv7(),
    name text NOT NULL CHECK (btrim(name) <> '' AND octet_length(name) BETWEEN 1 AND 200),
    kind text NOT NULL CHECK (kind IN ('percent', 'fixed')),
    percent_bps integer CHECK (percent_bps BETWEEN 1 AND 10000),
    amount bigint CHECK (amount > 0),
    currency text CHECK (currency ~ '^[A-Z0-9]{3,12}$'),
    duration text NOT NULL CHECK (duration IN ('once', 'repeating', 'forever')),
    duration_cycles integer CHECK (duration_cycles BETWEEN 1 AND 1200),
    applies_to_product_ids uuid[] CHECK (
        applies_to_product_ids IS NULL
        OR (COALESCE(array_ndims(applies_to_product_ids), 1) = 1
            AND cardinality(applies_to_product_ids) BETWEEN 1 AND 100
            AND array_position(applies_to_product_ids, NULL::uuid) IS NULL)
    ),
    applies_to_price_ids uuid[] CHECK (
        applies_to_price_ids IS NULL
        OR (COALESCE(array_ndims(applies_to_price_ids), 1) = 1
            AND cardinality(applies_to_price_ids) BETWEEN 1 AND 100
            AND array_position(applies_to_price_ids, NULL::uuid) IS NULL)
    ),
    min_subtotal bigint CHECK (min_subtotal > 0),
    min_subtotal_currency text CHECK (min_subtotal_currency ~ '^[A-Z0-9]{3,12}$'),
    first_time_only boolean NOT NULL DEFAULT false,
    max_redemptions integer CHECK (max_redemptions > 0),
    max_redemptions_per_customer integer CHECK (max_redemptions_per_customer > 0),
    redeem_by timestamptz,
    status text NOT NULL DEFAULT 'active' CHECK (status IN ('active', 'archived')),
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    archived_at timestamptz,
    PRIMARY KEY (merchant_id, id),
    CONSTRAINT discounts_kind_terms_check CHECK (
        (kind = 'percent' AND percent_bps IS NOT NULL AND amount IS NULL AND currency IS NULL)
        OR (kind = 'fixed' AND percent_bps IS NULL AND amount IS NOT NULL AND currency IS NOT NULL)
    ),
    CONSTRAINT discounts_repeating_cycles_check CHECK ((duration = 'repeating') = (duration_cycles IS NOT NULL)),
    CONSTRAINT discounts_min_subtotal_pair_check CHECK ((min_subtotal IS NULL) = (min_subtotal_currency IS NULL)),
    CONSTRAINT discounts_min_subtotal_currency_match_check CHECK (currency IS NULL OR min_subtotal_currency IS NULL OR currency = min_subtotal_currency),
    CONSTRAINT discounts_archived_check CHECK ((status = 'archived') = (archived_at IS NOT NULL)),
    CONSTRAINT discounts_per_customer_cap_check CHECK (max_redemptions IS NULL OR max_redemptions_per_customer IS NULL OR max_redemptions_per_customer <= max_redemptions)
);

COMMENT ON TABLE billing.discounts IS 'Reusable merchant discount definitions (percent in basis points or fixed amount in one currency) with immutable financial terms. Retention: permanent, never pruned.';
COMMENT ON COLUMN billing.discounts.percent_bps IS 'Percentage off in basis points (1..10000, where 10000 is 100%); NULL on a fixed discount.';
COMMENT ON COLUMN billing.discounts.amount IS 'Fixed discount amount in native currency units; NULL on a percent discount.';
COMMENT ON COLUMN billing.discounts.duration IS 'How long the discount applies: once (first invoice only), repeating (duration_cycles billing cycles on engine-owned subscriptions), or forever.';

CREATE INDEX discounts_created_idx ON billing.discounts (merchant_id, created_at DESC, id DESC);
CREATE INDEX discounts_status_created_idx ON billing.discounts (merchant_id, status, created_at DESC, id DESC);

CREATE TRIGGER immutable_discounts BEFORE DELETE OR UPDATE ON billing.discounts
    FOR EACH ROW EXECUTE FUNCTION billing.guard_billing_fact_columns('name', 'max_redemptions', 'max_redemptions_per_customer', 'redeem_by', 'status', 'updated_at', 'archived_at');
CREATE TRIGGER immutable_discounts_truncate BEFORE TRUNCATE ON billing.discounts
    FOR EACH STATEMENT EXECUTE FUNCTION billing.reject_immutable_billing_fact();

CREATE TABLE billing.discount_codes (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    id uuid NOT NULL DEFAULT uuidv7(),
    discount_id uuid NOT NULL,
    code text NOT NULL CHECK (octet_length(code) BETWEEN 1 AND 64 AND code ~ '^[A-Za-z0-9_-]+$'),
    code_normalized text GENERATED ALWAYS AS (upper(code)) STORED,
    customer_id uuid,
    max_redemptions integer CHECK (max_redemptions > 0),
    max_redemptions_per_customer integer CHECK (max_redemptions_per_customer > 0),
    expires_at timestamptz,
    status text NOT NULL DEFAULT 'active' CHECK (status IN ('active', 'inactive')),
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (merchant_id, id),
    CONSTRAINT discount_codes_discount_id_id_key UNIQUE (merchant_id, discount_id, id),
    CONSTRAINT discount_codes_discount_fkey FOREIGN KEY (merchant_id, discount_id) REFERENCES billing.discounts (merchant_id, id) ON DELETE RESTRICT,
    CONSTRAINT discount_codes_customer_fkey FOREIGN KEY (merchant_id, customer_id) REFERENCES billing.customers (merchant_id, id) ON DELETE RESTRICT,
    CONSTRAINT discount_codes_per_customer_cap_check CHECK (max_redemptions IS NULL OR max_redemptions_per_customer IS NULL OR max_redemptions_per_customer <= max_redemptions)
);

COMMENT ON TABLE billing.discount_codes IS 'Customer-facing promo codes pointing to reusable discounts, unique case-insensitively per merchant. Retention: permanent, never pruned.';
COMMENT ON COLUMN billing.discount_codes.code_normalized IS 'Uppercase code used for case-insensitive uniqueness and lookup.';

CREATE UNIQUE INDEX discount_codes_merchant_code_key ON billing.discount_codes (merchant_id, code_normalized);
CREATE INDEX discount_codes_discount_idx ON billing.discount_codes (merchant_id, discount_id, created_at DESC, id DESC);
CREATE INDEX discount_codes_created_idx ON billing.discount_codes (merchant_id, created_at DESC, id DESC);

CREATE TABLE billing.discount_redemptions (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    id uuid NOT NULL DEFAULT uuidv7(),
    discount_id uuid NOT NULL,
    discount_code_id uuid,
    customer_id uuid NOT NULL,
    checkout_session_id uuid,
    invoice_id uuid,
    subscription_id uuid,
    status text NOT NULL CHECK (status IN ('reserved', 'redeemed', 'released')),
    currency text NOT NULL CHECK (currency ~ '^[A-Z0-9]{3,12}$'),
    discount_amount bigint NOT NULL CHECK (discount_amount >= 0),
    reserved_at timestamptz NOT NULL DEFAULT now(),
    redeemed_at timestamptz,
    released_at timestamptz,
    release_reason text CHECK (release_reason IN ('session_expired', 'session_updated', 'invoice_voided', 'payment_abandoned')),
    PRIMARY KEY (merchant_id, id),
    CONSTRAINT discount_redemptions_discount_fkey FOREIGN KEY (merchant_id, discount_id) REFERENCES billing.discounts (merchant_id, id) ON DELETE RESTRICT,
    CONSTRAINT discount_redemptions_code_fkey FOREIGN KEY (merchant_id, discount_id, discount_code_id) REFERENCES billing.discount_codes (merchant_id, discount_id, id) ON DELETE RESTRICT,
    CONSTRAINT discount_redemptions_customer_fkey FOREIGN KEY (merchant_id, customer_id) REFERENCES billing.customers (merchant_id, id) ON DELETE RESTRICT,
    CONSTRAINT discount_redemptions_checkout_fkey FOREIGN KEY (merchant_id, customer_id, checkout_session_id) REFERENCES billing.checkout_sessions (merchant_id, customer_id, id) ON DELETE RESTRICT,
    CONSTRAINT discount_redemptions_invoice_fkey FOREIGN KEY (merchant_id, customer_id, invoice_id) REFERENCES billing.invoices (merchant_id, customer_id, id) ON DELETE RESTRICT,
    CONSTRAINT discount_redemptions_subscription_fkey FOREIGN KEY (merchant_id, subscription_id) REFERENCES billing.subscriptions (merchant_id, id) ON DELETE RESTRICT,
    CONSTRAINT discount_redemptions_target_check CHECK (checkout_session_id IS NOT NULL OR invoice_id IS NOT NULL),
    CONSTRAINT discount_redemptions_lifecycle_check CHECK (
        (status = 'reserved' AND redeemed_at IS NULL AND released_at IS NULL AND release_reason IS NULL)
        OR (status = 'redeemed' AND redeemed_at IS NOT NULL AND released_at IS NULL AND release_reason IS NULL AND invoice_id IS NOT NULL)
        OR (status = 'released' AND redeemed_at IS NULL AND released_at IS NOT NULL AND release_reason IS NOT NULL)
    )
);

COMMENT ON TABLE billing.discount_redemptions IS 'Atomic discount redemption reservations and finalized redemptions; redeemed and released rows are terminal and immutable. Retention: permanent, never pruned.';

CREATE UNIQUE INDEX discount_redemptions_active_checkout_key ON billing.discount_redemptions (merchant_id, checkout_session_id)
    WHERE checkout_session_id IS NOT NULL AND status IN ('reserved', 'redeemed');
CREATE UNIQUE INDEX discount_redemptions_active_invoice_key ON billing.discount_redemptions (merchant_id, invoice_id)
    WHERE invoice_id IS NOT NULL AND status IN ('reserved', 'redeemed');
CREATE INDEX discount_redemptions_discount_live_idx ON billing.discount_redemptions (merchant_id, discount_id)
    WHERE status IN ('reserved', 'redeemed');
CREATE INDEX discount_redemptions_discount_customer_live_idx ON billing.discount_redemptions (merchant_id, discount_id, customer_id)
    WHERE status IN ('reserved', 'redeemed');
CREATE INDEX discount_redemptions_code_live_idx ON billing.discount_redemptions (merchant_id, discount_code_id)
    WHERE discount_code_id IS NOT NULL AND status IN ('reserved', 'redeemed');
CREATE INDEX discount_redemptions_code_customer_live_idx ON billing.discount_redemptions (merchant_id, discount_code_id, customer_id)
    WHERE discount_code_id IS NOT NULL AND status IN ('reserved', 'redeemed');

CREATE FUNCTION billing.guard_discount_redemption() RETURNS trigger
LANGUAGE plpgsql SET search_path TO 'pg_catalog', 'billing', 'pg_temp' AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'discount redemptions cannot be deleted' USING ERRCODE = '23514';
    END IF;
    IF OLD.status IN ('redeemed', 'released') THEN
        RAISE EXCEPTION 'discount redemption in terminal status % cannot be modified', OLD.status USING ERRCODE = '23514';
    END IF;
    IF NEW.merchant_id IS DISTINCT FROM OLD.merchant_id
       OR NEW.id IS DISTINCT FROM OLD.id
       OR NEW.discount_id IS DISTINCT FROM OLD.discount_id
       OR NEW.discount_code_id IS DISTINCT FROM OLD.discount_code_id
       OR NEW.customer_id IS DISTINCT FROM OLD.customer_id
       OR NEW.checkout_session_id IS DISTINCT FROM OLD.checkout_session_id
       OR NEW.currency IS DISTINCT FROM OLD.currency
       OR NEW.discount_amount IS DISTINCT FROM OLD.discount_amount
       OR NEW.reserved_at IS DISTINCT FROM OLD.reserved_at THEN
        RAISE EXCEPTION 'immutable fields of discount redemption cannot be rewritten' USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER guard_discount_redemption BEFORE DELETE OR UPDATE ON billing.discount_redemptions
    FOR EACH ROW EXECUTE FUNCTION billing.guard_discount_redemption();
CREATE TRIGGER immutable_discount_redemptions_truncate BEFORE TRUNCATE ON billing.discount_redemptions
    FOR EACH STATEMENT EXECUTE FUNCTION billing.reject_immutable_billing_fact();

CREATE TABLE billing.subscription_discounts (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    id uuid NOT NULL DEFAULT uuidv7(),
    subscription_id uuid NOT NULL,
    discount_id uuid NOT NULL,
    discount_code_id uuid,
    name text NOT NULL CHECK (btrim(name) <> '' AND octet_length(name) BETWEEN 1 AND 200),
    kind text NOT NULL CHECK (kind IN ('percent', 'fixed')),
    percent_bps integer CHECK (percent_bps BETWEEN 1 AND 10000),
    amount bigint CHECK (amount > 0),
    currency text CHECK (currency ~ '^[A-Z0-9]{3,12}$'),
    duration text NOT NULL CHECK (duration IN ('repeating', 'forever')),
    duration_cycles integer CHECK (duration_cycles BETWEEN 1 AND 1200),
    cycles_applied integer NOT NULL DEFAULT 1 CHECK (cycles_applied >= 1),
    status text NOT NULL DEFAULT 'active' CHECK (status IN ('active', 'exhausted', 'removed')),
    applied_at timestamptz NOT NULL DEFAULT now(),
    exhausted_at timestamptz,
    removed_at timestamptz,
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (merchant_id, id),
    CONSTRAINT subscription_discounts_subscription_fkey FOREIGN KEY (merchant_id, subscription_id) REFERENCES billing.subscriptions (merchant_id, id) ON DELETE CASCADE,
    CONSTRAINT subscription_discounts_discount_fkey FOREIGN KEY (merchant_id, discount_id) REFERENCES billing.discounts (merchant_id, id) ON DELETE RESTRICT,
    CONSTRAINT subscription_discounts_code_fkey FOREIGN KEY (merchant_id, discount_id, discount_code_id) REFERENCES billing.discount_codes (merchant_id, discount_id, id) ON DELETE RESTRICT,
    CONSTRAINT subscription_discounts_kind_terms_check CHECK (
        (kind = 'percent' AND percent_bps IS NOT NULL AND amount IS NULL AND currency IS NULL)
        OR (kind = 'fixed' AND percent_bps IS NULL AND amount IS NOT NULL AND currency IS NOT NULL)
    ),
    CONSTRAINT subscription_discounts_repeating_cycles_check CHECK ((duration = 'repeating') = (duration_cycles IS NOT NULL)),
    CONSTRAINT subscription_discounts_cycles_check CHECK (duration_cycles IS NULL OR cycles_applied <= duration_cycles),
    CONSTRAINT subscription_discounts_lifecycle_check CHECK (
        (status = 'active' AND exhausted_at IS NULL AND removed_at IS NULL AND (duration_cycles IS NULL OR cycles_applied < duration_cycles))
        OR (status = 'exhausted' AND exhausted_at IS NOT NULL AND removed_at IS NULL AND duration_cycles IS NOT NULL AND cycles_applied = duration_cycles)
        OR (status = 'removed' AND removed_at IS NOT NULL AND exhausted_at IS NULL)
    )
);

COMMENT ON TABLE billing.subscription_discounts IS 'Frozen recurring discount terms (repeating or forever) attached to engine-owned subscriptions, counting applied billing cycles.';

CREATE UNIQUE INDEX subscription_discounts_active_sub_key ON billing.subscription_discounts (merchant_id, subscription_id)
    WHERE status = 'active';
CREATE INDEX subscription_discounts_subscription_idx ON billing.subscription_discounts (merchant_id, subscription_id, applied_at DESC, id DESC);

-- Checkout session and line breakdown columns.
ALTER TABLE billing.checkout_sessions
    ADD COLUMN subtotal bigint CHECK (subtotal >= 0),
    ADD COLUMN discount_amount bigint CHECK (discount_amount >= 0),
    ADD COLUMN discount_id uuid,
    ADD COLUMN discount_code_id uuid,
    ADD COLUMN draft_discount_code text CHECK (draft_discount_code IS NULL OR (octet_length(draft_discount_code) BETWEEN 1 AND 64 AND draft_discount_code ~ '^[A-Za-z0-9_-]+$'));

UPDATE billing.checkout_sessions
SET subtotal = total, discount_amount = 0
WHERE status <> 'draft';

ALTER TABLE billing.checkout_sessions
    ADD CONSTRAINT checkout_sessions_discount_fkey FOREIGN KEY (merchant_id, discount_id) REFERENCES billing.discounts (merchant_id, id) ON DELETE RESTRICT,
    ADD CONSTRAINT checkout_sessions_discount_code_fkey FOREIGN KEY (merchant_id, discount_id, discount_code_id) REFERENCES billing.discount_codes (merchant_id, discount_id, id) ON DELETE RESTRICT,
    DROP CONSTRAINT checkout_sessions_draft_check,
    ADD CONSTRAINT checkout_sessions_draft_check CHECK (
        (status = 'draft') = (draft_lines IS NOT NULL)
        AND (status = 'draft') = (currency IS NULL)
        AND (status = 'draft') = (subtotal IS NULL)
        AND (status = 'draft') = (discount_amount IS NULL)
        AND (status = 'draft') = (total IS NULL)
        AND (status = 'draft' OR (total = subtotal - discount_amount AND draft_discount_code IS NULL))
        AND (status <> 'draft' OR (origin = 'customer' AND idempotency_key IS NULL AND lines_digest IS NULL
            AND operation_id IS NULL AND payment_id IS NULL AND pay_url_secret_hash IS NULL AND purchase_number IS NULL
            AND discount_id IS NULL AND discount_code_id IS NULL))
    ),
    ADD CONSTRAINT checkout_sessions_discount_check CHECK (
        (discount_amount IS NULL OR discount_amount = 0 OR discount_id IS NOT NULL)
        AND (discount_code_id IS NULL OR discount_id IS NOT NULL)
    );

ALTER TABLE billing.checkout_session_lines
    ADD COLUMN discount_amount bigint NOT NULL DEFAULT 0 CHECK (discount_amount >= 0 AND discount_amount <= amount);

-- Invoice and invoice line breakdown columns.
ALTER TABLE billing.invoices
    ADD COLUMN subtotal bigint,
    ADD COLUMN discount_amount bigint NOT NULL DEFAULT 0 CHECK (discount_amount >= 0),
    ADD COLUMN discount_id uuid,
    ADD COLUMN discount_code_id uuid,
    ADD COLUMN discount_snapshot jsonb CHECK (discount_snapshot IS NULL OR jsonb_typeof(discount_snapshot) = 'object');

UPDATE billing.invoices
SET subtotal = total;

ALTER TABLE billing.invoices
    ALTER COLUMN subtotal SET NOT NULL,
    ADD CONSTRAINT invoices_discount_fkey FOREIGN KEY (merchant_id, discount_id) REFERENCES billing.discounts (merchant_id, id) ON DELETE RESTRICT,
    ADD CONSTRAINT invoices_discount_code_fkey FOREIGN KEY (merchant_id, discount_id, discount_code_id) REFERENCES billing.discount_codes (merchant_id, discount_id, id) ON DELETE RESTRICT,
    ADD CONSTRAINT invoices_breakdown_check CHECK ((subtotal >= 0 OR origin = 'usage') AND total = subtotal - discount_amount),
    ADD CONSTRAINT invoices_discount_check CHECK (
        (discount_amount = 0 OR discount_id IS NOT NULL)
        AND (discount_code_id IS NULL OR discount_id IS NOT NULL)
        AND (discount_snapshot IS NULL OR discount_id IS NOT NULL)
    );

ALTER TABLE billing.invoice_lines
    ADD COLUMN discount_amount bigint NOT NULL DEFAULT 0 CHECK (discount_amount >= 0 AND discount_amount <= GREATEST(amount, 0));

ALTER TABLE billing.merchant_config_changes DROP CONSTRAINT merchant_config_changes_object_type_check;
ALTER TABLE billing.merchant_config_changes ADD CONSTRAINT merchant_config_changes_object_type_check
    CHECK (object_type IN ('product', 'price', 'meter', 'allowance', 'grant', 'merchant', 'messages', 'psp', 'custodian', 'controls', 'customer', 'webhook_endpoint', 'discount', 'discount_code'));
