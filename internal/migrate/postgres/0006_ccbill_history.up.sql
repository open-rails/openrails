-- What an import did not know of a CCBill subscription, CCBill's own records
-- fill in: its DataLink history is read back from now, a day per request, a
-- live account's an hour apart.

-- history is the backfill's cursor: DataLink's history is read back to
-- watermark_at, and its next window ends there.
ALTER TABLE billing.psp_refresh_watermarks DROP CONSTRAINT psp_refresh_watermarks_event_domain_check;
ALTER TABLE billing.psp_refresh_watermarks ADD CONSTRAINT psp_refresh_watermarks_event_domain_check
    CHECK (event_domain IN ('events', 'applied_events', 'completed_events', 'history'));
COMMENT ON TABLE billing.psp_refresh_watermarks IS 'PSP refresh cursors, per (merchant, PSP, domain): the exclusive lower bound of the next bounded event window, or, for history, the exclusive upper bound of the next window read back. A failed or partial provider read never moves watermark_at.';
COMMENT ON COLUMN billing.psp_refresh_watermarks.event_domain IS 'events is observed provider-window progress; applied_events is complete provider-window coverage with required financial receipts recovered; completed_events is a fully caught-up captured target; history is how far back the provider''s history has been read for what imported subscriptions did not record (CCBill DataLink). None is provider finality or a cross-database clone fence.';

-- The subscriptions still waiting for their price or start, by PSP: the
-- history backfill reads back to the earliest start among them.
CREATE INDEX subscriptions_unknown_terms_idx ON billing.subscriptions (merchant_id, psp_id, started_at)
    WHERE deleted_at IS NULL AND (price_id IS NULL OR NOT start_known);
