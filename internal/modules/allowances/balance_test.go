package allowances

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/catalog"
)

// Refreshes are computed from the stored grant, the instant read and the
// event store's usage of each window since.
func TestSettleRefreshes(t *testing.T) {
	week := catalog.UsagePeriod{Kind: catalog.PeriodWeek}
	free := Definition{Key: "free", Meter: "votes", Amount: 1, UsagePeriod: week}
	premium := Definition{Key: "premium", Meter: "votes", Amount: 10, UsagePeriod: week}
	credits := Definition{Key: "credits", Meter: "ai", Amount: 10, UsagePeriod: week, Rollover: true, MaxBalance: 30}
	monday := time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)
	wednesday := monday.AddDate(0, 0, 2)
	weekOf := func(start time.Time) Window { return span(start, 7*24*time.Hour) }
	settleFrom := func(d Definition, prior *Stored, was *Definition, now time.Time, from *time.Time, uses ...Use) Settled {
		t.Helper()
		s, err := Settle(d, prior, was, Anchors{}, now, from, uses)
		require.NoError(t, err)
		return s
	}
	settle := func(d Definition, prior *Stored, was *Definition, now time.Time, uses ...Use) Settled {
		t.Helper()
		return settleFrom(d, prior, was, now, nil, uses...)
	}

	// Never spent: a full allowance in the clock's window.
	s := settle(free, nil, nil, wednesday)
	require.EqualValues(t, 1, s.Balance)
	require.True(t, s.Window.StartsAt.Equal(monday))
	require.True(t, s.Window.EndsAt.Equal(monday.AddDate(0, 0, 7)))
	require.False(t, s.Moved, "nothing to fold")

	// A spent vote stays spent this week and refreshes to one, not two, next.
	spent := &Stored{Key: "free", Amount: 1, Balance: 0, Window: weekOf(monday)}
	require.EqualValues(t, 0, settle(free, spent, nil, wednesday).Balance)
	require.EqualValues(t, 1, settle(free, spent, nil, monday.AddDate(0, 0, 21)).Balance)

	// An upgrade keeps the week's used vote; a downgrade reads it against
	// the smaller allowance.
	up := settle(premium, spent, &free, wednesday)
	require.EqualValues(t, 9, up.Balance)
	require.True(t, up.Window.StartsAt.Equal(monday))
	down := settle(free, &Stored{Key: "premium", Amount: 10, Balance: 0, Window: weekOf(monday)}, &premium, wednesday)
	require.EqualValues(t, -9, down.Balance)
	require.EqualValues(t, 1, settle(free, &Stored{Key: "premium", Amount: 10, Balance: 0, Window: weekOf(monday)}, &premium, monday.AddDate(0, 0, 7)).Balance)

	// An amount edited mid-week moves the week's balance by the difference.
	raised := free
	raised.Amount = 3
	require.EqualValues(t, 2, settle(raised, spent, nil, wednesday).Balance)
	require.EqualValues(t, 3, settle(raised, spent, nil, monday.AddDate(0, 0, 7)).Balance)

	// Rollover keeps what fits under thirty and adds ten a week; a reset
	// clears an overrun and caps a fuller balance.
	six := &Stored{Key: "credits", Amount: 10, Balance: 6, Window: weekOf(monday)}
	require.EqualValues(t, 16, settle(credits, six, nil, monday.AddDate(0, 0, 7)).Balance)
	require.EqualValues(t, 30, settle(credits, six, nil, monday.AddDate(0, 0, 21)).Balance)
	require.EqualValues(t, 30, settle(credits, &Stored{Key: "credits", Amount: 10, Balance: 40, Window: weekOf(monday)}, nil, monday.AddDate(0, 0, 7)).Balance)
	require.EqualValues(t, 10, settle(credits, &Stored{Key: "credits", Amount: 10, Balance: -5, Window: weekOf(monday)}, nil, monday.AddDate(0, 0, 7)).Balance, "an overrun is not carried")

	// A rollover grant never stored counts its resets from its grant: an
	// idle three weeks holds thirty, as a week-0 spend of one would.
	tuesday := monday.AddDate(0, 0, 1)
	require.EqualValues(t, 30, settleFrom(credits, nil, nil, monday.AddDate(0, 0, 21), &tuesday).Balance)
	require.EqualValues(t, 10, settleFrom(credits, nil, nil, monday.AddDate(0, 0, 21), nil).Balance, "unknown grant: this week's")
	require.EqualValues(t, 30, settle(credits, &Stored{Key: "credits", Amount: 10, Balance: 9, Window: weekOf(monday)}, nil, monday.AddDate(0, 0, 21)).Balance)

	// A change of allowance settles under the old one only until it began:
	// twenty-five banked, then pro (twenty a week, no rollover) from Tuesday
	// holds twenty, never forty.
	pro := Definition{Key: "pro", Meter: "ai", Amount: 20, UsagePeriod: week}
	banked := &Stored{Key: "credits", Amount: 10, Balance: 25, Window: weekOf(monday)}
	require.EqualValues(t, 20, settleFrom(pro, banked, &credits, wednesday, &tuesday).Balance)
	require.EqualValues(t, 20, settleFrom(pro, banked, &credits, monday.AddDate(0, 0, 14), &tuesday).Balance)
	// And premium to credits from Tuesday rolls over from then: thirty.
	seven := &Stored{Key: "premium", Amount: 10, Balance: 7, Window: weekOf(monday)}
	require.EqualValues(t, 30, settleFrom(credits, seven, &premium, monday.AddDate(0, 0, 21), &tuesday).Balance)
	// Premium revoked mid-week, three of ten used: free reads them against
	// its one.
	require.EqualValues(t, -2, settleFrom(free, seven, &premium, wednesday.Add(time.Hour), &wednesday).Balance)
	require.EqualValues(t, 1, settleFrom(free, seven, &premium, monday.AddDate(0, 0, 7), &wednesday).Balance)

	// A clock behind the stored window never moves it back.
	behind := settle(free, &Stored{Key: "free", Amount: 1, Balance: 0, Window: weekOf(monday.AddDate(0, 0, 7))}, nil, wednesday)
	require.True(t, behind.Window.StartsAt.Equal(monday.AddDate(0, 0, 7)))
	require.EqualValues(t, 0, behind.Balance)

	// A month counts the months between.
	month := Definition{Key: "month", Amount: 10, UsagePeriod: catalog.UsagePeriod{Kind: catalog.PeriodMonth}, Rollover: true, MaxBalance: 100}
	jan := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	require.EqualValues(t, 40, settle(month, &Stored{Key: "month", Amount: 10, Balance: 10, Window: Window{StartsAt: jan, EndsAt: ptr(jan.AddDate(0, 1, 0)), Open: true}}, nil, time.Date(2026, 4, 15, 0, 0, 0, 0, time.UTC)).Balance)

	// A first-use allowance opens at its first use's bucket and tiles from it.
	daily := Definition{Key: "daily", Amount: 2, UsagePeriod: catalog.UsagePeriod{Kind: catalog.PeriodFixed, WindowSeconds: 86400, Anchor: catalog.AnchorFirstUse}}
	fresh := settle(daily, nil, nil, wednesday)
	require.False(t, fresh.Window.Open)
	opened := fresh.Spent(daily, 1, wednesday.Add(90*time.Minute+500*time.Millisecond))
	require.True(t, opened.Window.StartsAt.Equal(wednesday.Add(72*time.Minute)), "24-minute buckets: %s", opened.Window.StartsAt)
	tile := settle(daily, &Stored{Key: "daily", Amount: 2, Balance: 1, Window: opened.Window}, nil, wednesday.Add(50*time.Hour))
	require.EqualValues(t, 2, tile.Balance)
	require.True(t, tile.Window.StartsAt.Equal(wednesday.Add(48*time.Hour+72*time.Minute)))

	// A session ends and the next use opens another, full.
	session := Definition{Key: "visit", Amount: 3, UsagePeriod: catalog.UsagePeriod{Kind: catalog.PeriodSession, WindowSeconds: 3600}}
	visit := &Stored{Key: "visit", Amount: 3, Balance: 0, Window: span(wednesday, time.Hour)}
	require.EqualValues(t, 0, settle(session, visit, nil, wednesday.Add(30*time.Minute)).Balance)
	ended := settle(session, visit, nil, wednesday.Add(2*time.Hour))
	require.EqualValues(t, 3, ended.Balance)
	require.False(t, ended.Window.Open)
	require.True(t, ended.Moved, "the closed session folds")
	_, refill, ok := settle(session, visit, nil, wednesday.Add(30*time.Minute)).Next(session)
	require.True(t, ok)
	require.EqualValues(t, 3, refill)

	// A lifetime allowance never refreshes.
	ever := Definition{Key: "ever", Amount: 5, UsagePeriod: catalog.UsagePeriod{Kind: catalog.PeriodLifetime}}
	require.EqualValues(t, 2, settle(ever, &Stored{Key: "ever", Amount: 5, Balance: 2, Window: Window{StartsAt: Epoch, Open: true}}, nil, monday.AddDate(1, 0, 0)).Balance)
}

