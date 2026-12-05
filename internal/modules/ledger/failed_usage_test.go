package ledger

import (
	"math"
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

// A family of windows is charged and posted as one: what each window
// charges beyond its shorter windows may fall as they charge more, but the
// family's charge only grows, and only its growth is charged.
func TestGraceFamilies(t *testing.T) {
	day := time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC)
	hour := func(h int) graceID {
		return graceID{"hourly", day.Add(time.Duration(h) * time.Hour), day.Add(time.Duration(h+1) * time.Hour)}
	}
	daily := graceID{"daily", day, day.Add(24 * time.Hour)}
	family := func(u *customerUsage) failedFamily {
		t.Helper()
		f := u.failedFamilies()
		require.Len(t, f, 1)
		return f[0]
	}

	t.Run("an-hours-grace-lowered-after-its-day-posted", func(t *testing.T) {
		u := newCustomerUsage()
		for h := range 7 {
			u.failed.add(hour(h), 500, 300)
		}
		u.failed.add(daily, 1000, 2100)
		f := family(u)
		require.EqualValues(t, 1100, f.unposted)
		require.Equal(t, daily, f.root, "recorded on the day, which ends last") //openrails:testequal keys built from one UTC date, no zone or monotonic reading
		u.failedPosted[f.root] = f.unposted
		// The seventh hour forgives 100 now: it charges 201, the day 900
		// beyond it, and the family 1101.
		u.failed.add(hour(6), 100, 1)
		u.failed.add(daily, 1000, 1)
		require.EqualValues(t, 1, family(u).unposted)
	})

	t.Run("a-family-that-began-before-the-read-range-is-final", func(t *testing.T) {
		u := newCustomerUsage()
		// The day of 09:30's 200 and 10:30's 100, read once its hours have
		// ended before the read range: the day alone would charge 150.
		u.failed.add(daily, 150, 300)
		u.failedSince = day.Add(12 * time.Hour)
		require.Empty(t, u.failedFamilies())
		u.failedSince = day
		require.EqualValues(t, 150, family(u).unposted)
	})

	t.Run("a-position-whose-window-the-store-lost-still-counts", func(t *testing.T) {
		u := newCustomerUsage()
		u.failed.add(hour(9), 100, 200)
		u.failed.add(hour(10), 100, 100)
		u.failed[daily] = &graceWindow{grace: math.MaxInt64}
		u.failedPosted[daily] = 150
		f := family(u)
		require.EqualValues(t, 100, f.charge)
		require.Zero(t, f.unposted)
	})

	t.Run("a-straddlers-shorter-windows-are-placed-again", func(t *testing.T) {
		// A 90-minute window from 09:00 held 10:05's 400; the key went back to
		// an hour, whose window from 10:00 held 10:20's 50. Quarter hours held
		// each. The hour is left out, and its quarter hours lie in the 90
		// minutes: 390 and 40, the 90 minutes' 300 already inside them.
		q := func(m int) graceID {
			return graceID{"quarter", day.Add(10*time.Hour + time.Duration(m)*time.Minute), day.Add(10*time.Hour + time.Duration(m+15)*time.Minute)}
		}
		ninety := graceID{"hourly", day.Add(9 * time.Hour), day.Add(10*time.Hour + 30*time.Minute)}
		ten := hour(10)
		u := newCustomerUsage()
		u.failed.add(q(0), 10, 400)
		u.failed.add(ninety, 100, 400)
		require.EqualValues(t, 390, family(u).unposted)
		u.failedPosted[family(u).root] = 390
		u.failed.add(q(15), 10, 50)
		u.failed.add(ten, 100, 50)
		f := family(u)
		require.EqualValues(t, 430, f.charge)
		require.EqualValues(t, 40, f.unposted)
		require.Equal(t, map[graceID]int64{ten: 0}, f.straddled) //openrails:testequal keys built from one UTC date, no zone or monotonic reading
		require.Zero(t, f.uncharged)
		require.Len(t, f.windows, 4)
	})

	t.Run("a-window-holding-left-out-windows-counts-each-once", func(t *testing.T) {
		// A day holds a left-out 90 minutes and, inside it, a left-out quarter
		// hour of its own: the day does not count the quarter's units twice.
		ninety := graceID{"ninety", day.Add(9 * time.Hour), day.Add(10*time.Hour + 30*time.Minute)}
		quarter := graceID{"quarter", day.Add(10 * time.Hour), day.Add(10*time.Hour + 15*time.Minute)}
		g := graceWindows{ninety: {units: 300}, quarter: {units: 100}}
		require.EqualValues(t, 300, g.leftOut(daily, []graceID{quarter, ninety}))
		require.EqualValues(t, 100, g.leftOut(hour(10), []graceID{quarter, ninety}))
	})
}

// A grace window's failure posts an hour after the last of its windows
// ends, or its period's if sooner; other usage at its period's end.
func TestPostingDue(t *testing.T) {
	day := time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC)
	month := day.AddDate(0, 1, -1)
	hourEnd, dayEnd := day.Add(10*time.Hour), day.Add(24*time.Hour)
	failed := eventstore.UsageEvent{PeriodEndsAt: month, Limits: []eventstore.UsageLimit{
		{Key: eventstore.GraceKey("USD", 100, time.Hour, "hourly"), WindowEndsAt: &hourEnd},
		{Key: eventstore.GraceKey("USD", 150, 24*time.Hour, "daily"), WindowEndsAt: &dayEnd},
		{Key: eventstore.CutoffKey("USD", "hourly", "agent"), WindowEndsAt: &hourEnd}}}
	require.True(t, postingDue(failed).Equal(dayEnd.Add(UsageInvoiceGrace)))
	failed.PeriodEndsAt = day.Add(12 * time.Hour)
	require.True(t, postingDue(failed).Equal(day.Add(13*time.Hour)), "the period ends first")
	priced := eventstore.UsageEvent{PeriodEndsAt: month}
	require.True(t, postingDue(priced).Equal(month.Add(UsageInvoiceGrace)))
}

// A family that began before the read range with a charge no posting took
// is final: nothing posts it, and it is reported.
func TestFinalFamilies(t *testing.T) {
	day := time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC)
	hour := graceID{"hourly", day.Add(11 * time.Hour), day.Add(12 * time.Hour)}
	u := newCustomerUsage()
	u.failed.add(hour, 100, 400)
	u.failedSince = day.Add(11*time.Hour + 30*time.Minute)
	require.Empty(t, u.failedFamilies())
	final := u.finalFamilies()
	require.Len(t, final, 1)
	require.EqualValues(t, 300, final[0].unposted)
	u.failedPosted[hour] = 300
	require.Empty(t, u.finalFamilies(), "posted in time")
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
