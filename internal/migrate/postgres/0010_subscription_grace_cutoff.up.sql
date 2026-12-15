ALTER TABLE billing.subscriptions ADD COLUMN grace_cutoff_at timestamptz;
COMMENT ON COLUMN billing.subscriptions.grace_cutoff_at IS 'Ends derived access from the current terms or grace when verified renewal evidence does not support it. Independent and paid historical windows are evaluated separately.';