// Synced usage is read from the store's windows: the current window's is
// spent, a closed window's burnt before its reset, once, and a window the
// grant has folded counts no more.
func TestSettleUsage(t *testing.T) {
	week := catalog.UsagePeriod{Kind: catalog.PeriodWeek}
	monday := time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)
	next := monday.AddDate(0, 0, 7)
	weekOf := func(start time.Time) Window { return span(start, 7*24*time.Hour) }
	votes := Definition{Key: "votes", Meter: "votes", Amount: 10, UsagePeriod: week}
	credits := Definition{Key: "credits", Meter: "ai", Amount: 10, UsagePeriod: week, Rollover: true, MaxBalance: 30}
	settle := func(d Definition, prior *Stored, now time.Time, uses ...Use) Settled {
		t.Helper()
		s, err := Settle(d, prior, nil, Anchors{}, now, nil, uses)
		require.NoError(t, err)
		return s
	}

	// A view sees usage the grant has not folded.
	s := settle(votes, nil, monday.Add(time.Hour), Use{Start: monday, Units: 4})
	require.EqualValues(t, 6, s.Balance)
	require.EqualValues(t, 10, s.Start)
	require.EqualValues(t, 4, s.Used)

	// Usage the store places before the stored window was folded already.
	stored := &Stored{Key: "votes", Amount: 10, Balance: 7, Window: weekOf(next)}
	require.EqualValues(t, 5, settle(votes, stored, next.Add(time.Hour), Use{Start: monday, Units: 4}, Use{Start: next, Units: 2}).Balance)

	// A rollover reset counts the usage before it once: 10 less 4 rolls
	// over, plus 10, less this week's 3.
	roll := settle(credits, &Stored{Key: "credits", Amount: 10, Balance: 10, Window: weekOf(monday)}, next.Add(time.Hour), Use{Start: monday, Units: 4}, Use{Start: next, Units: 3})
	require.EqualValues(t, 13, roll.Balance)
	require.EqualValues(t, 16, roll.Start)
	require.True(t, roll.Moved)
	// Folded, the same read gives the same balance.
	again := settle(credits, &Stored{Key: "credits", Amount: 10, Balance: roll.Start, Window: roll.Window}, next.Add(time.Hour), Use{Start: monday, Units: 4}, Use{Start: next, Units: 3})
	require.EqualValues(t, 13, again.Balance)
	require.False(t, again.Moved)

	// Overspend within the sync lag is burnt at the reset: without rollover
	// the next week starts full.
	over := settle(votes, &Stored{Key: "votes", Amount: 10, Balance: 10, Window: weekOf(monday)}, next.Add(time.Hour), Use{Start: monday, Units: 12})
	require.EqualValues(t, 10, over.Balance)

	// A session is opened by its first use's bucket and closed an hour
	// later; the next use opens another.
	session := Definition{Key: "visit", Meter: "visits", Amount: 3, UsagePeriod: catalog.UsagePeriod{Kind: catalog.PeriodSession, WindowSeconds: 3600}}
	first := monday.Add(10 * time.Minute)
	open := settle(session, nil, first.Add(10*time.Minute), Use{Start: first, Units: 2})
	require.True(t, open.Window.Open)
	require.True(t, open.Window.StartsAt.Equal(first))
	require.EqualValues(t, 1, open.Balance)
	later := settle(session, nil, first.Add(150*time.Minute), Use{Start: first, Units: 2}, Use{Start: first.Add(2 * time.Hour), Units: 1})
	require.True(t, later.Window.StartsAt.Equal(first.Add(2*time.Hour)))
	require.EqualValues(t, 2, later.Balance)

	// A window never reaches back over the one that closed: a subscription
	// taken ten days into a 30-day epoch tile moves the next tile's start,
	// and the use stamped under it counts once, in the window it fell in.
	month := Definition{Key: "month", Meter: "ai", Amount: 100, UsagePeriod: catalog.UsagePeriod{Kind: catalog.PeriodFixed, WindowSeconds: 30 * 86400, Anchor: catalog.AnchorSubscription}}
	tileStart := Epoch.Add(time.Duration(monday.Sub(Epoch)/(30*24*time.Hour)) * 30 * 24 * time.Hour)
	subscribed := tileStart.AddDate(0, 0, 10)
	moved := Anchors{Subscription: &subscribed}
	closed := tileStart.AddDate(0, 0, 30).Add(time.Minute)
	closing, err := Settle(month, &Stored{Key: "month", Amount: 100, Balance: 100, Window: span(tileStart, 30*24*time.Hour)}, nil, moved, closed, nil, []Use{{Start: subscribed, Units: 50}})
	require.NoError(t, err)
	require.EqualValues(t, 100, closing.Balance)
	require.True(t, closing.Window.StartsAt.Equal(tileStart.AddDate(0, 0, 30)), "the next window starts where the closed one ended")
	folded, err := Settle(month, &Stored{Key: "month", Amount: 100, Balance: closing.Start, Window: closing.Window}, nil, moved, closed, nil, []Use{{Start: subscribed, Units: 50}})
	require.NoError(t, err)
	require.EqualValues(t, 100, folded.Balance, "folded, the use is not counted again")

	// A session that is not a whole number of minutes opens on buckets that
	// divide it, so none straddles its end.
	odd := Definition{Key: "odd", Meter: "odd", Amount: 3, UsagePeriod: catalog.UsagePeriod{Kind: catalog.PeriodSession, WindowSeconds: 3601}}
	opening := useBucket(odd, monday.Add(1234*time.Second))
	end := opening.Add(3601 * time.Second)
	require.True(t, useBucket(odd, end).Equal(end), "a window opened on a bucket ends on one")
	require.True(t, useBucket(odd, end.Add(-time.Second)).Before(end))

	// A lifetime allowance counts every use, whatever its stored window.
	ever := Definition{Key: "ever", Meter: "compute", Amount: 100, UsagePeriod: catalog.UsagePeriod{Kind: catalog.PeriodLifetime}}
	require.EqualValues(t, 60, settle(ever, &Stored{Key: "ever", Amount: 100, Balance: 90, Window: Window{StartsAt: Epoch, Open: true}}, next, Use{Start: Epoch, Units: 30}).Balance)
}

