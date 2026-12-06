-- Pre-aggregated per-minute tail tables for view reads. Exact billing reads
-- (RollUp, postings, invoices, PendingUsage, UsageHistory) never read these
-- tables and continue deduplicating directly from usage_events.

-- erased marks redacted copies written by EraseCustomer so the view-tail
-- materialized views ignore them instead of double-counting unrolled events
-- or writing rolled-up history back into the tail tables.
ALTER TABLE {database}.usage_events ADD COLUMN IF NOT EXISTS erased UInt8 DEFAULT 0;

CREATE TABLE IF NOT EXISTS {database}.usage_periods_tail (
    ingest_window UInt32,
    merchant_id UUID,
    customer_id UUID,
    currency LowCardinality(String),
    period_starts_at DateTime64(6, 'UTC'),
    meter LowCardinality(String),
    cell String,
    price_id UUID,
    quantity SimpleAggregateFunction(sum, Int128),
    stated SimpleAggregateFunction(sum, Int128),
    requests SimpleAggregateFunction(sum, Int64)
) ENGINE = AggregatingMergeTree
ORDER BY (ingest_window, merchant_id, customer_id, currency, period_starts_at, meter, cell, price_id)
TTL toDateTime(toUInt64(ingest_window) * 60) + INTERVAL 7 DAY DELETE
SETTINGS index_granularity = 1024;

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
    toInt64(count()) AS requests
FROM {database}.usage_events
ARRAY JOIN charges
WHERE outcome != 'refused' AND erased = 0
GROUP BY ingest_window, merchant_id, customer_id, currency, period_starts_at, meter, cell, price_id;

CREATE TABLE IF NOT EXISTS {database}.limit_usage_tail (
    ingest_window UInt32,
    merchant_id UUID,
    customer_id UUID,
    limit_key String,
    window_starts_at DateTime64(6, 'UTC'),
    window_ends_at SimpleAggregateFunction(anyLast, Nullable(DateTime64(6, 'UTC'))),
    units SimpleAggregateFunction(sum, Int128)
) ENGINE = AggregatingMergeTree
ORDER BY (ingest_window, merchant_id, customer_id, limit_key, window_starts_at)
TTL toDateTime(toUInt64(ingest_window) * 60) + INTERVAL 7 DAY DELETE
SETTINGS index_granularity = 1024;

CREATE MATERIALIZED VIEW IF NOT EXISTS {database}.limit_usage_tail_mv TO {database}.limit_usage_tail AS
SELECT
    toUInt32(intDiv(toUnixTimestamp(ingested_at), 60)) AS ingest_window,
    merchant_id,
    customer_id,
    `limits.key` AS limit_key,
    `limits.window_starts_at` AS window_starts_at,
    anyLast(`limits.window_ends_at`) AS window_ends_at,
    sum(toInt128(`limits.units`)) AS units
FROM {database}.usage_events
ARRAY JOIN limits
WHERE outcome != 'refused' AND erased = 0
GROUP BY ingest_window, merchant_id, customer_id, limit_key, window_starts_at;

-- Backfill unrolled windows so upgraded stores serve views accurately before
-- the next rollup pass advances rolled_through.
INSERT INTO {database}.usage_periods_tail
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
    toInt64(count()) AS requests
FROM {database}.usage_events
ARRAY JOIN charges
WHERE outcome != 'refused' AND erased = 0
  AND toUInt32(intDiv(toUnixTimestamp(ingested_at), 60)) > (
      SELECT toUInt32(max(rolled_through))
      FROM {database}.usage_periods
      WHERE ingest_window = 0 AND merchant_id = toUUID('00000000-0000-0000-0000-000000000000')
  )
GROUP BY ingest_window, merchant_id, customer_id, currency, period_starts_at, meter, cell, price_id;

INSERT INTO {database}.limit_usage_tail
SELECT
    toUInt32(intDiv(toUnixTimestamp(ingested_at), 60)) AS ingest_window,
    merchant_id,
    customer_id,
    `limits.key` AS limit_key,
    `limits.window_starts_at` AS window_starts_at,
    anyLast(`limits.window_ends_at`) AS window_ends_at,
    sum(toInt128(`limits.units`)) AS units
FROM {database}.usage_events
ARRAY JOIN limits
WHERE outcome != 'refused' AND erased = 0
  AND toUInt32(intDiv(toUnixTimestamp(ingested_at), 60)) > (
      SELECT toUInt32(max(rolled_through))
      FROM {database}.limit_usage
      WHERE ingest_window = 0 AND merchant_id = toUUID('00000000-0000-0000-0000-000000000000')
  )
GROUP BY ingest_window, merchant_id, customer_id, limit_key, window_starts_at;
