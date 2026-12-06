-- Pre-finalization editable draft merchant invoices, finalized invoice fact
-- immutability, per-merchant gapless document sequences, and immutable GAAP /
-- EU-VAT credit notes with line items and refund / credit / invoice-reduction /
-- out-of-band allocations.

-- ---------------------------------------------------------------------------
-- Pre-finalization draft merchant invoices & finalized invoice immutability
-- ---------------------------------------------------------------------------

-- Fail, and run again at the next start, rather than queue traffic behind a lock.
SET LOCAL lock_timeout = '5s';

-- The ALTER below needs ACCESS EXCLUSIVE: take it first before backfilling so a
-- weaker lock upgraded later cannot deadlock with a concurrent reader/writer.
LOCK TABLE billing.invoices IN ACCESS EXCLUSIVE MODE;

ALTER TABLE billing.invoices
    ADD COLUMN finalized_at timestamptz,
    ADD COLUMN metadata jsonb CHECK (metadata IS NULL OR jsonb_typeof(metadata) = 'object'),
    ADD COLUMN credited_amount bigint NOT NULL DEFAULT 0;

UPDATE billing.invoices
SET finalized_at = created_at
WHERE status <> 'draft';

ALTER TABLE billing.invoices
    DROP CONSTRAINT invoices_usage_check,
    DROP CONSTRAINT invoices_paid_payment_check,
    ADD CONSTRAINT invoices_usage_check CHECK (
        (origin = 'usage') = (amount_paid IS NOT NULL AND tax IS NOT NULL AND billing_contacts IS NOT NULL)
        AND (amount_paid IS NULL OR amount_paid + credited_amount <= total)
        AND (status <> 'paid' OR amount_paid IS NULL OR amount_paid + credited_amount = total)
        AND (status <> 'draft' OR (origin IN ('usage', 'merchant') AND number IS NULL AND finalized_at IS NULL AND next_collection_attempt_at IS NULL AND pay_url_secret_hash IS NULL AND credited_amount = 0))
        AND (status = 'draft' OR finalized_at IS NOT NULL)
    ),
    ADD CONSTRAINT invoices_paid_payment_check CHECK (
        status <> 'paid' OR total = 0 OR payment_id IS NOT NULL OR credited_amount = total OR origin = 'usage' OR collection_owner <> 'engine'
        OR currency NOT IN ('AED', 'AUD', 'BRL', 'CAD', 'CHF', 'CNY', 'CZK', 'DKK', 'EUR', 'GBP', 'HKD', 'ILS', 'INR', 'JPY', 'KRW', 'MXN', 'MYR', 'NOK', 'NZD', 'PHP', 'PLN', 'PYUSD', 'SAR', 'SEK', 'SGD', 'SOL', 'THB', 'TRY', 'USD', 'USD1', 'USDC', 'USDG', 'USDT', 'ZAR')
    ),
    ADD CONSTRAINT invoices_credited_amount_check CHECK (
        credited_amount >= 0
        AND credited_amount <= GREATEST(total, 0)
        AND (amount_paid IS NULL OR amount_paid + credited_amount <= total)
    );

COMMENT ON COLUMN billing.invoices.status IS 'draft (an editable pre-finalization merchant invoice or a usage invoice still taking its period''s usage), open (finalized and awaiting payment or payment in progress), paid (paid and fulfilled, or settled in full by credit notes), void (withdrawn by the merchant, or a renewal its subscription''s end left unowed), uncollectible (a usage invoice the merchant wrote off; collecting it reopens it).';
COMMENT ON COLUMN billing.invoices.finalized_at IS 'When the invoice transitioned out of draft and received its immutable invoice number and financial totals; NULL while draft.';
COMMENT ON COLUMN billing.invoices.metadata IS 'Optional merchant key-value metadata attached to the invoice; editable while draft.';
COMMENT ON COLUMN billing.invoices.credited_amount IS 'Cumulative credit note applied_to_invoice_amount reducing the amount due on an open invoice without mutating its immutable total.';

