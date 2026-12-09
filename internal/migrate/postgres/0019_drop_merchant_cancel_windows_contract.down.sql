-- Revert 0019_drop_merchant_cancel_windows_contract.up.sql.

CREATE TABLE billing.merchant_cancel_windows (
    merchant_id uuid PRIMARY KEY REFERENCES billing.merchants (id) ON DELETE CASCADE,
    cancel_window_started_at timestamptz NOT NULL DEFAULT '-infinity',
    cancels_in_window bigint NOT NULL DEFAULT 0 CHECK (cancels_in_window >= 0)
);

COMMENT ON TABLE billing.merchant_cancel_windows IS 'Per-merchant convergence cancellation rate window, decoupled from billing.merchants so cancellation admission locks do not contend with merchant config or lifecycle writes.';
COMMENT ON COLUMN billing.merchant_cancel_windows.cancel_window_started_at IS 'When the hour began that the merchant''s convergence cancellations are counted in; -infinity before its first.';
COMMENT ON COLUMN billing.merchant_cancel_windows.cancels_in_window IS 'The cancellations convergence admitted in that hour, by every pass, read batch and replica: one that would take them past the cancellation cap of the merchant''s book applies none.';
