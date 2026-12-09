-- Usage, the first event family. usage_events is the record: intake inserts
-- each event into it, and into nothing else (materialized views maintain its
-- lookup index and per-minute view-tail tables). The rollups are derived from
-- it by the rollup job (rollup.go), one ingest window at a time. Every key
-- leads with merchant_id. Times are UTC microseconds.

-- Raw usage: what was reported, its identity (event_id: a name-based UUID
-- of the merchant, source and id), its meter cells, each under the price
-- version in force, in its pricing period (quantities, never prices), and
-- the limit windows that count it. Quantities and limit units are
-- micro-units, millionths of the meter's unit, at most 2^53 an event.
-- stream_id is the gate's stream that sent it, zero for an event sent to the
-- endpoint. A refused event is kept with its error code and counts nowhere.
-- Original events carry sign = 1, revision = 0, and supersedes_event_id = nil
-- UUID; a void appends one compensating row (sign = -1, revision = r,
-- supersedes_event_id = root_event_id) with negated charges, limits, and
-- stated amount, and an amend appends a compensating -1 row and a replacement
-- +1 row in one batch. properties are the event's own, as compact JSON.
-- ingested_at is when the store took this copy, stamped by ClickHouse as it
-- writes it: the rollup job's clock. A copy taken again (a retry, through any
-- path, after an earlier copy landed) collapses on the event's identity (the
-- sort key, whatever else an attempt stamped, such as the timestamp intake
-- dates an event with none), and the earliest copy wins (version), so an event
-- stays in the window that first took it. erased marks redacted copies written
-- by EraseCustomer so the view-tail and lookup materialized views ignore them
-- instead of double-counting unrolled events or writing rolled-up history back
-- into the tail tables. Kept the deployment's Config.ClickHouse.EventsKeptDays
-- after ingestion (Open sets the TTL; 7 days here), whole days at a time:
-- usage dated back to the late window still reaches the rollups. Reads by
-- ingest time (the rollup job, the tail it has not rolled up yet) skip the
-- parts whose ingested_at range misses theirs, and by_ingest (its minmax) the
-- granules: event ids are hashes, so only a granule of customers idle then is
-- skipped. by_event, a bloom filter on event_id, keeps lookups under whichever
-- customer to the granules holding it. No projection: ClickHouse checks a
-- projection's built-in merge pool settings (up to 25 tasks), not the server's,
-- so one refuses a small server. What varies per event compresses with ZSTD.
CREATE TABLE IF NOT EXISTS {database}.usage_events (
    merchant_id UUID,
    event_id UUID,
    customer_id UUID,
    currency LowCardinality(String),
    event_type LowCardinality(String),
    invoker String CODEC(ZSTD(1)),
    outcome Enum8('succeeded' = 1, 'refused' = 3),
    sign Int8 DEFAULT 1,
    revision UInt32 DEFAULT 0,
    supersedes_event_id UUID DEFAULT toUUID('00000000-0000-0000-0000-000000000000'),
    refusal LowCardinality(String),
    source LowCardinality(String),
    id String CODEC(ZSTD(1)),
    stream_id UUID CODEC(ZSTD(1)),
    occurred_at DateTime64(6, 'UTC') CODEC(ZSTD(1)),
    admitted_at DateTime64(6, 'UTC') CODEC(ZSTD(1)),
    ingested_at DateTime64(6, 'UTC') DEFAULT now64(6) CODEC(ZSTD(1)),
    period_starts_at DateTime64(6, 'UTC'),
    properties String CODEC(ZSTD(3)),
    stated Nullable(Int64),
    `charges.meter` Array(LowCardinality(String)),
    `charges.cell` Array(String),
    `charges.price_id` Array(UUID) CODEC(ZSTD(1)),
    `charges.quantity` Array(Int64),
    `charges.stated` Array(Int64),
    `limits.key` Array(String),
    `limits.window_starts_at` Array(DateTime64(6, 'UTC')),
    `limits.window_ends_at` Array(Nullable(DateTime64(6, 'UTC'))),
    `limits.units` Array(Int64),
    version UInt64 MATERIALIZED 18446744073709551615 - toUInt64(toUnixTimestamp64Micro(ingested_at)),
    erased UInt8 DEFAULT 0,
    INDEX by_ingest ingested_at TYPE minmax GRANULARITY 1,
    INDEX by_event event_id TYPE bloom_filter(0.001) GRANULARITY 1,
    INDEX by_occurred occurred_at TYPE minmax GRANULARITY 1,
    INDEX by_event_type event_type TYPE set(1000) GRANULARITY 1
) ENGINE = ReplacingMergeTree(version)
PARTITION BY toDate(ingested_at)
ORDER BY (merchant_id, customer_id, event_id)
TTL toDateTime(ingested_at) + INTERVAL 7 DAY
SETTINGS ttl_only_drop_parts = 1;