CREATE FUNCTION billing.guard_finalized_invoice_facts() RETURNS trigger
LANGUAGE plpgsql SET search_path TO 'pg_catalog', 'billing', 'pg_temp' AS $$
BEGIN
    IF OLD.status <> 'draft' THEN
        IF NEW.status = 'draft' THEN
            RAISE EXCEPTION 'finalized invoice cannot revert to draft' USING ERRCODE = '23514';
        END IF;
        IF NEW.number IS DISTINCT FROM OLD.number
           OR NEW.finalized_at IS DISTINCT FROM OLD.finalized_at
           OR NEW.currency IS DISTINCT FROM OLD.currency
           OR NEW.discount_amount IS DISTINCT FROM OLD.discount_amount THEN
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
COMMENT ON FUNCTION billing.guard_finalized_invoice_facts() IS 'Forbids reverting a finalized invoice to draft or mutating its number, finalized_at, currency, subtotal, discount_amount, or total (while preserving usage invoice write-downs).';
REVOKE ALL ON FUNCTION billing.guard_finalized_invoice_facts() FROM PUBLIC;

CREATE TRIGGER guard_finalized_invoice_facts BEFORE UPDATE ON billing.invoices
    FOR EACH ROW EXECUTE FUNCTION billing.guard_finalized_invoice_facts();

-- ---------------------------------------------------------------------------
-- Per-merchant gapless document sequences
-- ---------------------------------------------------------------------------

CREATE TABLE billing.merchant_document_sequences (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    doc_kind text NOT NULL CHECK (doc_kind IN ('credit_note')),
    next_number bigint NOT NULL DEFAULT 1 CHECK (next_number >= 1),
    PRIMARY KEY (merchant_id, doc_kind)
);

COMMENT ON TABLE billing.merchant_document_sequences IS 'Per-merchant gapless document sequences (starting at 1), incremented inside the issuing transaction under row lock so rolled-back transactions leave zero gaps.';
COMMENT ON COLUMN billing.merchant_document_sequences.doc_kind IS 'Document kind numbered by this sequence: credit_note.';
COMMENT ON COLUMN billing.merchant_document_sequences.next_number IS 'Next sequence number to allocate (starts at 1).';

-- ---------------------------------------------------------------------------
-- Immutable credit notes and line items
-- ---------------------------------------------------------------------------

