-- A usage item names its usage stream (stream_id); lease_id was its first
-- name. The view that copies intake into raw usage names the column, so it
-- goes first and is made again over the new name. Intake stores nothing and
-- its engine renames no column: it drops the old one and adds the new.
DROP VIEW IF EXISTS {database}.usage_events_mv;
ALTER TABLE {database}.usage_intake DROP COLUMN IF EXISTS lease_id;
ALTER TABLE {database}.usage_intake ADD COLUMN IF NOT EXISTS stream_id UUID AFTER source_id;
ALTER TABLE {database}.usage_events RENAME COLUMN IF EXISTS lease_id TO stream_id;

CREATE MATERIALIZED VIEW IF NOT EXISTS {database}.usage_events_mv TO {database}.usage_events AS
SELECT merchant_id, event_id, customer_id, currency, event_type, invoker, invoker_type, outcome, source, source_id, stream_id, n,
       occurred_at, admitted_at, ingested_at, period_starts_at, dimensions, metadata, stated, charged, forgiven,
       toUInt8(empty(invoker) AND empty(metadata)) AS redacted,
       charges.meter, charges.cell, charges.print, charges.quantity, charges.stated, charges.amount, charges.discount
FROM {database}.usage_intake;
