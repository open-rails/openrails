-- Fold direct card_charge collections out of billing.payment_collections into
-- billing.actions so billing.payment_collections holds interactive customer
-- collections only (stripe_checkout, ccbill_flexform, solana_pay).

-- 1. Extend billing.actions with direct-collection binding columns and FK.
ALTER TABLE billing.actions
    ADD COLUMN checkout_session_id uuid,
    ADD COLUMN collection_bound_at timestamptz,
    ADD CONSTRAINT actions_checkout_session_id_fkey
        FOREIGN KEY (merchant_id, checkout_session_id)
        REFERENCES billing.checkout_sessions (merchant_id, id) ON DELETE SET NULL (checkout_session_id),
    ADD CONSTRAINT actions_collection_bound_check
        CHECK (collection_bound_at IS NULL OR num_nonnulls(invoice_id, checkout_session_id) = 1);

COMMENT ON COLUMN billing.actions.invoice_id IS 'Optional invoice context reference for the action, or the invoice this action collects when collection_bound_at is set.';
COMMENT ON COLUMN billing.actions.checkout_session_id IS 'Checkout session this action collects when collection_bound_at is set.';
COMMENT ON COLUMN billing.actions.collection_bound_at IS 'When this action became its invoice''s or checkout session''s live direct collection, on the application''s clock; NULL for non-collection actions or staged charges not yet bound.';

-- 2. Split payable pointers into explicitly typed FKs on invoices and
-- checkout_sessions (keep DEFERRABLE INITIALLY DEFERRED for merchantarchive).
ALTER TABLE billing.invoices
    ADD COLUMN collection_action_id uuid,
    ADD CONSTRAINT invoices_collection_action_id_fkey
        FOREIGN KEY (merchant_id, collection_action_id)
        REFERENCES billing.actions (merchant_id, id) ON DELETE SET NULL (collection_action_id) DEFERRABLE INITIALLY DEFERRED,
    ADD CONSTRAINT invoices_collection_check
        CHECK (num_nonnulls(collection_id, collection_action_id) <= 1);

COMMENT ON COLUMN billing.invoices.collection_id IS 'The interactive payment collection last started for the invoice.';
COMMENT ON COLUMN billing.invoices.collection_action_id IS 'The direct charge action last started for the invoice.';

DROP INDEX billing.invoices_id_idx;
CREATE INDEX invoices_id_idx
    ON billing.invoices (id)
    WHERE embedded IS TRUE
       OR pay_url_secret_hash IS NOT NULL
       OR collection_id IS NOT NULL
       OR collection_action_id IS NOT NULL
       OR status = 'open';
CREATE INDEX invoices_collection_action_id_idx
    ON billing.invoices (merchant_id, collection_action_id)
    WHERE collection_action_id IS NOT NULL;

ALTER TABLE billing.checkout_sessions
    ADD COLUMN collection_action_id uuid,
    ADD CONSTRAINT checkout_sessions_collection_action_id_fkey
        FOREIGN KEY (merchant_id, collection_action_id)
        REFERENCES billing.actions (merchant_id, id) ON DELETE SET NULL (collection_action_id) DEFERRABLE INITIALLY DEFERRED,
    ADD CONSTRAINT checkout_sessions_collection_check
        CHECK (num_nonnulls(collection_id, collection_action_id) <= 1),
    DROP CONSTRAINT checkout_sessions_customer_id_check,
    ADD CONSTRAINT checkout_sessions_customer_id_check CHECK (
        customer_id IS NOT NULL
        OR (
            origin = 'merchant'
            AND status IN ('open', 'expired')
            AND payment_status = 'requires_payment_method'
            AND collection_id IS NULL
            AND collection_action_id IS NULL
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
            AND collection_id IS NULL AND collection_action_id IS NULL AND payment_id IS NULL AND pay_url_secret_hash IS NULL AND purchase_number IS NULL
            AND discount_id IS NULL AND discount_code_id IS NULL AND tax_calculation_id IS NULL AND customer_tax_id IS NULL
            AND tax_provider_key IS NULL AND tax_behavior IS NULL AND tax_valuation IS NULL
            AND shipping_amount = 0 AND shipping_provider = 'none'))
    );

COMMENT ON COLUMN billing.checkout_sessions.collection_id IS 'The interactive payment collection last started for the checkout session.';
COMMENT ON COLUMN billing.checkout_sessions.collection_action_id IS 'The direct charge action last started for the checkout session.';

DROP INDEX billing.checkout_sessions_expired_idx;
CREATE INDEX checkout_sessions_expired_idx
    ON billing.checkout_sessions (merchant_id, expired_at)
    WHERE status = 'expired'
      AND payment_id IS NULL
      AND collection_id IS NULL
      AND collection_action_id IS NULL;
CREATE INDEX checkout_sessions_collection_action_id_idx
    ON billing.checkout_sessions (merchant_id, collection_action_id)
    WHERE collection_action_id IS NOT NULL;