// OpenMeter's reset: min(max rollover, max(min rollover, ending)) plus the
// amount, composed over idle windows.
func TestTermsRefresh(t *testing.T) {
	roll := Terms{Amount: 10, MaxRollover: 20}
	require.EqualValues(t, 16, roll.Refresh(6, 1))
	require.EqualValues(t, 26, roll.Refresh(6, 2))
	require.EqualValues(t, 30, roll.Refresh(6, 5))
	require.EqualValues(t, 10, roll.Refresh(-4, 1))
	require.EqualValues(t, 6, roll.Refresh(6, 0))
	floor := Terms{Amount: 10, MaxRollover: 20, MinRollover: 5}
	require.EqualValues(t, 15, floor.Refresh(0, 1))
	reset := Terms{Amount: 10}
	require.EqualValues(t, 10, reset.Refresh(7, 3))
}

// Several allowances on one meter: the largest amount applies, then the
// larger most, then the lower key.
func TestLargerAllowance(t *testing.T) {
	week := catalog.UsagePeriod{Kind: catalog.PeriodWeek}
	a := Definition{Key: "a", Amount: 10, UsagePeriod: week}
	b := Definition{Key: "b", Amount: 10, UsagePeriod: week, Rollover: true, MaxBalance: 30}
	c := Definition{Key: "c", Amount: 1, UsagePeriod: week}
	require.True(t, b.larger(a))
	require.True(t, a.larger(c))
	require.True(t, a.larger(Definition{Key: "z", Amount: 10, UsagePeriod: week}))
}
