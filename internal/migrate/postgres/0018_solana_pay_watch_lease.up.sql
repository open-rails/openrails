-- Separate a Solana Pay watch's active poller claim lease from its scheduled
-- next_attempt_at so the lease runs strictly on the database clock (now())
-- while next_attempt_at stays on the business clock.

ALTER TABLE billing.payment_collections
    ADD COLUMN lease_expires_at timestamptz;

COMMENT ON COLUMN billing.payment_collections.lease_expires_at IS 'Active Solana Pay poller claim lease on the database clock (now()); NULL when unclaimed.';