-- 3. Migrate existing direct card_charge rows from payment_collections into actions.
UPDATE billing.actions a
SET customer_id = COALESCE(a.customer_id, pc.customer_id),
    invoice_id = COALESCE(a.invoice_id, pc.invoice_id),
    checkout_session_id = COALESCE(a.checkout_session_id, pc.checkout_session_id),
    amount = COALESCE(a.amount, pc.amount),
    currency = COALESCE(a.currency, pc.currency),
    collection_bound_at = COALESCE(a.collection_bound_at, pc.bound_at),
    payment_id = COALESCE(a.payment_id, pc.payment_id)
FROM billing.payment_collections pc
WHERE pc.merchant_id = a.merchant_id
  AND pc.action_id = a.id
  AND pc.collection_type = 'card_charge';

UPDATE billing.invoices i
SET collection_action_id = pc.action_id,
    collection_id = NULL
FROM billing.payment_collections pc
WHERE pc.merchant_id = i.merchant_id
  AND pc.id = i.collection_id
  AND pc.collection_type = 'card_charge';

UPDATE billing.checkout_sessions cs
SET collection_action_id = pc.action_id,
    collection_id = NULL
FROM billing.payment_collections pc
WHERE pc.merchant_id = cs.merchant_id
  AND pc.id = cs.collection_id
  AND pc.collection_type = 'card_charge';

DELETE FROM billing.payment_collections
WHERE collection_type = 'card_charge';

-- 4. Partial unique live-lock and lookup indexes on billing.actions.
CREATE UNIQUE INDEX actions_invoice_collection_live_key
    ON billing.actions (merchant_id, invoice_id)
    WHERE invoice_id IS NOT NULL
      AND collection_bound_at IS NOT NULL
      AND status IN ('pending', 'in_flight', 'unknown_needs_verify', 'failed_retryable');

CREATE UNIQUE INDEX actions_checkout_session_collection_live_key
    ON billing.actions (merchant_id, checkout_session_id)
    WHERE checkout_session_id IS NOT NULL
      AND collection_bound_at IS NOT NULL
      AND status IN ('pending', 'in_flight', 'unknown_needs_verify', 'failed_retryable');

CREATE INDEX actions_checkout_session_id_idx
    ON billing.actions (merchant_id, checkout_session_id)
    WHERE checkout_session_id IS NOT NULL;

CREATE INDEX actions_customer_collection_live_idx
    ON billing.actions (merchant_id, customer_id, collection_bound_at)
    WHERE collection_bound_at IS NOT NULL
      AND status IN ('pending', 'in_flight', 'unknown_needs_verify', 'failed_retryable');

-- 5. Slim down billing.payment_collections to interactive collections only.
DROP INDEX billing.payment_collections_action_id_idx;
DROP INDEX billing.payment_collections_closed_card_charge_idx;
DROP INDEX billing.payment_collections_invoice_live_key;
DROP INDEX billing.payment_collections_checkout_session_live_key;
DROP INDEX billing.payment_collections_customer_unsettled_idx;

ALTER TABLE billing.payment_collections
    DROP CONSTRAINT payment_collections_action_id_fkey,
    DROP CONSTRAINT payment_collections_card_charge_check,
    DROP CONSTRAINT payment_collections_collection_type_check,
    DROP CONSTRAINT payment_collections_status_check,
    DROP COLUMN action_id,
    ADD CONSTRAINT payment_collections_collection_type_check
        CHECK (collection_type IN ('stripe_checkout', 'ccbill_flexform', 'solana_pay')),
    ADD CONSTRAINT payment_collections_status_check
        CHECK (status IN ('requires_action', 'succeeded', 'failed_terminal', 'expired'));

CREATE UNIQUE INDEX payment_collections_invoice_live_key
    ON billing.payment_collections (merchant_id, invoice_id)
    WHERE invoice_id IS NOT NULL AND status = 'requires_action';

CREATE UNIQUE INDEX payment_collections_checkout_session_live_key
    ON billing.payment_collections (merchant_id, checkout_session_id)
    WHERE checkout_session_id IS NOT NULL AND status = 'requires_action';

CREATE INDEX payment_collections_customer_unsettled_idx
    ON billing.payment_collections (merchant_id, customer_id, bound_at)
    WHERE status = 'requires_action';

COMMENT ON TABLE billing.payment_collections IS 'Interactive customer payment collections (Stripe Checkout, CCBill FlexForm, Solana Pay) paying one invoice or checkout session; each invoice or checkout session has at most one live collection. Retention: a Stripe Checkout page or Solana Pay collection that expired with nothing paid is deleted 90 days after expires_at (a CCBill FlexForm link never expires, so its collection stays); all other collections are permanent.';
COMMENT ON COLUMN billing.payment_collections.collection_type IS 'Hosted page or wallet kind: stripe_checkout, ccbill_flexform, or solana_pay.';