-- Lookup and merchant-wide deduplication index on usage_events by
-- (merchant_id, event_id), kept 40 days (>=35-day ingest window and >=30-day
-- raw_usage_events TTL; Open aligns to max(EventsKeptDays, 40)) carrying each
-- event's outcome and refusal code so StoredSince, dedupedEvents, QueryMeter
-- anti-joins, and asynchronous rating deduplication resolve lookups by primary
-- key even after usage_events drops its 7-day raw partitions. Uses a plain
-- MergeTree and materialized view rather than a projection, which ClickHouse
-- checks against built-in merge pool thresholds that reject small deployments.
CREATE TABLE IF NOT EXISTS {database}.usage_events_by_id (
    merchant_id UUID,
    event_id UUID,
    customer_id UUID,
    ingested_at DateTime64(6, 'UTC'),
    outcome Enum8('succeeded' = 1, 'refused' = 3) DEFAULT 'succeeded',
    refusal LowCardinality(String) DEFAULT '',
    INDEX by_ingest ingested_at TYPE minmax GRANULARITY 1
) ENGINE = MergeTree
PARTITION BY toDate(ingested_at)
ORDER BY (merchant_id, event_id)
TTL toDateTime(ingested_at) + INTERVAL 40 DAY
SETTINGS ttl_only_drop_parts = 1, index_granularity = 256;

CREATE MATERIALIZED VIEW IF NOT EXISTS {database}.usage_events_by_id_mv TO {database}.usage_events_by_id AS
SELECT
    merchant_id,
    event_id,
    customer_id,
    ingested_at,
    outcome,
    refusal
FROM {database}.usage_events
WHERE erased = 0;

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
    INDEX by_event event_id TYPE bloom_filter(0.01) GRANULARITY 4,
    INDEX by_customer_id customer_id TYPE bloom_filter(0.01) GRANULARITY 4,
    INDEX by_customer_key customer_key TYPE bloom_filter(0.01) GRANULARITY 4
) ENGINE = ReplacingMergeTree(version)
PARTITION BY toDate(ingested_at)
ORDER BY (merchant_id, event_type, occurred_at, event_id)
TTL toDateTime(ingested_at) + INTERVAL 30 DAY
SETTINGS index_granularity = 8192, ttl_only_drop_parts = 1;

-- Every rollup holds three kinds of row, by ingest_window (minutes since the
-- epoch). Window 0 is the running total every read sums. A window's own rows
-- record what the rollup job added from it, kept two days, so rolling it up
-- again adds only the difference. The row of merchant 0 in window 0 marks the
-- last window rolled up (rolled_through) and the last checked again
-- (checked_through): reads add the raw events taken after it. A window's
-- rows, its total and the mark are one insert, so a read sees all or none.

