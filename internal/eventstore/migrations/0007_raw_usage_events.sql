-- Pure decoupled raw usage telemetry ingested before pricing/rating.
-- ReplacingMergeTree(version) keeps the earliest ingested copy (highest version
-- since version = maxUInt64 - toUnixTimestamp64Micro(ingested_at)) on merge
-- and carries a 30-day TTL. No PROJECTION is used so small ClickHouse
-- deployments never hit merge-pool projection limits.
CREATE TABLE IF NOT EXISTS {database}.raw_usage_events (
    merchant_id UUID,
    event_id UUID,
    customer_id Nullable(UUID),
    customer_key String DEFAULT '',
    event_type LowCardinality(String),
    invoker String DEFAULT '',
    source LowCardinality(String),
    id String,
    occurred_at DateTime64(6, 'UTC'),
    ingested_at DateTime64(6, 'UTC') DEFAULT now64(6),
    properties String CODEC(ZSTD(3)),
    currency LowCardinality(String) DEFAULT '',
    stated Nullable(Int64),
    erased UInt8 DEFAULT 0,
    version UInt64 MATERIALIZED 18446744073709551615 - toUInt64(toUnixTimestamp64Micro(ingested_at)),
    INDEX by_ingest ingested_at TYPE minmax GRANULARITY 4,
    INDEX by_event event_id TYPE bloom_filter(0.01) GRANULARITY 4
) ENGINE = ReplacingMergeTree(version)
PARTITION BY toDate(ingested_at)
ORDER BY (merchant_id, event_type, occurred_at, event_id)
TTL toDateTime(ingested_at) + INTERVAL 30 DAY
SETTINGS index_granularity = 8192;

-- Keep usage_events_by_id at least as long as raw_usage_events (30 days by
-- default; Open aligns both tables to max(EventsKeptDays, 30)) so QueryMeter
-- anti-joins and asynchronous rating deduplication never resurrect or
-- double-bill events whose raw_usage_events copy outlives usage_events.
ALTER TABLE {database}.usage_events_by_id MODIFY TTL toDateTime(ingested_at) + INTERVAL 30 DAY;
