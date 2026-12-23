ALTER TABLE billing.import_records ADD COLUMN erased_at timestamptz;

COMMENT ON COLUMN billing.import_records.erased_at IS 'When customer contact erasure scrubbed this import record; keeps later provider pulls from restoring personal facts or raw data.';