-- Usage per pricing period, kept indefinitely: per customer, currency,
-- period (by its start: its end is the account's, in PostgreSQL), meter cell
-- and price version, the running total a posting prices (quantity; stated, a
-- dynamic price's amounts) and the requests that took it. Pending usage is
-- this less what postings took (PostgreSQL's usage_totals). A row with no
-- meter counts the period's events.
CREATE TABLE IF NOT EXISTS {database}.usage_periods (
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
    requests SimpleAggregateFunction(sum, Int64),
    rolled_through SimpleAggregateFunction(max, UInt32),
    checked_through SimpleAggregateFunction(max, UInt32)
) ENGINE = AggregatingMergeTree
ORDER BY (ingest_window, merchant_id, customer_id, currency, period_starts_at, meter, cell, price_id)
TTL toDateTime(toUInt64(ingest_window) * 60) + INTERVAL 2 DAY DELETE WHERE ingest_window != 0
SETTINGS index_granularity = 1024, non_replicated_deduplication_window = 1000;

-- Pre-aggregated per-minute tail tables for view reads. Exact billing reads
-- (RollUp, postings, invoices, PendingUsage, UsageHistory) never read these
-- tables and continue deduplicating directly from usage_events.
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

-- Keep usage_periods_tail_mv request counts signed so compensating -1 rows
-- cancel prior requests as well as quantities and stated amounts.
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

-- Usage history per UTC quarter hour, kept indefinitely: every zone's offset
-- is a whole number of quarter hours, so its hours, days, weeks and months
-- are exact when read. A row with no meter counts a bucket's events
-- (requests); a meter cell's row counts what they took of it under one price
-- version in one pricing period (requests, quantity, stated): a bucket's cost
-- is priced when read. The invoker is not kept: reads by invoker read raw
-- usage. A customer's rows sort by UTC day, then by what they count, then by
-- bucket. A merchant purge deletes its rows.
CREATE TABLE IF NOT EXISTS {database}.usage_history (
    ingest_window UInt32,
    merchant_id UUID,
    customer_id UUID,
    bucket_at DateTime('UTC'),
    currency LowCardinality(String),
    event_type LowCardinality(String),
    meter LowCardinality(String),
    cell String,
    price_id UUID,
    period_starts_at DateTime64(6, 'UTC'),
    requests SimpleAggregateFunction(sum, Int64),
    quantity SimpleAggregateFunction(sum, Int128),
    stated SimpleAggregateFunction(sum, Int128),
    rolled_through SimpleAggregateFunction(max, UInt32),
    checked_through SimpleAggregateFunction(max, UInt32),
    INDEX by_bucket bucket_at TYPE minmax GRANULARITY 1,
    INDEX by_event_type event_type TYPE set(1000) GRANULARITY 1
) ENGINE = AggregatingMergeTree
ORDER BY (ingest_window, merchant_id, customer_id, toDate(bucket_at), currency, event_type, meter, cell, price_id, period_starts_at, bucket_at)
TTL toDateTime(toUInt64(ingest_window) * 60) + INTERVAL 2 DAY DELETE WHERE ingest_window != 0
SETTINGS index_granularity = 1024, non_replicated_deduplication_window = 1000;

-- Units per limit window, summed exactly: an allowance's usage (limit_key
-- allowance:<key>) in each window of its usage period; a credit allowance's
-- stamps (limit_key credit:<key>) go 40 days after their window ends (the
-- posting due at that end issues the window's grant). Rated spend is priced
-- from history when read. An allowance's go 40 days after it ends: balances
-- read them until a fold burns them into the customer's grant, which the fold
-- job does minutes after the window closes. A window without an end (a
-- lifetime allowance) stays. A meter's charged usage (limit_key
-- charge:<meter>, per price line, in its charge grid's buckets) goes 180
-- days after its bucket ends: billing judges what allowances with overage
-- charge include over it while a period it holds is read. by_window_end,
-- a minmax of merchant_id and window_ends_at, lets the fold job's read of
-- the windows that ended since its last pass skip the granules holding
-- none: a window that never ends is in no range, and the merchant lets the
-- read's other branch, the rollup's mark row (merchant_id zero), be judged
-- per granule too.
CREATE TABLE IF NOT EXISTS {database}.limit_usage (
    ingest_window UInt32,
    merchant_id UUID,
    customer_id UUID,
    limit_key String,
    window_starts_at DateTime64(6, 'UTC'),
    window_ends_at SimpleAggregateFunction(anyLast, Nullable(DateTime64(6, 'UTC'))),
    units SimpleAggregateFunction(sum, Int128),
    rolled_through SimpleAggregateFunction(max, UInt32),
    checked_through SimpleAggregateFunction(max, UInt32),
    INDEX by_window_end (merchant_id, window_ends_at) TYPE minmax GRANULARITY 1
) ENGINE = AggregatingMergeTree
ORDER BY (ingest_window, merchant_id, customer_id, limit_key, window_starts_at)
TTL toDateTime(ifNull(window_ends_at, window_starts_at)) + INTERVAL 40 DAY DELETE WHERE window_ends_at IS NOT NULL AND ingest_window = 0 AND startsWith(limit_key, 'allowance:'),
    toDateTime(ifNull(window_ends_at, window_starts_at)) + INTERVAL 180 DAY DELETE WHERE window_ends_at IS NOT NULL AND ingest_window = 0 AND startsWith(limit_key, 'charge:'),
    toDateTime(ifNull(window_ends_at, window_starts_at)) + INTERVAL 40 DAY DELETE WHERE window_ends_at IS NOT NULL AND ingest_window = 0 AND startsWith(limit_key, 'credit:'),
    toDateTime(toUInt64(ingest_window) * 60) + INTERVAL 2 DAY DELETE WHERE ingest_window != 0
SETTINGS index_granularity = 1024, non_replicated_deduplication_window = 1000;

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
