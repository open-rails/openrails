-- Drop expired raw_usage_events parts whole instead of row-level TTL merges.
ALTER TABLE {database}.raw_usage_events MODIFY SETTING ttl_only_drop_parts = 1;

-- Partition the ephemeral view-tail tables by UTC day and drop expired parts
-- whole. Drop each materialized view before its target table so concurrent
-- inserts into usage_events never hit a missing target, recreate the table,
-- backfill unrolled windows (ingest_window > rolled_through) from usage_events,
-- and then recreate the materialized view.
DROP VIEW IF EXISTS {database}.usage_periods_tail_mv SYNC;
DROP TABLE IF EXISTS {database}.usage_periods_tail SYNC;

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
PARTITION BY toDate(toDateTime(toUInt64(ingest_window) * 60, 'UTC'))
ORDER BY (ingest_window, merchant_id, customer_id, currency, period_starts_at, meter, cell, price_id)
TTL toDateTime(toUInt64(ingest_window) * 60) + INTERVAL 7 DAY DELETE
SETTINGS ttl_only_drop_parts = 1, index_granularity = 1024;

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
    sum(toInt64(sign)) AS requests
FROM {database}.usage_events
ARRAY JOIN charges
WHERE outcome != 'refused'
  AND erased = 0
  AND ingested_at >= (
      SELECT toDateTime64(if(max(rolled_through) = 0, toUInt64(0), (toUInt64(max(rolled_through)) + 1) * 60), 6, 'UTC')
      FROM {database}.usage_periods
      WHERE ingest_window = 0 AND merchant_id = toUUID('00000000-0000-0000-0000-000000000000')
  )
GROUP BY ingest_window, merchant_id, customer_id, currency, period_starts_at, meter, cell, price_id;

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

DROP VIEW IF EXISTS {database}.limit_usage_tail_mv SYNC;
DROP TABLE IF EXISTS {database}.limit_usage_tail SYNC;

CREATE TABLE IF NOT EXISTS {database}.limit_usage_tail (
    ingest_window UInt32,
    merchant_id UUID,
    customer_id UUID,
    limit_key String,
    window_starts_at DateTime64(6, 'UTC'),
    window_ends_at SimpleAggregateFunction(anyLast, Nullable(DateTime64(6, 'UTC'))),
    units SimpleAggregateFunction(sum, Int128)
) ENGINE = AggregatingMergeTree
PARTITION BY toDate(toDateTime(toUInt64(ingest_window) * 60, 'UTC'))
ORDER BY (ingest_window, merchant_id, customer_id, limit_key, window_starts_at)
TTL toDateTime(toUInt64(ingest_window) * 60) + INTERVAL 7 DAY DELETE
SETTINGS ttl_only_drop_parts = 1, index_granularity = 1024;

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
WHERE outcome != 'refused'
  AND erased = 0
  AND ingested_at >= (
      SELECT toDateTime64(if(max(rolled_through) = 0, toUInt64(0), (toUInt64(max(rolled_through)) + 1) * 60), 6, 'UTC')
      FROM {database}.limit_usage
      WHERE ingest_window = 0 AND merchant_id = toUUID('00000000-0000-0000-0000-000000000000')
  )
GROUP BY ingest_window, merchant_id, customer_id, limit_key, window_starts_at;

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

-- Skip indexes for occurrence-time and event-type reads on usage_events and
-- usage_history, and customer-scoped reads and erasure on raw_usage_events.
ALTER TABLE {database}.usage_events ADD INDEX IF NOT EXISTS by_occurred occurred_at TYPE minmax GRANULARITY 1;
ALTER TABLE {database}.usage_events ADD INDEX IF NOT EXISTS by_event_type event_type TYPE set(1000) GRANULARITY 1;
ALTER TABLE {database}.usage_history ADD INDEX IF NOT EXISTS by_bucket bucket_at TYPE minmax GRANULARITY 1;
ALTER TABLE {database}.usage_history ADD INDEX IF NOT EXISTS by_event_type event_type TYPE set(1000) GRANULARITY 1;
ALTER TABLE {database}.raw_usage_events ADD INDEX IF NOT EXISTS by_customer_id customer_id TYPE bloom_filter(0.01) GRANULARITY 4;
ALTER TABLE {database}.raw_usage_events ADD INDEX IF NOT EXISTS by_customer_key customer_key TYPE bloom_filter(0.01) GRANULARITY 4;
