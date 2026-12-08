-- Add orthogonal provider verification tracking (sync_status, sync_checked_at)
-- to billing.payment_methods so imported or dirty records can be flagged and
-- automatically re-pulled from their PSP to restore ground truth.

ALTER TABLE billing.payment_methods
    ADD COLUMN sync_status text NOT NULL DEFAULT 'verified'
        CHECK (sync_status IN ('verified', 'unverified', 'unconfirmed')),
    ADD COLUMN sync_checked_at timestamptz;

COMMENT ON COLUMN billing.payment_methods.sync_status IS 'Orthogonal provider verification standing: verified (confirmed against the PSP or created live), unverified (imported stub or flagged dirty awaiting a PSP read), or unconfirmed (a PSP read failed or returned missing/ambiguous vault state).';
COMMENT ON COLUMN billing.payment_methods.sync_checked_at IS 'When the card''s sync_status was last checked against its provider; NULL until a verification read runs.';

CREATE INDEX payment_methods_unverified_idx
    ON billing.payment_methods (merchant_id, psp_id, updated_at, id)
    WHERE sync_status <> 'verified';

COMMENT ON INDEX billing.payment_methods_unverified_idx IS 'O(1) dirty-record lookup for unverified or unconfirmed payment methods awaiting PSP verification.';
