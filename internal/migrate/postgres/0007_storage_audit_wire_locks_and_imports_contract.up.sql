-- Align invoice_lines.source for usage sessions ('running_charge' -> 'usage_session'),
-- decouple convergence cancellation window locks from billing.merchants into
-- billing.merchant_cancel_windows, and add retention indexing/policy for scrubbing
-- raw JSONB payloads on settled non-subscription import_records.

-- 1. Align invoice_lines.source ('running_charge' -> 'usage_session').
ALTER TABLE billing.invoice_lines
    DROP CONSTRAINT invoice_lines_usage_check;

UPDATE billing.invoice_lines
SET source = 'usage_session'
WHERE source = 'running_charge';

ALTER TABLE billing.invoice_lines
    ADD CONSTRAINT invoice_lines_usage_check CHECK (
        (metered_quantity IS NOT NULL) = (source LIKE 'metered:%')
        AND (metered_quantity IS NULL OR (price_id IS NOT NULL AND period_starts_at IS NOT NULL))
        AND (cell IS NULL OR metered_quantity IS NOT NULL)
        AND (usage_session_id IS NOT NULL) = (source = 'usage_session' AND period_starts_at IS NOT NULL)
        AND (period_starts_at IS NULL) = (metered_quantity IS NULL AND usage_session_id IS NULL)
        AND (period_starts_at IS NULL) = (period_ends_at IS NULL) AND period_ends_at > period_starts_at
    );

COMMENT ON COLUMN billing.invoice_lines.source IS 'A usage line''s kind: metered:<meter>, usage_session, chargeback or price_drop (a fall''s cash moved to earlier invoices: positive on the draft it leaves, negative on each issued invoice it comes off); NULL on a priced line. Metered and price_drop lines are signed. An earlier build''s units:<unit> lines are units bought on account, and its forgiven lines what a merchant''s unit forgave.';

-- 2. Move convergence cancellation window counters off billing.merchants into
--    a dedicated per-merchant table so cancellation admission locks do not
--    contend with merchant config or lifecycle updates.
CREATE TABLE billing.merchant_cancel_windows (
    merchant_id uuid PRIMARY KEY REFERENCES billing.merchants (id) ON DELETE CASCADE,
    cancel_window_started_at timestamptz NOT NULL DEFAULT '-infinity',
    cancels_in_window bigint NOT NULL DEFAULT 0 CHECK (cancels_in_window >= 0)
);

COMMENT ON TABLE billing.merchant_cancel_windows IS 'Per-merchant convergence cancellation rate window, decoupled from billing.merchants so cancellation admission locks do not contend with merchant config or lifecycle writes.';
COMMENT ON COLUMN billing.merchant_cancel_windows.cancel_window_started_at IS 'When the hour began that the merchant''s convergence cancellations are counted in; -infinity before its first.';
COMMENT ON COLUMN billing.merchant_cancel_windows.cancels_in_window IS 'The cancellations convergence admitted in that hour, by every pass, read batch and replica: one that would take them past the cancellation cap of the merchant''s book applies none.';

INSERT INTO billing.merchant_cancel_windows (merchant_id, cancel_window_started_at, cancels_in_window)
SELECT id, COALESCE(cancel_window_started_at, '-infinity'::timestamptz), cancels_in_window
FROM billing.merchants
WHERE cancels_in_window > 0 OR cancel_window_started_at IS NOT NULL;

ALTER TABLE billing.merchants
    DROP COLUMN cancels_in_window,
    DROP COLUMN cancel_window_started_at;

-- 3. Add partial index and retention rule for scrubbing raw JSONB payloads on
--    settled non-subscription import_records after 180 days.
CREATE INDEX import_records_settled_payload_idx
    ON billing.import_records (merchant_id, updated_at)
    WHERE kind IN ('customer', 'transaction', 'payment_method', 'grant', 'purchase')
      AND state IN ('landed', 'ended')
      AND (facts IS NOT NULL OR data IS NOT NULL);

COMMENT ON TABLE billing.import_records IS 'One row per imported source record (customer, subscription, card, grant...): what it became in OpenRails and its state, kept across import runs. Retention: settled non-subscription records (customer, transaction, payment_method, grant, purchase in landed or ended state) have their raw facts and data payloads scrubbed 180 days after updated_at; provenance rows and subscription records are kept.';
