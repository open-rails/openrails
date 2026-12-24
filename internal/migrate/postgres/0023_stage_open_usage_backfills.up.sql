ALTER TABLE billing.usage_backfill_jobs
    ADD COLUMN open_event_count integer NOT NULL DEFAULT 0 CHECK (open_event_count >= 0),
    ADD COLUMN staged_open_events jsonb NOT NULL DEFAULT '[]'::jsonb;