CREATE TABLE billing.credit_notes (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    id uuid NOT NULL DEFAULT uuidv7(),
    invoice_id uuid NOT NULL,
    invoice_number bigint NOT NULL CHECK (invoice_number >= 1),
    customer_id uuid NOT NULL,
    sequence_number bigint NOT NULL CHECK (sequence_number >= 1),
    number text NOT NULL CHECK (number ~ '^CN-[0-9]{6,}$'),
    currency text NOT NULL CHECK (currency ~ '^[A-Z0-9]{3,12}$'),
    subtotal bigint NOT NULL CHECK (subtotal > 0),
    tax_amount bigint NOT NULL DEFAULT 0 CHECK (tax_amount >= 0),
    total bigint NOT NULL,
    refund_amount bigint NOT NULL DEFAULT 0 CHECK (refund_amount >= 0),
    credit_amount bigint NOT NULL DEFAULT 0 CHECK (credit_amount >= 0),
    applied_to_invoice_amount bigint NOT NULL DEFAULT 0 CHECK (applied_to_invoice_amount >= 0),
    out_of_band_amount bigint NOT NULL DEFAULT 0 CHECK (out_of_band_amount >= 0),
    refund_payment_id uuid,
    refund_action_id uuid,
    wallet_grant_id uuid,
    reason text NOT NULL CHECK (reason IN ('duplicate', 'fraudulent', 'order_change', 'product_unsatisfactory', 'billing_error', 'goodwill', 'other')),
    memo text CHECK (memo IS NULL OR (btrim(memo) <> '' AND octet_length(memo) <= 2000)),
    idempotency_key text NOT NULL CHECK (octet_length(idempotency_key) BETWEEN 1 AND 512),
    request_digest bytea NOT NULL CHECK (octet_length(request_digest) = 32),
    issued_at timestamptz NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (merchant_id, id),
    CONSTRAINT credit_notes_sequence_key UNIQUE (merchant_id, sequence_number),
    CONSTRAINT credit_notes_number_key UNIQUE (merchant_id, number),
    CONSTRAINT credit_notes_idempotency_key UNIQUE (merchant_id, idempotency_key),
    CONSTRAINT credit_notes_customer_fkey FOREIGN KEY (merchant_id, customer_id) REFERENCES billing.customers (merchant_id, id) ON DELETE RESTRICT,
    CONSTRAINT credit_notes_invoice_fkey FOREIGN KEY (merchant_id, customer_id, invoice_id) REFERENCES billing.invoices (merchant_id, customer_id, id) ON DELETE RESTRICT,
    CONSTRAINT credit_notes_refund_payment_fkey FOREIGN KEY (merchant_id, refund_payment_id) REFERENCES billing.payments (merchant_id, id) ON DELETE RESTRICT,
    CONSTRAINT credit_notes_refund_action_fkey FOREIGN KEY (merchant_id, refund_action_id) REFERENCES billing.actions (merchant_id, id) ON DELETE RESTRICT,
    CONSTRAINT credit_notes_wallet_grant_fkey FOREIGN KEY (merchant_id, customer_id, currency, wallet_grant_id) REFERENCES billing.wallet_grants (merchant_id, customer_id, currency, id) ON DELETE RESTRICT,
    CONSTRAINT credit_notes_total_check CHECK (total > 0 AND total = subtotal + tax_amount),
    CONSTRAINT credit_notes_allocation_check CHECK (refund_amount + credit_amount + applied_to_invoice_amount + out_of_band_amount = total),
    CONSTRAINT credit_notes_wallet_grant_check CHECK ((credit_amount > 0) = (wallet_grant_id IS NOT NULL)),
    CONSTRAINT credit_notes_refund_link_check CHECK (
        (refund_amount = 0 AND refund_payment_id IS NULL AND refund_action_id IS NULL)
        OR (refund_amount > 0 AND (refund_payment_id IS NOT NULL OR refund_action_id IS NOT NULL))
    )
);

COMMENT ON TABLE billing.credit_notes IS 'Immutable GAAP / EU-VAT credit notes adjusting finalized invoices with gapless per-merchant CN-000001 numbering and cash refund, wallet credit balance, open-invoice reduction, or out-of-band allocations. Retention: permanent, never pruned.';
COMMENT ON COLUMN billing.credit_notes.invoice_number IS 'Snapshot of the credited invoice''s immutable sequential number at issuance.';
COMMENT ON COLUMN billing.credit_notes.sequence_number IS 'Per-merchant gapless sequence number allocated inside the issuing transaction.';
COMMENT ON COLUMN billing.credit_notes.number IS 'Human-readable credit note document number formatted as CN-000001.';
COMMENT ON COLUMN billing.credit_notes.refund_amount IS 'Portion of total returned to the customer via a durable payment refund.';
COMMENT ON COLUMN billing.credit_notes.credit_amount IS 'Portion of total credited to the customer''s wallet balance via wallet_grant_id.';
COMMENT ON COLUMN billing.credit_notes.applied_to_invoice_amount IS 'Portion of total applied directly to reduce the remaining amount due on an open invoice.';
COMMENT ON COLUMN billing.credit_notes.out_of_band_amount IS 'Portion of total settled outside OpenRails (bank wire, check, manual adjustment).';

