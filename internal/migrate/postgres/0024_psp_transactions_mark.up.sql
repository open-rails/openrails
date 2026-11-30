-- A PSP's new transactions are read forward once a day from its transactions
-- mark, the instant through which they are read.
ALTER TABLE billing.psp_refresh_watermarks DROP CONSTRAINT psp_refresh_watermarks_event_domain_check;
ALTER TABLE billing.psp_refresh_watermarks ADD CONSTRAINT psp_refresh_watermarks_event_domain_check
    CHECK (event_domain IN ('events', 'applied_events', 'completed_events', 'history', 'history_rows', 'transactions'));
COMMENT ON COLUMN billing.psp_refresh_watermarks.event_domain IS 'events is observed provider-window progress; applied_events is complete provider-window coverage with required financial receipts recovered; completed_events is a fully caught-up captured target; history is how far back the provider''s history has been read, history_rows the start of the earliest window of it the provider answered any row in; transactions is the instant through which the daily read has read the provider''s new transactions. None is provider finality or a cross-database clone fence.';
