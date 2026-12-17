//go:build integration

package critical_test

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jonboulle/clockwork"
	"github.com/open-rails/openrails/internal/db"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/stretchr/testify/require"
)

type fleetState struct {
	riverClock    rivertype.TimeGenerator
	businessClock clockwork.Clock
	database      *db.Pool
}

var engineFleets sync.Map // *river.Client[pgx.Tx] → fleetState

// riverNow is fleet's River reading; the wall for a fleet on River's own.
func riverNow(fleet *river.Client[pgx.Tx]) time.Time {
	if entry, ok := engineFleets.Load(fleet); ok {
		if clock := entry.(fleetState).riverClock; clock != nil {
			return clock.Now()
		}
	}
	return time.Now()
}

// operationReleases reports released work still to run and whether it has
// future slots. A new hold or a retry on business time ends the current run.
// Pass a nil merchant to check the entire fleet.
func operationReleases(ctx context.Context, database *db.Pool, businessNow time.Time, merchantID *uuid.UUID) (pending, futureSlots bool, err error) {
	err = database.QueryRow(ctx, `
		SELECT count(*) > 0, coalesce(bool_or(dispatch_at > now()), false)
		FROM billing.actions
		WHERE dispatch_at IS NOT NULL AND blocked_by IS NULL
		  AND ($2::uuid IS NULL OR merchant_id = $2)
		  AND (status = 'in_flight' OR
		       (status IN ('pending', 'failed_retryable', 'unknown_needs_verify')
		        AND (dispatch_at > now() OR next_attempt_at <= $1)))`,
		businessNow, merchantID).Scan(&pending, &futureSlots)
	return pending, futureSlots, err
}

// waitForOperationSlots brings direct runners to the same dispatch boundary
// as a fleet. The caller runs the actions after their slots open.
func waitForOperationSlots(t *testing.T, database *db.Pool, clock clockwork.Clock, merchantID uuid.UUID) {
	t.Helper()
	eventually(t, func() bool {
		_, futureSlots, err := operationReleases(t.Context(), database, clock.Now(), &merchantID)
		require.NoError(t, err)
		return !futureSlots
	}, 20*time.Second, 20*time.Millisecond, "released actions reach their dispatch slots")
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
