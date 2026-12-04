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
	window := func(key string, start time.Time, length time.Duration) graceID {
		return graceID{key, start, start.Add(length)}
	}
	hour := func(h int) graceID { return window("hourly", day.Add(time.Duration(h)*time.Hour), time.Hour) }
	daily := window("daily", day, 24*time.Hour)
	g := graceWindows{}

	// One kind: each window charges what it holds beyond its grace.
	g.add(hour(9), 100, 200)
	g.add(hour(10), 100, 100)
	require.Equal(t, map[graceID]int64{hour(9): 100, hour(10): 0}, g.charges().charged) //openrails:testequal keys built from one UTC date, no zone or monotonic reading

	// A day over them charges only what its hours did not: 300 less 150 is
	// 150, of which the hours charged 100.
	g.add(daily, 150, 300)
	require.Equal(t, map[graceID]int64{hour(9): 100, hour(10): 0, daily: 50}, g.charges().charged) //openrails:testequal keys built from one UTC date, no zone or monotonic reading

	// A grace raised within a window applies from the next: the smallest
	// counts, so the window's charge never falls.
	g.add(hour(9), 250, 10)
	require.EqualValues(t, 100, g[hour(9)].grace)
	require.EqualValues(t, 110, g.charges().charged[hour(9)])

	// An hour whose day was never counted stands alone.
	next := hour(24)
	g.add(next, 100, 130)
	require.EqualValues(t, 30, g.charges().charged[next])
}

func TestGraceWindowStraddlingAnEdit(t *testing.T) {
	day := time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC)
	ten := graceID{"hourly", day.Add(10 * time.Hour), day.Add(11 * time.Hour)}
	// The key's length became 90 minutes: its window from 09:00 overlaps
	// 10:00's hour without holding it.
	nine := graceID{"hourly", day.Add(9 * time.Hour), day.Add(10*time.Hour + 30*time.Minute)}
	daily := graceID{"daily", day, day.Add(24 * time.Hour)}
	g := graceWindows{}
	g.add(ten, 100, 400)
	g.add(nine, 100, 150)
	g.add(daily, 150, 550)
	c := g.charges()
	require.Equal(t, map[graceID]int64{ten: 300}, c.straddled, "the hour would charge 300") //openrails:testequal keys built from one UTC date, no zone or monotonic reading
	require.Zero(t, c.charged[ten], "and is left out")
	require.EqualValues(t, 50, c.charged[nine])
	// The day holds the hour's 400 too: it counts only the other 150, which
	// its 90 minutes already charged past its own grace.
	require.Zero(t, c.charged[daily])
}

func TestGraceKeys(t *testing.T) {
	key := eventstore.GraceKey("USD", 1_000_000, time.Hour, "per:hour")
	require.Equal(t, "grace:USD:1000000:3600:per:hour", key)
	currency, grace, window, ok := eventstore.ParseGraceKey(key)
	require.True(t, ok)
	require.Equal(t, "USD", currency)
	require.EqualValues(t, 1_000_000, grace)
	require.Equal(t, "per:hour", window, "a window's own key may hold a colon")
	_, _, _, ok = eventstore.ParseGraceKey(eventstore.CutoffKey("USD", "hourly", "agent"))
	require.False(t, ok)
	require.Greater(t, eventstore.GraceRowsKept, retention.UsageReadWindow, "the store keeps a grace window past the last posting that reads it")
}
