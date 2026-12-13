package nmi

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/internal/db/models"
)

func TestDelayedStartOrigin(t *testing.T) {
	now := time.Date(2026, 12, 13, 0, 37, 12, 0, time.UTC)

	t.Run("30_day_cadence_subtracts_one_cycle", func(t *testing.T) {
		startDate := time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)
		got := delayedStartOrigin(startDate, 30, 0, nil, now)
		want := time.Date(2026, 11, 14, 0, 0, 0, 0, time.UTC)
		require.True(t, got.Equal(want), "got %s want %s", got, want)
	})

	t.Run("monthly_cadence_subtracts_one_month", func(t *testing.T) {
		startDate := time.Date(2027, 1, 10, 0, 0, 0, 0, time.UTC)
		got := delayedStartOrigin(startDate, 0, 1, nil, now)
		want := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
		require.True(t, got.Equal(want), "got %s want %s", got, want)
	})

	t.Run("falls_back_to_price_cadence_when_plan_missing", func(t *testing.T) {
		h := 720
		price := &models.Price{BillingIntervalHours: &h}
		startDate := time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)
		got := delayedStartOrigin(startDate, 0, 0, price, now)
		want := time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)
		require.True(t, got.Equal(want), "got %s want %s", got, want)
	})

	t.Run("clamps_to_now_when_one_cycle_before_is_still_future", func(t *testing.T) {
		startDate := time.Date(2027, 2, 1, 0, 0, 0, 0, time.UTC)
		got := delayedStartOrigin(startDate, 30, 0, nil, now)
		require.True(t, got.Equal(now), "got %s want %s", got, now)
	})

	t.Run("clamps_to_now_when_cadence_unknown", func(t *testing.T) {
		startDate := time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)
		got := delayedStartOrigin(startDate, 0, 0, nil, now)
		require.True(t, got.Equal(now), "got %s want %s", got, now)
	})
}
