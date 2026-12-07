package reconcile

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/internal/rails"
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

	t.Run("plain error passes through", func(t *testing.T) {
		plain := errors.New("temporary outage")
		wait, got := historyReadOutcome(time.Minute, plain, now)
		require.Equal(t, time.Minute, wait)
		require.ErrorIs(t, got, plain)
	})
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
