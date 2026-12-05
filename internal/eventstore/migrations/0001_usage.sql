-- Usage, the first event family. usage_events is the record: intake inserts
-- each event into it, and into nothing else. The rollups are derived from it
-- by the rollup job (rollup.go), one ingest window at a time. Every key leads
-- with merchant_id. Times are UTC microseconds.

-- Raw usage: what was reported, its identity (event_id: a name-based UUID
-- of the merchant, source and id), its meter cells, each under the price
-- version in force, in its pricing period (quantities, never prices), and
-- the limit windows that count it. Quantities and limit units are
-- micro-units, millionths of the meter's unit, at most 2^53 an event. stream_id is the gate's stream that sent
-- it, zero for an event sent to the endpoint. A refused event is kept with
-- its error code and counts nowhere. properties are the event's own, as
-- compact JSON. ingested_at is when the store took this copy, stamped by
-- ClickHouse as it writes it: the rollup job's clock. A copy taken again (a
-- retry, through any path, after an earlier copy landed) collapses on the
-- event's identity (the sort key, whatever else an attempt stamped, such as
-- the timestamp intake dates an event with none), and the earliest copy wins
-- (version), so an event stays in the window that first took it. Kept the
-- deployment's Config.ClickHouse.EventsKeptDays after ingestion (Open sets
-- the TTL; 7 days here), whole days at a time: usage dated back to the late
-- window still reaches the rollups. Reads by ingest time (the rollup job,
-- the tail it has not rolled up yet) skip the parts whose ingested_at range
-- misses theirs, and by_ingest (its minmax) the granules: event ids are
-- hashes, so only a granule of customers idle then is skipped. by_event, a
-- bloom filter on event_id, keeps intake's lookup of an earlier copy under
-- whichever customer to the granules holding it. No projection: ClickHouse
-- checks a projection's built-in merge pool settings (up to 25 tasks), not
-- the server's, so one refuses a small server. What varies per event
-- compresses with ZSTD.
CREATE TABLE IF NOT EXISTS {database}.usage_events (
    merchant_id UUID,
    event_id UUID,
    customer_id UUID,
    currency LowCardinality(String),
    event_type LowCardinality(String),
    invoker String CODEC(ZSTD(1)),
    invoker_type LowCardinality(String),
    outcome Enum8('succeeded' = 1, 'failed' = 2, 'refused' = 3),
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
    INDEX by_ingest ingested_at TYPE minmax GRANULARITY 1,
    INDEX by_event event_id TYPE bloom_filter(0.001) GRANULARITY 1
) ENGINE = ReplacingMergeTree(version)
PARTITION BY toDate(ingested_at)
ORDER BY (merchant_id, customer_id, event_id)
TTL toDateTime(ingested_at) + INTERVAL 7 DAY
SETTINGS ttl_only_drop_parts = 1;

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
-- meter counts the period's events and its failed ones.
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
    failed_requests SimpleAggregateFunction(sum, Int64),
    rolled_through SimpleAggregateFunction(max, UInt32),
    checked_through SimpleAggregateFunction(max, UInt32)
) ENGINE = AggregatingMergeTree
ORDER BY (ingest_window, merchant_id, customer_id, currency, period_starts_at, meter, cell, price_id)
TTL toDateTime(toUInt64(ingest_window) * 60) + INTERVAL 2 DAY DELETE WHERE ingest_window != 0
SETTINGS index_granularity = 1024, non_replicated_deduplication_window = 1000;

-- Usage history per UTC quarter hour, kept indefinitely: every zone's offset
-- is a whole number of quarter hours, so its hours, days, weeks and months
-- are exact when read. A row with no meter counts a bucket's events
-- (requests, failed_requests of the failed ones); a meter cell's row counts
-- what they took of it under one price version in one pricing period
-- (requests, quantity, stated): a bucket's cost is priced when read. What
-- failed usage costs is charged from its grace windows (limit_usage). The invoker is not kept: reads by invoker read
-- raw usage. A customer's rows sort by UTC day, then by what they
-- count, then by bucket. A merchant purge deletes its rows.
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
    failed_requests SimpleAggregateFunction(sum, Int64),
    rolled_through SimpleAggregateFunction(max, UInt32),
    checked_through SimpleAggregateFunction(max, UInt32)
) ENGINE = AggregatingMergeTree
ORDER BY (ingest_window, merchant_id, customer_id, toDate(bucket_at), currency, event_type, meter, cell, price_id, period_starts_at, bucket_at)
TTL toDateTime(toUInt64(ingest_window) * 60) + INTERVAL 2 DAY DELETE WHERE ingest_window != 0
SETTINGS index_granularity = 1024, non_replicated_deduplication_window = 1000;

-- Units per limit window, summed exactly: an allowance's usage (limit_key
-- allowance:<key>) in each window of its usage period, or in each bucket of
-- a window its first use opens; a customer's failed usage in each of its
-- grace windows (grace:<currency>:<grace>:<seconds>:<window>, the grace in
-- force when it counted and the window's length); a delegated invoker's in
-- each of its cutoff windows (cutoff:<currency>:<window>:<invoker>). Rated
-- spend is priced from history when read. A finished cutoff window's units
-- go a day after it ends: only admission reads one, while it is current, and
-- the day covers clock skew and syncs in flight. An allowance's go 40 days
-- after it ends: balances read them until a fold burns them into the
-- customer's grant, which the fold job does minutes after the window closes.
-- A grace window's go 112 days after it ends, past the last posting that
-- charges what it holds beyond its grace. A window without an end (a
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
TTL toDateTime(ifNull(window_ends_at, window_starts_at)) + INTERVAL 1 DAY DELETE WHERE window_ends_at IS NOT NULL AND ingest_window = 0 AND startsWith(limit_key, 'cutoff:'),
    toDateTime(ifNull(window_ends_at, window_starts_at)) + INTERVAL 40 DAY DELETE WHERE window_ends_at IS NOT NULL AND ingest_window = 0 AND startsWith(limit_key, 'allowance:'),
    toDateTime(ifNull(window_ends_at, window_starts_at)) + INTERVAL 112 DAY DELETE WHERE window_ends_at IS NOT NULL AND ingest_window = 0 AND startsWith(limit_key, 'grace:'),
    toDateTime(ifNull(window_ends_at, window_starts_at)) + INTERVAL 180 DAY DELETE WHERE window_ends_at IS NOT NULL AND ingest_window = 0 AND startsWith(limit_key, 'charge:'),
    toDateTime(toUInt64(ingest_window) * 60) + INTERVAL 2 DAY DELETE WHERE ingest_window != 0
SETTINGS index_granularity = 1024, non_replicated_deduplication_window = 1000;
