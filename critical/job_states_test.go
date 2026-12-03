//go:build integration

package critical_test

import (
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
)

// riverClocks is each engine fleet's River clock: the business clock plus
// the real time since it moved, never before the wall.
var riverClocks sync.Map // *river.Client[pgx.Tx] → rivertype.TimeGenerator

// riverNow is fleet's River reading; the wall for a fleet on River's own.
func riverNow(fleet *river.Client[pgx.Tx]) time.Time {
	if clock, ok := riverClocks.Load(fleet); ok {
		return clock.(rivertype.TimeGenerator).Now()
	}
	return time.Now()
}

// River keeps a job snoozed for no longer than its scheduler's interval
// available with a later scheduled_at, not scheduled. A job waits when it is
// scheduled, retryable or available for later; JobRetry makes any of them
// workable now.
func jobWaits(fleet *river.Client[pgx.Tx], job *rivertype.JobRow) bool {
	switch job.State {
	case rivertype.JobStateScheduled, rivertype.JobStateRetryable:
		return true
	case rivertype.JobStateAvailable:
		return job.ScheduledAt.After(riverNow(fleet))
	}
	return false
}

// jobAsleep reports an available job waiting out a snooze, not queued to run.
// One due within a second is a retry about to run, so it is not asleep.
func jobAsleep(fleet *river.Client[pgx.Tx], job *rivertype.JobRow) bool {
	return job.State == rivertype.JobStateAvailable && job.ScheduledAt.Sub(riverNow(fleet)) > time.Second
}
