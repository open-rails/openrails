-- Revert 0009_provider_record_sync_status.up.sql.

DROP INDEX billing.payment_methods_unverified_idx;

ALTER TABLE billing.payment_methods
    DROP COLUMN sync_checked_at,
    DROP COLUMN sync_status;
