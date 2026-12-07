-- Opt-in per-merchant customer account mode for deployment-global network profiles (#1652).
-- Defaults to 'isolated' so every merchant remains strictly merchant-firewalled unless
-- explicitly opted into 'shared' on a deployment where network.enabled is true.

ALTER TABLE billing.merchants
    ADD COLUMN customer_account_mode text NOT NULL DEFAULT 'isolated'
        CHECK (customer_account_mode IN ('isolated', 'shared'));

COMMENT ON COLUMN billing.merchants.customer_account_mode IS 'Per-merchant customer account isolation mode: isolated (default, strictly merchant-firewalled) or shared (opts into deployment-global network profiles when network.enabled is true).';
