-- Usage, the first event family. Intake inserts into usage_intake, which
-- stores nothing: its views write the raw event and every rollup. Every key
-- leads with merchant_id. Times are UTC microseconds.
--
-- An insert carries a deduplication token, and every table keeps the tokens
-- of its last 100,000 inserts (7 days at most when replicated): a resent
-- insert, or one retried after it failed part way through the views, adds to
-- each table once. Open refuses a table without that window
-- (eventstore.DedupWindow). The rollups sum and keep no event id, so this is
-- what counts each event once in them.

CREATE TABLE IF NOT EXISTS {database}.usage_intake (
    merchant_id UUID,
    event_id UUID,
    customer_id UUID,
    currency LowCardinality(String),
    event_type LowCardinality(String),
    invoker String,
    invoker_type LowCardinality(String),
    outcome Enum8('succeeded' = 1, 'failed' = 2),
    source LowCardinality(String),
    source_id String,
    stream_id UUID,
    n UInt64,
    occurred_at DateTime64(6, 'UTC'),
    admitted_at DateTime64(6, 'UTC'),
    ingested_at DateTime64(6, 'UTC'),
    period_starts_at DateTime64(6, 'UTC'),
    dimensions Map(LowCardinality(String), Int64),
    metadata String,
    stated Nullable(Int64),
    charged Int64,
    forgiven Int64,
    charges Nested(meter LowCardinality(String), cell String, price_id UUID, quantity Int64, stated Int64, amount Int64, discount Int64),
    limits Nested(key String, window_starts_at DateTime64(6, 'UTC'), window_ends_at Nullable(DateTime64(6, 'UTC')), units Int64)
) ENGINE = Null;

-- Raw usage: what was reported, its identity (event_id: the merchant, usage
-- stream and number, or the request id) and its priced meter cells, each
-- under the price version that priced it, in its pricing period. Kept the
-- deployment's Config.ClickHouse.EventsKeptDays after ingestion (Open sets
-- the TTL; 7 days here), in whole days: usage dated back to the late window
-- still reaches the rollups, and reads by invoker reach back that far. A copy
-- that outlived the token window, and an erasure's redacted copy, collapse on
-- event_id at merge and FINAL. What varies per event compresses with ZSTD.
CREATE TABLE IF NOT EXISTS {database}.usage_events (
    merchant_id UUID,
    event_id UUID,
    customer_id UUID,
    currency LowCardinality(String),
    event_type LowCardinality(String),
    invoker String CODEC(ZSTD(1)),
    invoker_type LowCardinality(String),
    outcome Enum8('succeeded' = 1, 'failed' = 2),
    source LowCardinality(String),
    source_id String CODEC(ZSTD(1)),
    stream_id UUID CODEC(ZSTD(1)),
    n UInt64 CODEC(ZSTD(1)),
    occurred_at DateTime64(6, 'UTC') CODEC(ZSTD(1)),
    admitted_at DateTime64(6, 'UTC') CODEC(ZSTD(1)),
    ingested_at DateTime64(6, 'UTC') CODEC(ZSTD(1)),
    period_starts_at DateTime64(6, 'UTC'),
    dimensions Map(LowCardinality(String), Int64),
    metadata String CODEC(ZSTD(3)),
    redacted UInt8,
    stated Nullable(Int64),
    charged Int64,
    forgiven Int64,
    `charges.meter` Array(LowCardinality(String)),
    `charges.cell` Array(String),
    `charges.price_id` Array(UUID) CODEC(ZSTD(1)),
    `charges.quantity` Array(Int64),
    `charges.stated` Array(Int64),
    `charges.amount` Array(Int64) CODEC(ZSTD(1)),
    `charges.discount` Array(Int64) CODEC(ZSTD(1))
) ENGINE = ReplacingMergeTree(redacted)
PARTITION BY toDate(ingested_at)
ORDER BY (merchant_id, customer_id, event_id)
TTL toDateTime(ingested_at) + INTERVAL 7 DAY
SETTINGS ttl_only_drop_parts = 1, non_replicated_deduplication_window = 100000, replicated_deduplication_window = 100000,
    replicated_deduplication_window_seconds = 604800;

CREATE MATERIALIZED VIEW IF NOT EXISTS {database}.usage_events_mv TO {database}.usage_events AS
SELECT merchant_id, event_id, customer_id, currency, event_type, invoker, invoker_type, outcome, source, source_id, stream_id, n,
       occurred_at, admitted_at, ingested_at, period_starts_at, dimensions, metadata, toUInt8(empty(invoker) AND empty(metadata)) AS redacted,
       stated, charged, forgiven, charges.meter, charges.cell, charges.price_id, charges.quantity, charges.stated, charges.amount, charges.discount
FROM {database}.usage_intake;

