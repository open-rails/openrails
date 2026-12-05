-- Failed usage is no longer counted: failed events, the invoker's type, the
-- rollups' failed requests, and the grace and delegated-invoker cutoff
-- windows go. Failed events are deleted first, so converting outcome meets
-- none; the delete names failed by its number, which stays valid once the
-- name is gone, so every statement may run again after a partial run.
ALTER TABLE {database}.usage_events DELETE WHERE CAST(outcome, 'Int8') = 2 SETTINGS mutations_sync = 2;
ALTER TABLE {database}.usage_events MODIFY COLUMN outcome Enum8('succeeded' = 1, 'refused' = 3);
ALTER TABLE {database}.usage_events DROP COLUMN IF EXISTS invoker_type;
ALTER TABLE {database}.usage_periods DROP COLUMN IF EXISTS failed_requests;
ALTER TABLE {database}.usage_history DROP COLUMN IF EXISTS failed_requests;

-- No TTL rule keeps grace and cutoff windows' units once theirs go. The new
-- rules reach existing parts as they merge, not by rewriting them now.
ALTER TABLE {database}.limit_usage DELETE WHERE startsWith(limit_key, 'grace:') OR startsWith(limit_key, 'cutoff:') SETTINGS mutations_sync = 2;
ALTER TABLE {database}.limit_usage MODIFY TTL toDateTime(ifNull(window_ends_at, window_starts_at)) + INTERVAL 40 DAY DELETE WHERE window_ends_at IS NOT NULL AND ingest_window = 0 AND startsWith(limit_key, 'allowance:'),
    toDateTime(ifNull(window_ends_at, window_starts_at)) + INTERVAL 180 DAY DELETE WHERE window_ends_at IS NOT NULL AND ingest_window = 0 AND startsWith(limit_key, 'charge:'),
    toDateTime(toUInt64(ingest_window) * 60) + INTERVAL 2 DAY DELETE WHERE ingest_window != 0
SETTINGS materialize_ttl_after_modify = 0;
