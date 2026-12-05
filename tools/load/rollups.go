package main

import (
	"context"
	"fmt"
	"time"
)

// The event store derives its rollups from usage_events by ingest window
// (minutes since the epoch), a window rolled up a minute after it ends.
// Window 0 of a rollup is its running total; merchant 0's row there is its
// mark, the last window rolled up.
const (
	runningTotal = "ingest_window = 0 AND merchant_id != toUUID('00000000-0000-0000-0000-000000000000')"
	rollupMark   = "ingest_window = 0 AND merchant_id = toUUID('00000000-0000-0000-0000-000000000000')"
	// rollupLimit is how long awaitRollups waits for the rollup job.
	rollupLimit = 20 * time.Minute
)

var rollupTables = []string{"usage_periods", "usage_history", "limit_usage"}

// awaitRollups waits, up to rollupLimit, until every rollup has rolled up the
// ingest window of the newest raw event, and returns how long that took.
func (e *env) awaitRollups(ctx context.Context, database string) (time.Duration, error) {
	start := time.Now()
	var last uint32
	if err := e.ch.QueryRow(ctx, "SELECT toUInt32(intDiv(toUnixTimestamp(max(ingested_at)), 60)) FROM `"+database+"`.usage_events").Scan(&last); err != nil {
		return 0, fmt.Errorf("newest ingest window: %w", err)
	}
	for {
		behind := ""
		for _, t := range rollupTables {
			var rolled uint32
			if err := e.ch.QueryRow(ctx, "SELECT toUInt32(max(rolled_through)) FROM `"+database+"`."+t+" WHERE "+rollupMark).Scan(&rolled); err != nil {
				return time.Since(start), fmt.Errorf("%s mark: %w", t, err)
			}
			if rolled < last {
				behind = fmt.Sprintf("%s rolled up through window %d, the newest event is in %d", t, rolled, last)
				break
			}
		}
		if behind == "" {
			return time.Since(start), nil
		}
		if time.Since(start) >= rollupLimit || ctx.Err() != nil {
			return time.Since(start), fmt.Errorf("%s", behind)
		}
		sleepCtx(ctx, 5*time.Second)
	}
}
