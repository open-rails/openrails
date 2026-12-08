package reconcile

import (
	"testing"
	"time"

	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/stretchr/testify/require"
)

func TestChargedAfterCancelGuards(t *testing.T) {
	now := time.Date(2026, time.October, 10, 12, 0, 0, 0, time.UTC)
	dirtyCanceled := time.Date(2024, time.May, 1, 0, 0, 0, 0, time.UTC)
	started := time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC)
	ended := time.Date(2026, time.September, 1, 0, 0, 0, 0, time.UTC)
	normalCharge := time.Date(2026, time.August, 15, 0, 0, 0, 0, time.UTC)
	lateCharge := time.Date(2026, time.October, 1, 0, 0, 0, 0, time.UTC)
	ancientCharge := now.Add(-incidents.ChargeAfterCancelWindow - 24*time.Hour)

	t.Run("recent charge after valid cancel is flagged", func(t *testing.T) {
		require.True(t, chargedAfterCancel(string(models.StatusCanceled), false, string(models.CancelTypeUser), &started, &ended, &ended, lateCharge, now))
	})

	t.Run("charge older than 180d actionable window is ignored", func(t *testing.T) {
		oldCancel := ancientCharge.Add(-24 * time.Hour)
		oldStart := oldCancel.Add(-30 * 24 * time.Hour)
		require.False(t, chargedAfterCancel(string(models.StatusCanceled), false, string(models.CancelTypeUser), &oldStart, &oldCancel, &oldCancel, ancientCharge, now))
	})

	t.Run("dirty canceled_at before started_at ignores canceled_at and falls back to ended_at", func(t *testing.T) {
		require.False(t, chargedAfterCancel(string(models.StatusCanceled), false, string(models.CancelTypeUser), &started, &dirtyCanceled, &ended, normalCharge, now))
		require.True(t, chargedAfterCancel(string(models.StatusCanceled), false, string(models.CancelTypeUser), &started, &dirtyCanceled, &ended, lateCharge, now))
		require.False(t, chargedAfterCancel(string(models.StatusCanceled), false, string(models.CancelTypeUser), &started, &dirtyCanceled, nil, lateCharge, now))
	})

	t.Run("expired cancellation is never flagged", func(t *testing.T) {
		require.False(t, chargedAfterCancel(string(models.StatusCanceled), false, string(models.CancelTypeExpired), &started, &ended, &ended, lateCharge, now))
	})
}
