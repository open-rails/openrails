-- The rollup job deletes only checked contributions. MODIFY TTL is safe
-- to repeat if a deployment stops before recording this migration.
ALTER TABLE {database}.usage_periods MODIFY TTL
    toDateTime(toUInt64(ingest_window) * 60) DELETE WHERE false
SETTINGS materialize_ttl_after_modify = 0;

ALTER TABLE {database}.usage_history MODIFY TTL
    toDateTime(toUInt64(ingest_window) * 60) DELETE WHERE false
SETTINGS materialize_ttl_after_modify = 0;

ALTER TABLE {database}.limit_usage MODIFY TTL
    toDateTime(ifNull(window_ends_at, window_starts_at)) + INTERVAL 40 DAY DELETE WHERE window_ends_at IS NOT NULL AND ingest_window = 0 AND startsWith(limit_key, 'allowance:'),
    toDateTime(ifNull(window_ends_at, window_starts_at)) + INTERVAL 180 DAY DELETE WHERE window_ends_at IS NOT NULL AND ingest_window = 0 AND startsWith(limit_key, 'charge:'),
    toDateTime(ifNull(window_ends_at, window_starts_at)) + INTERVAL 40 DAY DELETE WHERE window_ends_at IS NOT NULL AND ingest_window = 0 AND startsWith(limit_key, 'credit:')
SETTINGS materialize_ttl_after_modify = 0;
