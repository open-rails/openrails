-- Lookup index on usage_events by (merchant_id, event_id), kept in lockstep
-- with usage_events' TTL (7 days by default; Open updates both tables' TTL to
-- Config.ClickHouse.EventsKeptDays). Lets StoredSince and dedupedEvents find
-- earlier copies by primary key instead of scanning usage_events' bloom filter
-- across every customer. Uses a plain MergeTree and materialized view rather
-- than a projection, which ClickHouse checks against built-in merge pool
-- thresholds that reject small deployments.

CREATE TABLE IF NOT EXISTS {database}.usage_events_by_id (
    merchant_id UUID,
    event_id UUID,
    customer_id UUID,
    ingested_at DateTime64(6, 'UTC'),
    INDEX by_ingest ingested_at TYPE minmax GRANULARITY 1
) ENGINE = MergeTree
PARTITION BY toDate(ingested_at)
ORDER BY (merchant_id, event_id)
TTL toDateTime(ingested_at) + INTERVAL 7 DAY
SETTINGS ttl_only_drop_parts = 1, index_granularity = 256;

CREATE MATERIALIZED VIEW IF NOT EXISTS {database}.usage_events_by_id_mv TO {database}.usage_events_by_id AS
SELECT
    merchant_id,
    event_id,
    customer_id,
    ingested_at
FROM {database}.usage_events
WHERE erased = 0;

-- Backfill existing events (including previously erased copies whose original
-- row may have merged away) so upgraded stores resolve lookups immediately.
INSERT INTO {database}.usage_events_by_id (merchant_id, event_id, customer_id, ingested_at)
SELECT
    merchant_id,
    event_id,
    customer_id,
    min(ingested_at) AS ingested_at
FROM {database}.usage_events
GROUP BY merchant_id, event_id, customer_id;
