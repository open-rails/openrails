package reconcile

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/rails"
	"github.com/open-rails/openrails/internal/retry"
)

type stubCredRefusedBackoffErr struct {
	until time.Time
}

func (e stubCredRefusedBackoffErr) Error() string            { return "credentials refused with backoff" }
func (e stubCredRefusedBackoffErr) BackoffUntil() time.Time  { return e.until }
func (e stubCredRefusedBackoffErr) CredentialsRefused() bool { return true }

type stubPacingOnlyBackoffErr struct {
	until time.Time
}

func (e stubPacingOnlyBackoffErr) Error() string           { return "pacing backoff" }
func (e stubPacingOnlyBackoffErr) BackoffUntil() time.Time { return e.until }

type stubPacedWaitErr struct {
	wait time.Duration
}

func (e stubPacedWaitErr) Error() string            { return "paced wait" }
func (e stubPacedWaitErr) PacedWait() time.Duration { return e.wait }

func TestIsCredentialsRefusedAndHistoryReadOutcome(t *testing.T) {
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)

	t.Run("credentials-refused backoff returns error instead of snoozing", func(t *testing.T) {
		err := fmt.Errorf("history read: %w", stubCredRefusedBackoffErr{until: now.Add(time.Hour)})
		require.True(t, IsCredentialsRefused(err))
		wait, got := historyReadOutcome(0, err, now)
		require.Zero(t, wait)
		require.ErrorIs(t, got, err)
	})

	t.Run("rails.ErrKeyRefused matches IsCredentialsRefused", func(t *testing.T) {
		err := fmt.Errorf("stripe read: %w", rails.ErrKeyRefused)
		require.True(t, IsCredentialsRefused(err))
		wait, got := historyReadOutcome(0, err, now)
		require.Zero(t, wait)
		require.ErrorIs(t, got, rails.ErrKeyRefused)
	})

	t.Run("non-auth pacing backoff still returns snooze duration", func(t *testing.T) {
		err := fmt.Errorf("history read: %w", stubPacingOnlyBackoffErr{until: now.Add(30 * time.Minute)})
		require.False(t, IsCredentialsRefused(err))
		wait, got := historyReadOutcome(0, err, now)
		require.NoError(t, got)
		require.Equal(t, 30*time.Minute, wait)
	})

	t.Run("past pacing backoff clamps to 1s", func(t *testing.T) {
		err := stubPacingOnlyBackoffErr{until: now.Add(-10 * time.Second)}
		wait, got := historyReadOutcome(0, err, now)
		require.NoError(t, got)
		require.Equal(t, time.Second, wait)
	})

	t.Run("paced-wait-only error returns snooze duration", func(t *testing.T) {
		err := fmt.Errorf("history read: %w", stubPacedWaitErr{wait: 45 * time.Minute})
		wait, got := historyReadOutcome(0, err, now)
		require.NoError(t, got)
		require.Equal(t, 45*time.Minute, wait)
	})

	t.Run("plain error passes through", func(t *testing.T) {
		plain := errors.New("temporary outage")
		wait, got := historyReadOutcome(time.Minute, plain, now)
		require.Equal(t, time.Minute, wait)
		require.ErrorIs(t, got, plain)
	})
}

func TestShouldRecordHistoryFailure(t *testing.T) {
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)

	require.False(t, shouldRecordHistoryFailure(nil))
	require.False(t, shouldRecordHistoryFailure(context.Canceled))
	require.False(t, shouldRecordHistoryFailure(fmt.Errorf("wrapped: %w", context.Canceled)))
	require.False(t, shouldRecordHistoryFailure(stubPacingOnlyBackoffErr{until: now.Add(time.Hour)}))
	require.False(t, shouldRecordHistoryFailure(stubPacedWaitErr{wait: time.Hour}))

	require.True(t, shouldRecordHistoryFailure(stubCredRefusedBackoffErr{until: now.Add(time.Hour)}),
		"credentials refusal carrying BackoffUntil must still be recorded")
	require.True(t, shouldRecordHistoryFailure(fmt.Errorf("ccbill history: %w", rails.ErrKeyRefused)))
	require.True(t, shouldRecordHistoryFailure(fmt.Errorf("ccbill datalink temporarily unavailable: maintenance: %w", retry.ErrUnavailable)),
		"maintenance/transient errors must be recorded on psp_sync_state until a window succeeds")
	require.True(t, shouldRecordHistoryFailure(errors.New("ccbill api returned an error payload: Error: invalid clientAccnum")))
}

