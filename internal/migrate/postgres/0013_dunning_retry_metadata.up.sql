-- Persist why each dunning retry timestamp was scheduled and its local window
-- summary (zero PII) so smart and fixed retry decisions are auditable on the
-- invoice and exposed through dunning read models.

ALTER TABLE billing.invoices
    ADD COLUMN dunning_retry_reason text,
    ADD COLUMN dunning_scheduled_window text,
    ADD CONSTRAINT invoices_dunning_retry_metadata_check CHECK (
        (dunning_retry_reason IS NULL OR dunning_retry_reason IN (
            'fixed_schedule',
            'payday_window',
            'issuer_outage_backoff',
            'daily_limit_reset',
            'business_hours_shift',
            'network_advice',
            'transient_ladder'
        ))
        AND (dunning_scheduled_window IS NULL OR octet_length(dunning_scheduled_window) BETWEEN 1 AND 128)
        AND (dunning_declines IS NOT NULL OR (dunning_retry_reason IS NULL AND dunning_scheduled_window IS NULL))
    );

COMMENT ON COLUMN billing.invoices.dunning_retry_reason IS 'Why next_collection_attempt_at was scheduled: fixed_schedule, payday_window, issuer_outage_backoff, daily_limit_reset, business_hours_shift, network_advice, or transient_ladder. NULL when no retry is scheduled or on non-dunned invoices.';
COMMENT ON COLUMN billing.invoices.dunning_scheduled_window IS 'Human-readable local scheduling window of the planned dunning retry (at most 128 bytes, zero PII). NULL when no retry is scheduled or on non-dunned invoices.';
