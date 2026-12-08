package incidents

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestEffectiveCancelAt(t *testing.T) {
	t0 := time.Date(2024, time.June, 1, 0, 0, 0, 0, time.UTC)
	started := time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC)
	canceled := time.Date(2026, time.March, 1, 0, 0, 0, 0, time.UTC)
	ended := time.Date(2026, time.March, 15, 0, 0, 0, 0, time.UTC)

	t.Run("normal canceled subscription uses canceled_at", func(t *testing.T) {
		got := EffectiveCancelAt(true, &started, &canceled, &ended)
		require.NotNil(t, got)
		require.True(t, got.Equal(canceled))
		require.NotNil(t, ValidCanceledAt(&started, &canceled))
	})

	t.Run("dirty canceled_at before started_at falls back to ended_at", func(t *testing.T) {
		got := EffectiveCancelAt(true, &started, &t0, &ended)
		require.NotNil(t, got)
		require.True(t, got.Equal(ended))
		require.Nil(t, ValidCanceledAt(&started, &t0))
	})

	t.Run("dirty canceled_at without valid ended_at returns nil", func(t *testing.T) {
		require.Nil(t, EffectiveCancelAt(true, &started, &t0, nil))
		require.Nil(t, EffectiveCancelAt(true, &started, &t0, &t0))
		require.Nil(t, EffectiveCancelAt(false, &started, &t0, &ended))
	})

	t.Run("undated canceled subscription falls back to ended_at", func(t *testing.T) {
		got := EffectiveCancelAt(true, &started, nil, &ended)
		require.NotNil(t, got)
		require.True(t, got.Equal(ended))
	})

	t.Run("cancel_at_period_end active subscription keeps valid canceled_at", func(t *testing.T) {
		got := EffectiveCancelAt(false, &started, &canceled, nil)
		require.NotNil(t, got)
		require.True(t, got.Equal(canceled))
	})
}

func TestWithinRefundWindow(t *testing.T) {
	now := time.Date(2026, time.October, 10, 12, 0, 0, 0, time.UTC)

	require.True(t, WithinRefundWindow(now.Add(-time.Hour), now))
	require.True(t, WithinRefundWindow(now.Add(-ChargeAfterCancelWindow), now))
	require.False(t, WithinRefundWindow(now.Add(-ChargeAfterCancelWindow-time.Second), now))
	require.False(t, WithinRefundWindow(now.Add(-365*24*time.Hour), now))
	require.True(t, WithinRefundWindow(now.Add(5*time.Minute), now))
	require.True(t, WithinRefundWindow(now.Add(-400*24*time.Hour), time.Time{}))
}

func TestChargeAfterCancelAction(t *testing.T) {
	chargedAt := time.Date(2026, time.October, 1, 14, 30, 0, 0, time.UTC)
	canceledAt := time.Date(2026, time.October, 1, 13, 12, 0, 0, time.UTC)

	got := ChargeAfterCancelAction(23_000_000, "USD", chargedAt, &canceledAt, "user", nil)
	require.Contains(t, got, "23.00 USD")
	require.Contains(t, got, "Oct 1, 2026")
	require.Contains(t, got, "(user)")
	require.Contains(t, got, "Refund this charge")

	active := true
	activeMsg := ChargeAfterCancelAction(23_000_000, "USD", chargedAt, &canceledAt, "user", &active)
	require.Contains(t, activeMsg, "Provider schedule is still active")
	require.Contains(t, activeMsg, "cancel schedule")

	stopped := false
	stoppedMsg := ChargeAfterCancelAction(23_000_000, "USD", chargedAt, &canceledAt, "user", &stopped)
	require.Contains(t, stoppedMsg, "Provider schedule is stopped")

	noDate := ChargeAfterCancelAction(10_000_000, "EUR", chargedAt, nil, "", nil)
	require.Contains(t, noDate, "10.00 EUR")
	require.NotContains(t, noDate, "()")
}