func TestHistoryStepProgressed(t *testing.T) {
	t1 := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	t2 := t1.Add(-24 * time.Hour)

	require.True(t, historyStepProgressed(t1, true, t1, true, 0), "wait==0 signals finished history")
	require.True(t, historyStepProgressed(time.Time{}, false, t1, true, time.Hour), "first window recorded cursor")
	require.True(t, historyStepProgressed(t1, true, t2, true, time.Hour), "cursor advanced backward")
	require.False(t, historyStepProgressed(t1, true, t1, true, time.Hour), "unchanged cursor with wait>0 indicates pacing skip")
	require.False(t, historyStepProgressed(time.Time{}, false, time.Time{}, false, time.Hour), "missing cursor with wait>0 indicates pacing skip")
}

func TestFinalizeReadQueuedOutcomeCredentialsRefusedDoesNotSnooze(t *testing.T) {
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)

	t.Run("credentials refusal error returns error and nil wait", func(t *testing.T) {
		until := now.Add(time.Hour)
		err := stubCredRefusedBackoffErr{until: until}
		wait, got := finalizeReadQueuedOutcome(&until, nil, err, now)
		require.Nil(t, wait, "credentials refusal must not return a snooze duration")
		require.ErrorIs(t, got, err)
		require.True(t, IsCredentialsRefused(got))
	})

	t.Run("pacing-only backoff still returns snooze duration", func(t *testing.T) {
		until := time.Now().Add(10 * time.Minute)
		wait, got := finalizeReadQueuedOutcome(&until, nil, nil, now)
		require.NoError(t, got)
		require.NotNil(t, wait)
		require.GreaterOrEqual(t, *wait, time.Second)
	})
}

func TestCCBillSchedulePeriodStartReturnsZeroWhenUnknown(t *testing.T) {
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	next := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	oldStart := time.Date(2024, 5, 1, 0, 0, 0, 0, time.UTC)

	t.Run("returns zero instead of now when no deterministic signal exists", func(t *testing.T) {
		sub := &models.Subscription{StartedAt: &oldStart}
		got := ccbillSchedulePeriodStart(sub, billingCycle{}, nil, nil, next, now)
		require.True(t, got.IsZero(), "must return zero instead of fabricating now, got %s", got)
	})

	t.Run("returns zero when subscription has no started_at and unknown cycle", func(t *testing.T) {
		got := ccbillSchedulePeriodStart(&models.Subscription{}, billingCycle{}, nil, nil, next, now)
		require.True(t, got.IsZero(), "got %s", got)
	})

	t.Run("uses cycle backoff when cycle is known", func(t *testing.T) {
		sub := &models.Subscription{StartedAt: &oldStart}
		got := ccbillSchedulePeriodStart(sub, billingCycle{months: 1}, nil, nil, next, now)
		require.True(t, got.Equal(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)), "got %s", got)
	})

	t.Run("uses approved charge when present", func(t *testing.T) {
		approved := time.Date(2026, 12, 2, 15, 30, 0, 0, time.UTC)
		sub := &models.Subscription{StartedAt: &oldStart}
		got := ccbillSchedulePeriodStart(sub, billingCycle{}, &approved, nil, next, now)
		require.True(t, got.Equal(approved), "got %s", got)
	})

	t.Run("uses lastBilled when cycle is unknown", func(t *testing.T) {
		lastBilled := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
		sub := &models.Subscription{StartedAt: &oldStart}
		got := ccbillSchedulePeriodStart(sub, billingCycle{}, nil, &lastBilled, next, now)
		require.True(t, got.Equal(lastBilled), "got %s", got)
	})

	t.Run("uses recent StartedAt within 366 days", func(t *testing.T) {
		recentStart := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
		sub := &models.Subscription{StartedAt: &recentStart}
		got := ccbillSchedulePeriodStart(sub, billingCycle{}, nil, nil, next, now)
		require.True(t, got.Equal(recentStart), "got %s", got)
	})
}
