-- Revert 0011_dispute_sync_status.up.sql.

DROP INDEX billing.disputes_unverified_idx;

ALTER TABLE billing.disputes
    DROP COLUMN sync_checked_at,
    DROP COLUMN sync_status;
