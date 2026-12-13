package nmi

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/internal/db/models"
)

func TestDeriveNMIPeriodStart(t *testing.T) {
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	nextBilling := time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)
	started := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	hours720 := 720
	price30d := &models.Price{BillingIntervalHours: &hours720}

	t.Run("prefers latest approved charge within one cycle", func(t *testing.T) {
		chargeAt := time.Date(2026, 11, 21, 8, 30, 0, 0, time.UTC)
		got := deriveNMIPeriodStart(&nextBilling, &chargeAt, &started, 30, 0, price30d, now)
		require.NotNil(t, got)
		require.True(t, got.Equal(chargeAt))
	})

	t.Run("ignores stale charge older than one cycle plus slack and falls back to cycle", func(t *testing.T) {
		staleCharge := time.Date(2026, 9, 15, 0, 0, 0, 0, time.UTC)
		want := time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)
		got := deriveNMIPeriodStart(&nextBilling, &staleCharge, &started, 30, 0, price30d, now)
		require.NotNil(t, got)
		require.True(t, got.Equal(want), "got %s want %s", got, want)
	})

	t.Run("clamps cycle start to started_at when later", func(t *testing.T) {
		recentStart := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
		got := deriveNMIPeriodStart(&nextBilling, nil, &recentStart, 30, 0, price30d, now)
		require.NotNil(t, got)
		require.True(t, got.Equal(recentStart))
	})

	t.Run("clamps future cycle start to now", func(t *testing.T) {
		farNext := time.Date(2027, 2, 20, 0, 0, 0, 0, time.UTC)
		got := deriveNMIPeriodStart(&farNext, nil, &started, 30, 0, price30d, now)
		require.NotNil(t, got)
		require.True(t, got.Equal(now))
	})

	t.Run("returns nil instead of inventing now when cadence and charges unknown", func(t *testing.T) {
		got := deriveNMIPeriodStart(&nextBilling, nil, &started, 0, 0, &models.Price{}, now)
		require.Nil(t, got)
	})

	t.Run("supports past_due schedule with NextBillingAt in the past", func(t *testing.T) {
		pastNext := time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC)
		want := time.Date(2026, 11, 5, 0, 0, 0, 0, time.UTC)
		got := deriveNMIPeriodStart(&pastNext, nil, &started, 0, 1, nil, now)
		require.NotNil(t, got)
		require.True(t, got.Equal(want), "got %s want %s", got, want)
	})
}
