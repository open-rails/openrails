-- Revert 0018_solana_pay_watch_lease.up.sql.

ALTER TABLE billing.payment_collections
    DROP COLUMN lease_expires_at;
