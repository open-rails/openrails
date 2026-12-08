-- Extend discount kinds with free_shipping and add customer-attached discounts
-- for automatic application on a customer's next eligible checkout.

ALTER TABLE billing.discounts
    DROP CONSTRAINT discounts_kind_check,
    DROP CONSTRAINT discounts_kind_terms_check,
    ADD CONSTRAINT discounts_kind_check CHECK (kind IN ('percent', 'fixed', 'free_shipping')),
    ADD CONSTRAINT discounts_kind_terms_check CHECK (
        (kind = 'percent' AND percent_bps IS NOT NULL AND amount IS NULL AND currency IS NULL)
        OR (kind = 'fixed' AND percent_bps IS NULL AND amount IS NOT NULL AND currency IS NOT NULL)
        OR (kind = 'free_shipping' AND percent_bps IS NULL AND amount IS NULL AND currency IS NULL)
    );

COMMENT ON TABLE billing.discounts IS 'Reusable merchant discount definitions (percent in basis points, fixed amount in one currency, or free shipping) with immutable financial terms. Retention: permanent, never pruned.';
COMMENT ON COLUMN billing.discounts.percent_bps IS 'Percentage off in basis points (1..10000, where 10000 is 100%); NULL on fixed and free_shipping discounts.';
COMMENT ON COLUMN billing.discounts.amount IS 'Fixed discount amount in native currency units; NULL on percent and free_shipping discounts.';

ALTER TABLE billing.subscription_discounts
    DROP CONSTRAINT subscription_discounts_kind_check,
    DROP CONSTRAINT subscription_discounts_kind_terms_check,
    ADD CONSTRAINT subscription_discounts_kind_check CHECK (kind IN ('percent', 'fixed', 'free_shipping')),
    ADD CONSTRAINT subscription_discounts_kind_terms_check CHECK (
        (kind = 'percent' AND percent_bps IS NOT NULL AND amount IS NULL AND currency IS NULL)
        OR (kind = 'fixed' AND percent_bps IS NULL AND amount IS NOT NULL AND currency IS NOT NULL)
        OR (kind = 'free_shipping' AND percent_bps IS NULL AND amount IS NULL AND currency IS NULL)
    );

CREATE TABLE billing.customer_discounts (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    id uuid NOT NULL DEFAULT uuidv7(),
    customer_id uuid NOT NULL,
    discount_id uuid NOT NULL,
    discount_code_id uuid,
    status text NOT NULL DEFAULT 'active' CHECK (status IN ('active', 'redeemed', 'expired', 'revoked')),
    source text NOT NULL DEFAULT 'staff' CHECK (source IN ('staff', 'claim_link')),
    claimed_via text CHECK (claimed_via IS NULL OR (btrim(claimed_via) <> '' AND octet_length(claimed_via) <= 64)),
    expires_at timestamptz,
    checkout_session_id uuid,
    invoice_id uuid,
    redeemed_at timestamptz,
    revoked_at timestamptz,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (merchant_id, id),
    CONSTRAINT customer_discounts_customer_fkey FOREIGN KEY (merchant_id, customer_id) REFERENCES billing.customers (merchant_id, id) ON DELETE RESTRICT,
    CONSTRAINT customer_discounts_discount_fkey FOREIGN KEY (merchant_id, discount_id) REFERENCES billing.discounts (merchant_id, id) ON DELETE RESTRICT,
    CONSTRAINT customer_discounts_code_fkey FOREIGN KEY (merchant_id, discount_id, discount_code_id) REFERENCES billing.discount_codes (merchant_id, discount_id, id) ON DELETE RESTRICT,
    CONSTRAINT customer_discounts_checkout_fkey FOREIGN KEY (merchant_id, customer_id, checkout_session_id) REFERENCES billing.checkout_sessions (merchant_id, customer_id, id) ON DELETE SET NULL (checkout_session_id),
    CONSTRAINT customer_discounts_invoice_fkey FOREIGN KEY (merchant_id, customer_id, invoice_id) REFERENCES billing.invoices (merchant_id, customer_id, id) ON DELETE RESTRICT,
    CONSTRAINT customer_discounts_source_claimed_via_check CHECK (
        (source = 'staff' AND claimed_via IS NULL)
        OR (source = 'claim_link' AND claimed_via IS NOT NULL)
    ),
    CONSTRAINT customer_discounts_lifecycle_check CHECK (
        (status = 'active' AND redeemed_at IS NULL AND revoked_at IS NULL AND invoice_id IS NULL)
        OR (status = 'redeemed' AND redeemed_at IS NOT NULL AND revoked_at IS NULL AND invoice_id IS NOT NULL)
        OR (status = 'expired' AND redeemed_at IS NULL AND revoked_at IS NULL AND checkout_session_id IS NULL AND invoice_id IS NULL)
        OR (status = 'revoked' AND revoked_at IS NOT NULL AND redeemed_at IS NULL AND checkout_session_id IS NULL AND invoice_id IS NULL)
    )
);
COMMENT ON TABLE billing.customer_discounts IS 'Discounts attached directly to a customer (by staff or via a claim-on-click campaign link) for automatic application on their next eligible checkout.';

CREATE UNIQUE INDEX customer_discounts_active_unique_idx ON billing.customer_discounts (merchant_id, customer_id, discount_id)
    WHERE status = 'active';
CREATE UNIQUE INDEX customer_discounts_checkout_session_key ON billing.customer_discounts (merchant_id, checkout_session_id)
    WHERE checkout_session_id IS NOT NULL;
CREATE INDEX customer_discounts_customer_active_idx ON billing.customer_discounts (merchant_id, customer_id, created_at ASC, id ASC)
    WHERE status = 'active';
CREATE INDEX customer_discounts_customer_created_idx ON billing.customer_discounts (merchant_id, customer_id, created_at DESC, id DESC);
CREATE INDEX customer_discounts_discount_active_idx ON billing.customer_discounts (merchant_id, discount_id, customer_id)
    WHERE status = 'active';
