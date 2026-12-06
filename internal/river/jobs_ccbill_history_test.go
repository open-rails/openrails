package riverjobs

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/stretchr/testify/require"

	ccbillint "github.com/open-rails/openrails/internal/integrations/ccbill"
)

func TestCCBillHistoryOutcomeSnoozesOnBackoffUntil(t *testing.T) {
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	mid, psp := uuid.New(), uuid.New()

	t.Run("wrapped AuthLockoutError snoozes instead of burning River retries", func(t *testing.T) {
		lockout := &ccbillint.AuthLockoutError{
			Until: now.Add(time.Hour),
			Wait:  time.Hour,
			Cause: ccbillint.ErrDataLinkAuth,
		}
		wrapped := fmt.Errorf("ccbill history [2026-12-05T12:00:00Z, 2026-12-06T12:00:00Z): %w", lockout)

		got := ccbillHistoryOutcome(mid, psp, 0, wrapped, now)
		var snooze *river.JobSnoozeError
		require.True(t, errors.As(got, &snooze), "expected JobSnoozeError, got %T: %v", got, got)
		require.Equal(t, time.Hour, snooze.Duration)
	})

	t.Run("past BackoffUntil clamps snooze to at least one second", func(t *testing.T) {
		lockout := &ccbillint.AuthLockoutError{Until: now.Add(-5 * time.Second)}
		got := ccbillHistoryOutcome(mid, psp, 0, lockout, now)
		var snooze *river.JobSnoozeError
		require.True(t, errors.As(got, &snooze))
		require.Equal(t, time.Second, snooze.Duration)
	})

	t.Run("non-backoff error returns wrapped error for normal retry", func(t *testing.T) {
		plain := errors.New("temporary network failure")
		got := ccbillHistoryOutcome(mid, psp, 0, plain, now)
		var snooze *river.JobSnoozeError
		require.False(t, errors.As(got, &snooze))
		require.ErrorIs(t, got, plain)
	})

	t.Run("positive wait snoozes and zero wait completes", func(t *testing.T) {
		got := ccbillHistoryOutcome(mid, psp, 15*time.Minute, nil, now)
		var snooze *river.JobSnoozeError
		require.True(t, errors.As(got, &snooze))
		require.Equal(t, 15*time.Minute, snooze.Duration)

		require.NoError(t, ccbillHistoryOutcome(mid, psp, 0, nil, now))
	})
}
