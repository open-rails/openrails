ALTER TABLE billing.payments
    ADD COLUMN chargeback_payment_id uuid,
    ADD CONSTRAINT payments_chargeback_payment_kind_check
        CHECK (chargeback_payment_id IS NULL OR reversal_kind IS NOT DISTINCT FROM 'dispute_reversal'),
    ADD CONSTRAINT payments_customer_id_chargeback_payment_id_fkey
        FOREIGN KEY (merchant_id, customer_id, chargeback_payment_id)
        REFERENCES billing.payments (merchant_id, customer_id, id);

DROP INDEX billing.payments_reverses_payment_id_idx;

CREATE INDEX payments_chargeback_payment_id_idx
    ON billing.payments (merchant_id, chargeback_payment_id)
    WHERE chargeback_payment_id IS NOT NULL;

ALTER TABLE billing.usage_line_postings
    ADD COLUMN adjustment_payment_id uuid,
    ADD COLUMN adjustment_principal bigint,
    ADD CONSTRAINT usage_line_postings_adjustment_principal_check
        CHECK ((adjustment_payment_id IS NULL AND adjustment_principal IS NULL)
            OR (adjustment_payment_id IS NOT NULL AND adjustment_principal IS NOT NULL AND adjustment_principal > 0)),
    ADD CONSTRAINT usage_line_postings_adjustment_payment_fkey
        FOREIGN KEY (merchant_id, adjustment_payment_id) REFERENCES billing.payments (merchant_id, id);

CREATE UNIQUE INDEX usage_line_postings_adjustment_payment_id_idx
    ON billing.usage_line_postings (merchant_id, adjustment_payment_id, line_id)
    WHERE adjustment_payment_id IS NOT NULL;


COMMENT ON COLUMN billing.payments.chargeback_payment_id IS 'The chargeback debit repaid by this issuer credit.';
COMMENT ON COLUMN billing.payments.reversal_kind IS 'Refund, chargeback debit or issuer credit. NULL on an original charge.';
COMMENT ON COLUMN billing.usage_line_postings.adjustment_principal IS 'Reopened debt resolved by the linked payment movement, including cash reimbursed or held.';
