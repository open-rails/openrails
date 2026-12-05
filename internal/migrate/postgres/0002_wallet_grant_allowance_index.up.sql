-- A credit allowance's grants are found by their source: the grants it
-- issued a customer in a unit, by window start, and the credit given back
-- to usage, which a later fall reads.
CREATE INDEX wallet_grants_allowance_idx ON billing.wallet_grants (merchant_id, customer_id, currency, effective_at)
    WHERE source = 'allowance';
COMMENT ON INDEX billing.wallet_grants_allowance_idx IS 'The grants credit allowances issued a customer in a unit, by window start.';
CREATE INDEX wallet_grants_usage_reversal_idx ON billing.wallet_grants (merchant_id, customer_id, currency)
    WHERE source = 'usage_reversal';
COMMENT ON INDEX billing.wallet_grants_usage_reversal_idx IS 'The credit given back to a customer''s usage in a unit: a fall reads what earlier falls gave back.';
COMMENT ON COLUMN billing.wallet_grants.source IS 'The label the funding named, part of its once-only key; usage_reversal for usage given back, allowance for a credit allowance''s window.';
