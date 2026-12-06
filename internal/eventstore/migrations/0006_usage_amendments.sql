-- Signed compensating rows for usage event amend and void. Original events
-- carry sign = 1, revision = 0, and supersedes_event_id = nil UUID. A void
-- appends one compensating row (sign = -1, revision = r, supersedes_event_id =
-- root_event_id) with negated charges, limits, and stated amount; an amend
-- appends a compensating -1 row and a replacement +1 row (sign = 1,
-- revision = r, supersedes_event_id = root_event_id) in one batch.
ALTER TABLE {database}.usage_events
    ADD COLUMN IF NOT EXISTS sign Int8 DEFAULT 1 AFTER outcome,
    ADD COLUMN IF NOT EXISTS revision UInt32 DEFAULT 0 AFTER sign,
    ADD COLUMN IF NOT EXISTS supersedes_event_id UUID DEFAULT toUUID('00000000-0000-0000-0000-000000000000') AFTER revision;

-- Keep usage_periods_tail_mv request counts signed so compensating -1 rows
-- cancel prior requests as well as quantities and stated amounts.
DROP VIEW IF EXISTS {database}.usage_periods_tail_mv;

CREATE MATERIALIZED VIEW IF NOT EXISTS {database}.usage_periods_tail_mv TO {database}.usage_periods_tail AS
SELECT
    toUInt32(intDiv(toUnixTimestamp(ingested_at), 60)) AS ingest_window,
    merchant_id,
    customer_id,
    currency,
    period_starts_at,
    `charges.meter` AS meter,
    `charges.cell` AS cell,
    `charges.price_id` AS price_id,
    sum(toInt128(`charges.quantity`)) AS quantity,
    sum(toInt128(`charges.stated`)) AS stated,
    sum(toInt64(sign)) AS requests
FROM {database}.usage_events
ARRAY JOIN charges
WHERE outcome != 'refused' AND erased = 0
GROUP BY ingest_window, merchant_id, customer_id, currency, period_starts_at, meter, cell, price_id;
