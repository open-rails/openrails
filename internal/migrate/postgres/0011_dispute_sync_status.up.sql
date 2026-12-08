-- Add orthogonal provider verification tracking (sync_status, sync_checked_at)
-- to billing.disputes so imported, missed-webhook, or read-errored disputes can
-- be flagged dirty and re-pulled from their PSP to restore ground truth.

ALTER TABLE billing.disputes
    ADD COLUMN sync_status text NOT NULL DEFAULT 'verified'
        CHECK (sync_status IN ('verified', 'unverified', 'unconfirmed')),
    ADD COLUMN sync_checked_at timestamptz;

COMMENT ON COLUMN billing.disputes.sync_status IS 'Orthogonal provider verification standing: verified (confirmed against the PSP or received live), unverified (imported or flagged dirty awaiting a PSP read), or unconfirmed (a PSP read failed or returned missing/ambiguous dispute state).';
COMMENT ON COLUMN billing.disputes.sync_checked_at IS 'When the dispute''s sync_status was last checked against its provider; NULL until a verification read runs.';

CREATE INDEX disputes_unverified_idx
    ON billing.disputes (merchant_id, psp_id, id)
    WHERE sync_status <> 'verified';

COMMENT ON INDEX billing.disputes_unverified_idx IS 'Dirty-record lookup for unverified or unconfirmed disputes awaiting PSP verification.';
