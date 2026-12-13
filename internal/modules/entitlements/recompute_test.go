package entitlements

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestRenewalGraceDuration(t *testing.T) {
	tests := []struct {
		name   string
		period time.Duration
		want   time.Duration
	}{
		{name: "unknown zero defaults to 24h cap", period: 0, want: 24 * time.Hour},
		{name: "negative defaults to 24h cap", period: -time.Hour, want: 24 * time.Hour},
		{name: "1h period floors at 2h", period: time.Hour, want: 2 * time.Hour},
		{name: "1d period is 10 percent (2h24m)", period: 24 * time.Hour, want: 2*time.Hour + 24*time.Minute},
		{name: "7d period is 10 percent (16h48m)", period: 7 * 24 * time.Hour, want: 16*time.Hour + 48*time.Minute},
		{name: "30d period caps at 24h", period: 30 * 24 * time.Hour, want: 24 * time.Hour},
		{name: "365d period caps at 24h", period: 365 * 24 * time.Hour, want: 24 * time.Hour},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, RenewalGraceDuration(tc.period))
		})
	}
}

func TestStackDurationPurchases(t *testing.T) {
	t0 := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	d30 := 30 * 24 * time.Hour

	items := []purchaseStackItem{
		{idx: 0, anchor: t0, sourceID: "pay-1", duration: d30},
		{idx: 1, anchor: t0.Add(10 * 24 * time.Hour), sourceID: "pay-2", duration: d30},
		{idx: 2, anchor: t0.Add(90 * 24 * time.Hour), sourceID: "pay-3", duration: d30},
	}

	t.Run("stacks overlapping purchases back-to-back and starts disjoint purchase at anchor", func(t *testing.T) {
		slots := stackDurationPurchases(items, nil)
		require.Len(t, slots, 3)

		require.True(t, slots[0].start.Equal(t0))
		require.True(t, slots[0].end.Equal(t0.Add(d30)))

		require.True(t, slots[1].start.Equal(t0.Add(d30)))
		require.True(t, slots[1].end.Equal(t0.Add(2*d30)))

		require.True(t, slots[2].start.Equal(t0.Add(90*24*time.Hour)))
		require.True(t, slots[2].end.Equal(t0.Add(120*24*time.Hour)))
	})

	t.Run("stacks after an existing subscription paid span", func(t *testing.T) {
		nonPurchase := []paidSpan{{start: t0, end: t0.Add(45 * 24 * time.Hour)}}
		slots := stackDurationPurchases(items[:1], nonPurchase)
		require.Len(t, slots, 1)
		require.True(t, slots[0].start.Equal(t0.Add(45*24*time.Hour)))
		require.True(t, slots[0].end.Equal(t0.Add(75*24*time.Hour)))
	})
}
