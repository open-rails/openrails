ALTER TABLE billing.customers ADD COLUMN erased_at timestamptz;

COMMENT ON COLUMN billing.customers.erased_at IS 'First contact erasure admission that ran. Permanently suppresses customer notices.';
