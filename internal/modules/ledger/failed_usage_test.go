package ledger

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/internal/eventstore"
	"github.com/open-rails/openrails/internal/retention"
)

func TestGraceWindowCharges(t *testing.T) {
	day := time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC)
	hour := func(h int) graceID { return graceID{"hourly", day.Add(time.Duration(h) * time.Hour)} }
	g := graceWindows{}
	add := func(id graceID, length time.Duration, grace, units int64) {
		g.add(id, id.start.Add(length), grace, units)
	}

	// One kind: each window charges what it holds beyond its grace.
	add(hour(9), time.Hour, 100, 200)
	add(hour(10), time.Hour, 100, 100)
	require.Equal(t, map[graceID]int64{hour(9): 100, hour(10): 0}, g.charges()) //openrails:testequal keys built from one UTC date, no zone or monotonic reading

	// A day over them charges only what its hours did not: 300 less 150 is
	// 150, of which the hours charged 100.
	add(graceID{"daily", day}, 24*time.Hour, 150, 300)
	require.Equal(t, map[graceID]int64{hour(9): 100, hour(10): 0, {"daily", day}: 50}, g.charges()) //openrails:testequal keys built from one UTC date, no zone or monotonic reading

	// A grace that changed within a window: the largest counts.
	add(hour(10), time.Hour, 120, 0)
	require.EqualValues(t, 120, g[hour(10)].grace)

	// An hour whose day was never counted stands alone.
	next := graceID{"hourly", day.AddDate(0, 0, 1)}
	add(next, time.Hour, 100, 130)
	require.EqualValues(t, 30, g.charges()[next])
}

func TestGraceKeys(t *testing.T) {
	key := eventstore.GraceKey("USD", 1_000_000, "per:hour")
	currency, grace, window, ok := eventstore.ParseGraceKey(key)
	require.True(t, ok)
	require.Equal(t, "USD", currency)
	require.EqualValues(t, 1_000_000, grace)
	require.Equal(t, "per:hour", window, "a window's own key may hold a colon")
	_, _, _, ok = eventstore.ParseGraceKey(eventstore.CutoffKey("USD", "hourly", "agent"))
	require.False(t, ok)
	require.Greater(t, eventstore.GraceRowsKept, retention.UsageReadWindow, "the store keeps a grace window past the last posting that reads it")
}
