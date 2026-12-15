CREATE TABLE billing.usage_price_reactivations (
    merchant_id uuid NOT NULL,
    id uuid NOT NULL,
    price_id uuid NOT NULL,
    after_revision bigint NOT NULL CHECK (after_revision >= 0),
    key_edits bigint NOT NULL CHECK (key_edits > 0),
    PRIMARY KEY (merchant_id, id),
    FOREIGN KEY (merchant_id, price_id) REFERENCES billing.prices (merchant_id, id)
);
CREATE INDEX usage_price_reactivations_latest_idx
    ON billing.usage_price_reactivations (merchant_id, price_id, after_revision DESC, key_edits DESC);
COMMENT ON TABLE billing.usage_price_reactivations IS 'Additional rating intervals of immutable metered terms. The first interval is the price row itself. Retention: permanent, never pruned.';

ALTER TABLE billing.usage_totals
    ADD COLUMN activation_id uuid NOT NULL DEFAULT '00000000-0000-0000-0000-000000000000',
    DROP CONSTRAINT usage_totals_pkey,
    ADD PRIMARY KEY (merchant_id, customer_id, currency, period_starts_at, meter_key, cell, price_id, activation_id);
ALTER TABLE billing.usage_totals ALTER COLUMN activation_id DROP DEFAULT;
COMMENT ON COLUMN billing.usage_totals.activation_id IS 'The additional rating interval of price_id, or the zero UUID for the first interval.';