-- Usage per pricing period, kept indefinitely: per customer, currency,
-- period, meter cell and price version, the quantity a posting prices
-- (stated, a dynamic price's amounts) and the requests that took it. A row
-- with no meter counts the period's events and its failed ones.
CREATE TABLE IF NOT EXISTS {database}.usage_periods (
    merchant_id UUID,
    customer_id UUID,
    currency LowCardinality(String),
    period_starts_at DateTime64(6, 'UTC'),
    meter LowCardinality(String),
    cell String,
    price_id UUID,
    quantity Int128,
    stated Int128,
    requests Int64,
    failed_requests Int64
) ENGINE = SummingMergeTree((quantity, stated, requests, failed_requests))
PARTITION BY toYYYYMM(period_starts_at)
ORDER BY (merchant_id, customer_id, currency, period_starts_at, meter, cell, price_id)
SETTINGS index_granularity = 1024, non_replicated_deduplication_window = 100000, replicated_deduplication_window = 100000,
    replicated_deduplication_window_seconds = 604800;

CREATE MATERIALIZED VIEW IF NOT EXISTS {database}.usage_periods_events_mv TO {database}.usage_periods AS
SELECT merchant_id, customer_id, currency, period_starts_at, '' AS meter, '' AS cell, toUUID('00000000-0000-0000-0000-000000000000') AS price_id,
       toInt128(0) AS quantity, toInt128(ifNull(stated, 0)) AS stated, toInt64(1) AS requests, toInt64(outcome = 'failed') AS failed_requests
FROM {database}.usage_intake;

CREATE MATERIALIZED VIEW IF NOT EXISTS {database}.usage_periods_charges_mv TO {database}.usage_periods AS
SELECT merchant_id, customer_id, currency, period_starts_at, charges.meter AS meter, charges.cell AS cell, charges.price_id AS price_id,
       toInt128(charges.quantity) AS quantity, toInt128(charges.stated) AS stated, toInt64(1) AS requests, toInt64(0) AS failed_requests
FROM {database}.usage_intake
ARRAY JOIN charges;

-- Usage history per UTC quarter hour, kept indefinitely: every zone's offset
-- is a whole number of quarter hours, so its hours, days, weeks and months
-- are exact when read. A row with no meter counts a bucket's events
-- (requests; failed_requests, failed_amount and forgiven of the failed
-- ones); a meter cell's row counts what they took of it under one price
-- version in one pricing period (requests, quantity, stated, amount at
-- intake's price and discount). The invoker is not kept: reads by invoker
-- read raw usage. A customer's rows sort by UTC day, then by what they
-- count, then by bucket. A merchant purge deletes its rows.
CREATE TABLE IF NOT EXISTS {database}.usage_history (
    merchant_id UUID,
    customer_id UUID,
    bucket_at DateTime('UTC'),
    currency LowCardinality(String),
    event_type LowCardinality(String),
    meter LowCardinality(String),
    cell String,
    price_id UUID,
    period_starts_at DateTime64(6, 'UTC'),
    requests Int64,
    quantity Int128,
    stated Int128,
    amount Int64,
    discount Int64,
    failed_requests Int64,
    failed_amount Int64,
    forgiven Int64
) ENGINE = SummingMergeTree((requests, quantity, stated, amount, discount, failed_requests, failed_amount, forgiven))
PARTITION BY toYYYYMM(bucket_at)
ORDER BY (merchant_id, customer_id, toDate(bucket_at), currency, event_type, meter, cell, price_id, period_starts_at, bucket_at)
SETTINGS index_granularity = 1024, non_replicated_deduplication_window = 100000, replicated_deduplication_window = 100000,
    replicated_deduplication_window_seconds = 604800;

CREATE MATERIALIZED VIEW IF NOT EXISTS {database}.usage_history_events_mv TO {database}.usage_history AS
SELECT merchant_id, customer_id, toStartOfFifteenMinutes(toDateTime(occurred_at, 'UTC')) AS bucket_at, currency, event_type, '' AS meter, '' AS cell,
       toUUID('00000000-0000-0000-0000-000000000000') AS price_id, period_starts_at, toInt64(1) AS requests, toInt128(0) AS quantity,
       toInt128(ifNull(stated, 0)) AS stated, toInt64(0) AS amount, toInt64(0) AS discount, toInt64(outcome = 'failed') AS failed_requests,
       charged AS failed_amount, forgiven
FROM {database}.usage_intake;

CREATE MATERIALIZED VIEW IF NOT EXISTS {database}.usage_history_charges_mv TO {database}.usage_history AS
SELECT merchant_id, customer_id, toStartOfFifteenMinutes(toDateTime(occurred_at, 'UTC')) AS bucket_at, currency, event_type, charges.meter AS meter,
       charges.cell AS cell, charges.price_id AS price_id, period_starts_at, toInt64(1) AS requests, toInt128(charges.quantity) AS quantity,
       toInt128(charges.stated) AS stated, charges.amount AS amount, charges.discount AS discount, toInt64(0) AS failed_requests,
       toInt64(0) AS failed_amount, toInt64(0) AS forgiven
FROM {database}.usage_intake
ARRAY JOIN charges;

-- Units per limit window (fixed, session, billing period, lifetime, a rolling
-- or rate limit's bucket, spend and failed-usage windows), summed exactly. A
-- finished window's units go a day after it ends: nothing reads a window once
-- it is over, and the day covers clock skew and syncs in flight. A window
-- without an end (a lifetime or rate limit) stays.
CREATE TABLE IF NOT EXISTS {database}.limit_usage (
    merchant_id UUID,
    customer_id UUID,
    limit_key String,
    window_starts_at DateTime64(6, 'UTC'),
    window_ends_at Nullable(DateTime64(6, 'UTC')),
    units Int128
) ENGINE = SummingMergeTree(units)
ORDER BY (merchant_id, customer_id, limit_key, window_starts_at)
TTL toDateTime(ifNull(window_ends_at, window_starts_at)) + INTERVAL 1 DAY DELETE WHERE window_ends_at IS NOT NULL
SETTINGS index_granularity = 1024, non_replicated_deduplication_window = 100000, replicated_deduplication_window = 100000,
    replicated_deduplication_window_seconds = 604800;

CREATE MATERIALIZED VIEW IF NOT EXISTS {database}.limit_usage_mv TO {database}.limit_usage AS
SELECT merchant_id, customer_id, limits.key AS limit_key, limits.window_starts_at AS window_starts_at,
       limits.window_ends_at AS window_ends_at, toInt128(limits.units) AS units
FROM {database}.usage_intake
ARRAY JOIN limits;
