ALTER TABLE billing.usage_backfill_diffs
    DROP CONSTRAINT usage_backfill_diffs_resolution_check,
    DROP CONSTRAINT usage_backfill_diffs_resolution_sign_check,
    ADD CONSTRAINT usage_backfill_diffs_resolution_sign_check CHECK (
        (resolution = 'none' AND diff_amount = 0)
        OR (resolution = 'credit_note' AND diff_amount < 0)
        OR (resolution = 'adjustment_invoice' AND diff_amount > 0)
        OR (resolution = 'insufficient_detail' AND diff_amount = 0 AND staged_events = '[]'::jsonb)
    );

COMMENT ON COLUMN billing.usage_backfill_diffs.resolution IS 'Closed-period preview outcome: none, credit_note, adjustment_invoice, or insufficient_detail (unpriced).';
