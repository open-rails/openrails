-- Extend usage_events_by_id to a >=35-day (40-day) merchant-wide deduplication
-- index carrying each event's outcome and refusal code so StoredSince and
-- rollup anti-joins deduplicate across the full 35-day usage ingest window
-- even after usage_events drops its 7-day raw partitions. Existing partitions
-- in usage_events_by_id stay intact in place.
ALTER TABLE {database}.usage_events_by_id
ADD COLUMN IF NOT EXISTS outcome Enum8('succeeded' = 1, 'refused' = 3) DEFAULT 'succeeded';

ALTER TABLE {database}.usage_events_by_id
ADD COLUMN IF NOT EXISTS refusal LowCardinality(String) DEFAULT '';

ALTER TABLE {database}.usage_events_by_id
MODIFY TTL toDateTime(ingested_at) + INTERVAL 40 DAY;

DROP VIEW IF EXISTS {database}.usage_events_by_id_mv SYNC;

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

-- Backfill any live usage_events rows missing from usage_events_by_id (such as
-- writes during the view swap) and replace pre-migration refused rows whose
-- outcome defaulted to 'succeeded' with their recorded refusal code.
INSERT INTO {database}.usage_events_by_id (merchant_id, event_id, customer_id, ingested_at, outcome, refusal)
SELECT
    merchant_id,
    event_id,
    customer_id,
    ingested_at,
    outcome,
    refusal
FROM {database}.usage_events
WHERE erased = 0
  AND (merchant_id, customer_id, event_id, ingested_at) NOT IN (
      SELECT merchant_id, customer_id, event_id, ingested_at
      FROM {database}.usage_events_by_id
  );

ALTER TABLE {database}.usage_events_by_id
DELETE WHERE outcome = 'succeeded'
  AND (merchant_id, customer_id, event_id, ingested_at) IN (
      SELECT merchant_id, customer_id, event_id, ingested_at
      FROM {database}.usage_events
      WHERE outcome = 'refused' AND erased = 0
  )
SETTINGS mutations_sync = 2;

INSERT INTO {database}.usage_events_by_id (merchant_id, event_id, customer_id, ingested_at, outcome, refusal)
SELECT
    merchant_id,
    event_id,
    customer_id,
    ingested_at,
    outcome,
    refusal
FROM {database}.usage_events
WHERE outcome = 'refused'
  AND erased = 0
  AND (merchant_id, customer_id, event_id, ingested_at) NOT IN (
      SELECT merchant_id, customer_id, event_id, ingested_at
      FROM {database}.usage_events_by_id
      WHERE outcome = 'refused'
  );
