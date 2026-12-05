-- A customer's own credit and collection terms, limits and usage
-- suspension: a trust system outside OpenRails sets them, and the
-- merchant's change history records who did and why.

ALTER TABLE billing.customers
    ADD COLUMN usage_suspended_at timestamptz,
    ADD COLUMN usage_suspension_reason text CHECK (usage_suspension_reason <> ''),
    ADD CONSTRAINT customers_usage_suspension_check CHECK ((usage_suspended_at IS NULL) = (usage_suspension_reason IS NULL));
COMMENT ON COLUMN billing.customers.usage_suspended_at IS 'Since when the customer''s usage is refused (usage_suspended); NULL admits it. It refuses usage only.';
COMMENT ON COLUMN billing.customers.usage_suspension_reason IS 'Why the customer''s usage is suspended, as the change named it.';

ALTER TABLE billing.receivables
    ADD COLUMN usage_collection_threshold bigint CHECK (usage_collection_threshold >= 0),
    ADD COLUMN delinquency_grace_days integer CHECK (delinquency_grace_days BETWEEN 0 AND 3650),
    ADD COLUMN delinquency_floor bigint CHECK (delinquency_floor >= 0);
COMMENT ON COLUMN billing.receivables.credit_limit IS 'The customer''s own arrears credit line, 0 allowing no arrears; NULL is the merchant''s usage_billing credit_limit in the currency.';
COMMENT ON COLUMN billing.receivables.usage_collection_threshold IS 'The customer''s own collection threshold: its arrears are invoiced once they reach it; NULL is the merchant''s in the currency.';
COMMENT ON COLUMN billing.receivables.delinquency_grace_days IS 'The customer''s own delinquency grace, in days; NULL is the merchant''s in the currency.';
COMMENT ON COLUMN billing.receivables.delinquency_floor IS 'The customer''s own delinquency floor: the least overdue balance that makes it delinquent; NULL is the merchant''s in the currency.';

-- The grace windows the delinquency pass reads: one probe per merchant.
CREATE INDEX receivables_delinquency_grace_days_idx ON billing.receivables (merchant_id, delinquency_grace_days)
    WHERE delinquency_grace_days IS NOT NULL;

CREATE TABLE billing.customer_limits (
    merchant_id uuid NOT NULL REFERENCES billing.merchants (id) ON DELETE RESTRICT,
    customer_id uuid NOT NULL,
    limit_key text NOT NULL CHECK (limit_key ~ '^[a-z][a-z0-9_-]{0,63}$'),
    amount bigint NOT NULL CHECK (amount >= 0),
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (merchant_id, customer_id, limit_key),
    CONSTRAINT customer_limits_customer_id_fkey FOREIGN KEY (merchant_id, customer_id) REFERENCES billing.customers (merchant_id, id) ON DELETE CASCADE
);
COMMENT ON TABLE billing.customer_limits IS 'A customer''s own amount on one of the merchant''s limits (merchant configuration limits), in native units of the limit''s form: micro-units of its meter''s unit, or its currency''s. A limit the merchant no longer declares holds nothing back.';

-- A limit's lines and a counter-only consumption's log row are named
-- limit:<key>.
ALTER TABLE billing.allowance_log DROP CONSTRAINT allowance_log_allowance_key_check;
ALTER TABLE billing.allowance_log ADD CONSTRAINT allowance_log_allowance_key_check CHECK (allowance_key ~ '^(limit:)?[a-z][a-z0-9_-]{0,63}$');

ALTER TABLE billing.merchant_config_changes DROP CONSTRAINT merchant_config_changes_object_type_check;
ALTER TABLE billing.merchant_config_changes ADD CONSTRAINT merchant_config_changes_object_type_check
    CHECK (object_type IN ('product', 'price', 'meter', 'allowance', 'grant', 'merchant', 'messages', 'psp', 'custodian', 'controls', 'customer'));
