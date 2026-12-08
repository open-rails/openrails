-- Revert 0007_storage_audit_wire_locks_and_imports_contract.up.sql.

-- 3. Drop settled import_records payload scrubbing index and restore table comment.
DROP INDEX billing.import_records_settled_payload_idx;

COMMENT ON TABLE billing.import_records IS 'One row per imported source record (customer, subscription, card, grant...): what it became in OpenRails and its state, kept across import runs.';

-- 2. Restore cancellation window columns on billing.merchants and drop billing.merchant_cancel_windows.
ALTER TABLE billing.merchants
    ADD COLUMN cancel_window_started_at timestamptz,
    ADD COLUMN cancels_in_window integer NOT NULL DEFAULT 0 CHECK (cancels_in_window >= 0);

COMMENT ON COLUMN billing.merchants.cancel_window_started_at IS 'When the hour began that the merchant''s convergence cancellations are counted in; NULL before its first.';
COMMENT ON COLUMN billing.merchants.cancels_in_window IS 'The cancellations convergence admitted in that hour, by every pass, read batch and replica: one that would take them past the cancellation cap of the merchant''s book applies none.';

UPDATE billing.merchants m
SET cancel_window_started_at = CASE WHEN w.cancel_window_started_at = '-infinity'::timestamptz THEN NULL ELSE w.cancel_window_started_at END,
    cancels_in_window = LEAST(w.cancels_in_window, 2147483647)::integer
FROM billing.merchant_cancel_windows w
WHERE m.id = w.merchant_id;

DROP TABLE billing.merchant_cancel_windows;

-- 1. Restore invoice_lines.source ('usage_session' -> 'running_charge').
ALTER TABLE billing.invoice_lines
    DROP CONSTRAINT invoice_lines_usage_check;

UPDATE billing.invoice_lines
SET source = 'running_charge'
WHERE source = 'usage_session';

ALTER TABLE billing.invoice_lines
    ADD CONSTRAINT invoice_lines_usage_check CHECK (
        (metered_quantity IS NOT NULL) = (source LIKE 'metered:%')
        AND (metered_quantity IS NULL OR (price_id IS NOT NULL AND period_starts_at IS NOT NULL))
        AND (cell IS NULL OR metered_quantity IS NOT NULL)
        AND (usage_session_id IS NOT NULL) = (source = 'running_charge' AND period_starts_at IS NOT NULL)
        AND (period_starts_at IS NULL) = (metered_quantity IS NULL AND usage_session_id IS NULL)
        AND (period_starts_at IS NULL) = (period_ends_at IS NULL) AND period_ends_at > period_starts_at
    );

COMMENT ON COLUMN billing.invoice_lines.source IS 'A usage line''s kind: metered:<meter>, running_charge, chargeback or price_drop (a fall''s cash moved to earlier invoices: positive on the draft it leaves, negative on each issued invoice it comes off); NULL on a priced line. Metered and price_drop lines are signed. An earlier build''s units:<unit> lines are units bought on account, and its forgiven lines what a merchant''s unit forgave.';
