ALTER TABLE billing.merchants ADD COLUMN provision_claim bytea;
COMMENT ON COLUMN billing.merchants.provision_claim IS 'Original provisioning claim fingerprint until both books are named.';