CREATE INDEX credit_notes_invoice_idx ON billing.credit_notes (merchant_id, invoice_id, issued_at DESC, id DESC);
CREATE INDEX credit_notes_customer_idx ON billing.credit_notes (merchant_id, customer_id, issued_at DESC, id DESC);
CREATE INDEX credit_notes_created_idx ON billing.credit_notes (merchant_id, created_at DESC, id DESC);
CREATE INDEX credit_notes_refund_payment_idx ON billing.credit_notes (merchant_id, refund_payment_id) WHERE refund_payment_id IS NOT NULL;
CREATE INDEX credit_notes_refund_action_idx ON billing.credit_notes (merchant_id, refund_action_id) WHERE refund_action_id IS NOT NULL;
CREATE INDEX credit_notes_wallet_grant_idx ON billing.credit_notes (merchant_id, wallet_grant_id) WHERE wallet_grant_id IS NOT NULL;

CREATE TRIGGER immutable_credit_notes BEFORE DELETE OR UPDATE ON billing.credit_notes
    FOR EACH ROW EXECUTE FUNCTION billing.reject_immutable_billing_fact();
CREATE TRIGGER immutable_credit_notes_truncate BEFORE TRUNCATE ON billing.credit_notes
    FOR EACH STATEMENT EXECUTE FUNCTION billing.reject_immutable_billing_fact();

CREATE TABLE billing.credit_note_lines (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    id uuid NOT NULL DEFAULT uuidv7(),
    credit_note_id uuid NOT NULL,
    "position" integer NOT NULL CHECK ("position" >= 0),
    type text NOT NULL,
    invoice_line_id uuid,
    description text NOT NULL CHECK (btrim(description) <> '' AND octet_length(description) <= 500),
    quantity integer CHECK (quantity IS NULL OR quantity > 0),
    unit_amount bigint NOT NULL CHECK (unit_amount > 0),
    amount bigint NOT NULL,
    tax_amount bigint NOT NULL DEFAULT 0 CHECK (tax_amount >= 0),
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (merchant_id, id),
    CONSTRAINT credit_note_lines_credit_note_position_key UNIQUE (merchant_id, credit_note_id, "position"),
    CONSTRAINT credit_note_lines_credit_note_fkey FOREIGN KEY (merchant_id, credit_note_id) REFERENCES billing.credit_notes (merchant_id, id) ON DELETE RESTRICT,
    CONSTRAINT credit_note_lines_invoice_line_fkey FOREIGN KEY (merchant_id, invoice_line_id) REFERENCES billing.invoice_lines (merchant_id, id) ON DELETE RESTRICT,
    CONSTRAINT credit_note_lines_type_check CHECK (
        (type = 'invoice_line_item' AND invoice_line_id IS NOT NULL)
        OR (type = 'custom_line_item' AND invoice_line_id IS NULL)
    ),
    CONSTRAINT credit_note_lines_amount_check CHECK (
        amount > 0
        AND (
            (quantity IS NULL AND amount = unit_amount)
            OR (quantity IS NOT NULL AND amount = unit_amount * quantity)
        )
    )
);

COMMENT ON TABLE billing.credit_note_lines IS 'Immutable line items of a credit note, referencing either a specific invoice_lines row or a custom line item. Retention: permanent, never pruned.';

CREATE INDEX credit_note_lines_credit_note_idx ON billing.credit_note_lines (merchant_id, credit_note_id, "position");
CREATE INDEX credit_note_lines_invoice_line_idx ON billing.credit_note_lines (merchant_id, invoice_line_id) WHERE invoice_line_id IS NOT NULL;

CREATE TRIGGER immutable_credit_note_lines BEFORE DELETE OR UPDATE ON billing.credit_note_lines
    FOR EACH ROW EXECUTE FUNCTION billing.reject_immutable_billing_fact();
CREATE TRIGGER immutable_credit_note_lines_truncate BEFORE TRUNCATE ON billing.credit_note_lines
    FOR EACH STATEMENT EXECUTE FUNCTION billing.reject_immutable_billing_fact();
