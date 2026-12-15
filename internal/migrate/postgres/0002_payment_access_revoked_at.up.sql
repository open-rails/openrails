ALTER TABLE billing.payments ADD COLUMN access_revoked_at timestamptz;

CREATE INDEX payments_access_revoked_at_idx ON billing.payments (merchant_id, customer_id, access_revoked_at)
    WHERE access_revoked_at IS NOT NULL;
