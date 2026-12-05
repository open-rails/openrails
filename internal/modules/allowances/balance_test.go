package allowances

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/catalog"
)

// Resets are computed from the stored grant, the instant read and the event
// store's usage of each window since.
func TestSettleResets(t *testing.T) {
	week := catalog.UsagePeriod{Interval: "1 week", Anchor: catalog.AnchorCalendar, Kind: catalog.PeriodFixed}
	votes := Definition{Key: "votes", Meter: "votes", Amount: 1, UsagePeriod: week}
	credits := Definition{Key: "credits", Meter: "ai", Amount: 10, UsagePeriod: week, MaxRolloverAmount: 20}
	monday := time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)
	wednesday := monday.AddDate(0, 0, 2)
	weekOf := func(start time.Time) Window { return span(start, 7*24*time.Hour) }
	settle := func(d Definition, prior *Stored, now time.Time, uses ...Use) Settled {
		t.Helper()
		s, err := Settle(d, prior, Anchors{}, now, uses)
		require.NoError(t, err)
		return s
	}

	// Never spent: a full allowance in the clock's window, nothing to fold.
	s := settle(votes, nil, wednesday)
	require.EqualValues(t, 1, s.Balance)
	require.True(t, s.Window.StartsAt.Equal(monday))
	require.True(t, s.Window.EndsAt.Equal(monday.AddDate(0, 0, 7)))
	require.False(t, s.Moved)

	// A spent vote stays spent this week and resets to one, not two, next.
	spent := &Stored{Key: "votes", Terms: Terms{Amount: 1}, Balance: 0, Window: weekOf(monday)}
	require.EqualValues(t, 0, settle(votes, spent, wednesday).Balance)
	require.EqualValues(t, 1, settle(votes, spent, monday.AddDate(0, 0, 21)).Balance)

	// A level gained mid-week moves the week's balance by the difference,
	// what was used staying used; one lost reads it against the smaller.
	premium := votes
	premium.Amount = 10
	require.EqualValues(t, 9, settle(premium, spent, wednesday).Balance)
	require.EqualValues(t, -9, settle(votes, &Stored{Key: "votes", Terms: Terms{Amount: 10}, Balance: 0, Window: weekOf(monday)}, wednesday).Balance)
	require.EqualValues(t, 1, settle(votes, &Stored{Key: "votes", Terms: Terms{Amount: 10}, Balance: 0, Window: weekOf(monday)}, monday.AddDate(0, 0, 7)).Balance)

	// Rollover keeps what fits under twenty and adds ten a week; a reset
	// clears an overrun and caps a fuller balance.
	six := &Stored{Key: "credits", Terms: credits.Terms(), Balance: 6, Window: weekOf(monday)}
	require.EqualValues(t, 16, settle(credits, six, monday.AddDate(0, 0, 7)).Balance)
	require.EqualValues(t, 30, settle(credits, six, monday.AddDate(0, 0, 21)).Balance)
	require.EqualValues(t, 30, settle(credits, &Stored{Key: "credits", Terms: credits.Terms(), Balance: 40, Window: weekOf(monday)}, monday.AddDate(0, 0, 7)).Balance)
	require.EqualValues(t, 10, settle(credits, &Stored{Key: "credits", Terms: credits.Terms(), Balance: -5, Window: weekOf(monday)}, monday.AddDate(0, 0, 7)).Balance, "an overrun is not carried")
	preserved := credits
	preserved.PreserveOverageAtReset = true
	require.EqualValues(t, 5, settle(preserved, &Stored{Key: "credits", Terms: preserved.Terms(), Balance: -5, Window: weekOf(monday)}, monday.AddDate(0, 0, 7)).Balance, "unless preserved")

	// A grant never stored banks nothing from before it: idle, it holds this
	// week's amount; used, it counts from its first use's window.
	require.EqualValues(t, 10, settle(credits, nil, monday.AddDate(0, 0, 21)).Balance, "no use: this week's")
	require.EqualValues(t, 26, settle(credits, nil, monday.AddDate(0, 0, 14), Use{Start: monday, Units: 4}).Balance, "from the first use: 6, 16, 26")

	// Windows closed since the grant was stored reset under its stored
	// terms; only the current one takes the level's. Spent to 7 without
	// rollover, a level of ten rolling over twenty gained four weeks on
	// holds ten, not thirty.
	plain := Definition{Key: "plain", Meter: "ai", Amount: 10, UsagePeriod: week}
	leveled := plain
	leveled.MaxRolloverAmount = 20
	require.EqualValues(t, 10, settle(leveled, &Stored{Key: "plain", Terms: plain.Terms(), Balance: 7, Window: weekOf(monday)}, monday.AddDate(0, 0, 28)).Balance)
	// Twenty weeks at a base of 0, never spent, then a level of twenty
	// rolling over forty: twenty.
	bought := Definition{Key: "bought", Meter: "ai", Amount: 20, MaxRolloverAmount: 40, UsagePeriod: week}
	require.EqualValues(t, 20, settle(bought, nil, monday.AddDate(0, 0, 140)).Balance)
	// A downgrade under preserved overage drains past weeks at the amount
	// they were issued under: -70 stored under thirty a week, read two
	// resets on under ten, is -10 then this week's ten less twenty: -30.
	premium30 := Definition{Key: "tokens", Meter: "ai", Amount: 30, PreserveOverageAtReset: true, UsagePeriod: week}
	base10 := premium30
	base10.Amount = 10
	require.EqualValues(t, -30, settle(base10, &Stored{Key: "tokens", Terms: premium30.Terms(), Balance: -70, Window: weekOf(monday)}, monday.AddDate(0, 0, 14)).Balance)

	// A clock behind the stored window never moves it back.
	behind := settle(votes, &Stored{Key: "votes", Terms: Terms{Amount: 1}, Balance: 0, Window: weekOf(monday.AddDate(0, 0, 7))}, wednesday)
	require.True(t, behind.Window.StartsAt.Equal(monday.AddDate(0, 0, 7)))
	require.EqualValues(t, 0, behind.Balance)

	// A month counts the months between.
	month := Definition{Key: "month", Amount: 10, UsagePeriod: catalog.UsagePeriod{Interval: "1 month", Anchor: catalog.AnchorCalendar, Kind: catalog.PeriodFixed}, MaxRolloverAmount: 90}
	jan := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	require.EqualValues(t, 40, settle(month, &Stored{Key: "month", Terms: month.Terms(), Balance: 10, Window: Window{StartsAt: jan, EndsAt: ptr(jan.AddDate(0, 1, 0)), Open: true}}, time.Date(2026, 4, 15, 0, 0, 0, 0, time.UTC)).Balance)

	// A first-use window opens at its first use's bucket and closes after
	// its length; the next use opens another, full.
	daily := Definition{Key: "daily", Amount: 2, UsagePeriod: catalog.UsagePeriod{Interval: "1 day", Anchor: catalog.AnchorFirstUse, Kind: catalog.PeriodFixed}}
	fresh := settle(daily, nil, wednesday)
	require.False(t, fresh.Window.Open)
	opened := fresh.Spent(daily, 1, wednesday.Add(90*time.Minute+500*time.Millisecond))
	require.True(t, opened.Window.StartsAt.Equal(wednesday.Add(72*time.Minute)), "24-minute buckets: %s", opened.Window.StartsAt)
	ended := settle(daily, &Stored{Key: "daily", Terms: daily.Terms(), Balance: 1, Window: opened.Window}, wednesday.Add(50*time.Hour))
	require.EqualValues(t, 2, ended.Balance)
	require.False(t, ended.Window.Open)
	require.True(t, ended.Moved, "the closed window folds")
	_, next, ok := settle(daily, &Stored{Key: "daily", Terms: daily.Terms(), Balance: 0, Window: opened.Window}, wednesday.Add(2*time.Hour)).Next(daily)
	require.True(t, ok)
	require.EqualValues(t, 2, next)

	// A resize moves the open window's end: lengthened, the window runs on
	// from its start; shortened past now, it has ended and resets.
	twoDays, hour := daily, daily
	twoDays.UsagePeriod.Interval, hour.UsagePeriod.Interval = "2 days", "1 hour"
	held := &Stored{Key: "daily", Terms: daily.Terms(), Balance: 1, Window: opened.Window}
	longer := settle(twoDays, held, wednesday.Add(30*time.Hour))
	require.True(t, longer.Window.EndsAt.Equal(opened.Window.StartsAt.Add(48*time.Hour)), "%s", longer.Window.EndsAt)
	require.EqualValues(t, 1, longer.Balance, "the same window")
	require.True(t, longer.Moved, "the new end is stored")
	shorter := settle(hour, held, wednesday.Add(3*time.Hour))
	require.False(t, shorter.Window.Open)
	require.True(t, shorter.Window.StartsAt.Equal(opened.Window.StartsAt.Add(time.Hour)), "closed at its new end")
	require.EqualValues(t, 2, shorter.Balance)
	// The next use opens one of the new length at its bucket: an hour's
	// buckets are minutes, where the store counts a synced use of that instant.
	reopened := shorter.Spent(hour, 1, wednesday.Add(3*time.Hour+28*time.Second))
	require.True(t, reopened.Window.StartsAt.Equal(wednesday.Add(3*time.Hour)), "%s", reopened.Window.StartsAt)
	require.True(t, reopened.Window.EndsAt.Equal(wednesday.Add(4*time.Hour)), "%s", reopened.Window.EndsAt)

	// An allowance that never resets never refreshes.
	ever := Definition{Key: "ever", Amount: 5}
	require.EqualValues(t, 2, settle(ever, &Stored{Key: "ever", Terms: ever.Terms(), Balance: 2, Window: Window{StartsAt: Epoch, Open: true}}, monday.AddDate(1, 0, 0)).Balance)
}

// Synced usage is read from the store's windows: the current window's is
// spent, a closed window's burnt before its reset, once, and a window the
// grant has folded counts no more.
func TestSettleUsage(t *testing.T) {
	week := catalog.UsagePeriod{Interval: "1 week", Anchor: catalog.AnchorCalendar, Kind: catalog.PeriodFixed}
	monday := time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)
	next := monday.AddDate(0, 0, 7)
	weekOf := func(start time.Time) Window { return span(start, 7*24*time.Hour) }
	votes := Definition{Key: "votes", Meter: "votes", Amount: 10, UsagePeriod: week}
	credits := Definition{Key: "credits", Meter: "ai", Amount: 10, UsagePeriod: week, MaxRolloverAmount: 20}
	settleWith := func(d Definition, prior *Stored, anchors Anchors, now time.Time, uses ...Use) Settled {
		t.Helper()
		s, err := Settle(d, prior, anchors, now, uses)
		require.NoError(t, err)
		return s
	}
	settle := func(d Definition, prior *Stored, now time.Time, uses ...Use) Settled {
		t.Helper()
		return settleWith(d, prior, Anchors{}, now, uses...)
	}

	// A view sees usage the grant has not folded.
	s := settle(votes, &Stored{Key: "votes", Terms: Terms{Amount: 10}, Balance: 10, Window: weekOf(monday)}, monday.Add(time.Hour), Use{Start: monday, Units: 4})
	require.EqualValues(t, 6, s.Balance)
	require.EqualValues(t, 10, s.Start)
	require.EqualValues(t, 4, s.Used)

	// Usage the store places before the stored window was folded already.
	stored := &Stored{Key: "votes", Terms: Terms{Amount: 10}, Balance: 7, Window: weekOf(next)}
	require.EqualValues(t, 5, settle(votes, stored, next.Add(time.Hour), Use{Start: monday, Units: 4}, Use{Start: next, Units: 2}).Balance)

	// A rollover reset counts the usage before it once: 10 less 4 rolls
	// over, plus 10, less this week's 3.
	roll := settle(credits, &Stored{Key: "credits", Terms: credits.Terms(), Balance: 10, Window: weekOf(monday)}, next.Add(time.Hour), Use{Start: monday, Units: 4}, Use{Start: next, Units: 3})
	require.EqualValues(t, 13, roll.Balance)
	require.EqualValues(t, 16, roll.Start)
	require.True(t, roll.Moved)
	again := settle(credits, &Stored{Key: "credits", Terms: credits.Terms(), Balance: roll.Start, Window: roll.Window}, next.Add(time.Hour), Use{Start: monday, Units: 4}, Use{Start: next, Units: 3})
	require.EqualValues(t, 13, again.Balance, "folded, the same read gives the same balance")
	require.False(t, again.Moved)

	// Overspend within the sync lag is burnt at the reset: without rollover
	// the next week starts full.
	over := settle(votes, &Stored{Key: "votes", Terms: Terms{Amount: 10}, Balance: 10, Window: weekOf(monday)}, next.Add(time.Hour), Use{Start: monday, Units: 12})
	require.EqualValues(t, 10, over.Balance)

	// A first-use window is opened by its first use's bucket and closed
	// after its length; the next use opens another.
	hours := Definition{Key: "five", Meter: "tokens", Amount: 3, UsagePeriod: catalog.UsagePeriod{Interval: "1 hour", Anchor: catalog.AnchorFirstUse, Kind: catalog.PeriodFixed}}
	first := monday.Add(10 * time.Minute)
	open := settle(hours, nil, first.Add(10*time.Minute), Use{Start: first, Units: 2})
	require.True(t, open.Window.Open)
	require.True(t, open.Window.StartsAt.Equal(first))
	require.EqualValues(t, 1, open.Balance)
	later := settle(hours, nil, first.Add(150*time.Minute), Use{Start: first, Units: 2}, Use{Start: first.Add(2 * time.Hour), Units: 1})
	require.True(t, later.Window.StartsAt.Equal(first.Add(2*time.Hour)))
	require.EqualValues(t, 2, later.Balance)

	// A window never reaches back over the one that closed: a subscription
	// taken ten days into a 30-day epoch tile moves the next tile's start,
	// and the use stamped under it counts once, in the window it fell in.
	month := Definition{Key: "month", Meter: "ai", Amount: 100, UsagePeriod: catalog.UsagePeriod{Interval: "30 days", Anchor: catalog.AnchorSubscription, Kind: catalog.PeriodFixed}}
	tileStart := Epoch.Add(time.Duration(monday.Sub(Epoch)/(30*24*time.Hour)) * 30 * 24 * time.Hour)
	subscribed := tileStart.AddDate(0, 0, 10)
	moved := Anchors{Subscription: &subscribed}
	closed := tileStart.AddDate(0, 0, 30).Add(time.Minute)
	closing := settleWith(month, &Stored{Key: "month", Terms: month.Terms(), Balance: 100, Window: span(tileStart, 30*24*time.Hour)}, moved, closed, Use{Start: subscribed, Units: 50})
	require.EqualValues(t, 100, closing.Balance)
	require.True(t, closing.Window.StartsAt.Equal(tileStart.AddDate(0, 0, 30)), "the next window starts where the closed one ended")
	folded := settleWith(month, &Stored{Key: "month", Terms: month.Terms(), Balance: closing.Start, Window: closing.Window}, moved, closed, Use{Start: subscribed, Units: 50})
	require.EqualValues(t, 100, folded.Balance, "folded, the use is not counted again")

	// A window that is not a whole number of minutes opens on buckets that
	// divide it, so none straddles its end.
	odd := Definition{Key: "odd", Meter: "odd", Amount: 3, UsagePeriod: catalog.UsagePeriod{Interval: "3601 seconds", Anchor: catalog.AnchorFirstUse, Kind: catalog.PeriodFixed}}
	if odd.UsagePeriod.Seconds() == 3601 {
		opening := useBucket(odd, monday.Add(1234*time.Second))
		end := opening.Add(3601 * time.Second)
		require.True(t, useBucket(odd, end).Equal(end), "a window opened on a bucket ends on one")
		require.True(t, useBucket(odd, end.Add(-time.Second)).Before(end))
	}

	// An allowance that never resets counts every use, whatever its stored
	// window.
	ever := Definition{Key: "ever", Meter: "compute", Amount: 100}
	require.EqualValues(t, 60, settle(ever, &Stored{Key: "ever", Terms: ever.Terms(), Balance: 90, Window: Window{StartsAt: Epoch, Open: true}}, next, Use{Start: Epoch, Units: 30}).Balance)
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
	preserved := Terms{Amount: 10, PreserveOverage: true}
	require.EqualValues(t, -15, preserved.Refresh(-25, 1))
	require.EqualValues(t, 10, preserved.Refresh(-25, 4))
}

// A reset carries what is left within the rollover amounts and adds the
// amount: min(max, max(min, ending)) + amount.
func TestRefilledRollover(t *testing.T) {
	d := Definition{Amount: 10, MaxRolloverAmount: 15, MinRolloverAmount: 2}
	require.EqualValues(t, 12, d.refilled(0, 1), "the minimum carries")
	require.EqualValues(t, 17, d.refilled(7, 1))
	require.EqualValues(t, 25, d.refilled(40, 1), "at most the maximum carries")
	require.EqualValues(t, 25, d.refilled(7, 5), "refills stop at the most")
	require.EqualValues(t, 12, d.refilled(-8, 1), "a reset clears an overspend")
	d.PreserveOverageAtReset = true
	require.EqualValues(t, 2, d.refilled(-8, 1), "an overspend is kept")
	require.EqualValues(t, 12, d.refilled(-8, 2))
	require.EqualValues(t, 25, d.refilled(-8, 9))
	none := Definition{Amount: 10}
	require.EqualValues(t, 10, none.refilled(4, 1), "no rollover resets to the amount")
	require.EqualValues(t, 10, none.Most())
}

// The last level a customer qualifies for gives its amount, else the base;
// levels never add up.
func TestResolveLevels(t *testing.T) {
	max5 := int64(5)
	def := Definition{Key: "calls", Meter: "api-calls", Amount: 10, MaxRolloverAmount: 1, Levels: []Level{
		{Tier: "trusted", Amount: 100, MaxRolloverAmount: &max5},
		{Entitlement: "premium", Amount: 50},
	}}
	order := []string{"trusted", "partner"}
	at := func(tiers []string, entitlements ...string) Definition {
		e := Entitled{Entitlements: map[string]bool{}}
		for _, k := range entitlements {
			e.Entitlements[k] = true
		}
		return Customer{Tiers: tiers, TierOrder: order}.resolve(def, e)
	}
	require.EqualValues(t, 10, at([]string{"free"}).Amount)
	trusted := at([]string{"free", "trusted"})
	require.EqualValues(t, 100, trusted.Amount)
	require.EqualValues(t, 5, trusted.MaxRolloverAmount)
	require.EqualValues(t, 100, at([]string{"free", "partner"}).Amount, "a higher tier qualifies")
	both := at([]string{"free", "trusted"}, "premium")
	require.EqualValues(t, 50, both.Amount, "the later level wins")
	require.EqualValues(t, 1, both.MaxRolloverAmount, "the winning level keeps the base's rollover")
	require.EqualValues(t, 50, at([]string{"free"}, "premium").Amount)
	require.EqualValues(t, 10, at([]string{"free", "vip"}).Amount, "an undeclared tier outranks no declared level")

	// Rated spend reads the tier in its own currency.
	spend := Definition{Key: "cap", Meter: catalog.RatedSpendMeter, Currency: "USD", Amount: 5, Levels: []Level{{Tier: "trusted", Amount: 50}}}
	c := Customer{Tiers: []string{"free", "trusted"}, CurrencyTiers: map[string][]string{"EUR": {"trusted"}}, TierOrder: order}
	require.EqualValues(t, 5, c.resolve(spend, Entitled{}).Amount, "a tier earned in EUR lifts no USD cap")
	c.CurrencyTiers["USD"] = []string{"vip", "partner"}
	require.EqualValues(t, 50, c.resolve(spend, Entitled{}).Amount, "an undeclared assigned tier leaves the earned one qualifying")
}

// Calendar windows tile from the epoch, a Monday or January; subscription
// windows from its start, a day the month lacks its last.
func TestLocate(t *testing.T) {
	now := time.Date(2026, 12, 3, 14, 37, 20, 0, time.UTC)
	at := func(interval string, anchor catalog.UsagePeriodAnchor, sub *time.Time) Window {
		t.Helper()
		w, err := Locate(catalog.UsagePeriod{Interval: interval, Anchor: anchor, Kind: catalog.PeriodFixed}, Anchors{Subscription: sub}, now)
		require.NoError(t, err)
		return w
	}
	require.True(t, at("1 minute", catalog.AnchorCalendar, nil).StartsAt.Equal(time.Date(2026, 12, 3, 14, 37, 0, 0, time.UTC)))
	require.True(t, at("1 hour", catalog.AnchorCalendar, nil).StartsAt.Equal(time.Date(2026, 12, 3, 14, 0, 0, 0, time.UTC)))
	require.True(t, at("1 day", catalog.AnchorCalendar, nil).StartsAt.Equal(time.Date(2026, 12, 3, 0, 0, 0, 0, time.UTC)))
	require.True(t, at("1 week", catalog.AnchorCalendar, nil).StartsAt.Equal(time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)))
	month := at("1 month", catalog.AnchorCalendar, nil)
	require.True(t, month.StartsAt.Equal(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)))
	require.True(t, month.EndsAt.Equal(time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)))
	require.True(t, at("3 months", catalog.AnchorCalendar, nil).StartsAt.Equal(time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)))
	jan31 := time.Date(2026, 1, 31, 9, 0, 0, 0, time.UTC)
	sub := at("1 month", catalog.AnchorSubscription, &jan31)
	require.True(t, sub.StartsAt.Equal(time.Date(2026, 11, 30, 9, 0, 0, 0, time.UTC)), sub.StartsAt)
	require.True(t, sub.EndsAt.Equal(time.Date(2026, 12, 31, 9, 0, 0, 0, time.UTC)), sub.EndsAt)
	started := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	require.True(t, at("1 day", catalog.AnchorSubscription, &started).StartsAt.Equal(time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)))
	require.False(t, at("5 hours", catalog.AnchorFirstUse, nil).Open)
	require.True(t, IsThrottle(catalog.UsagePeriod{Interval: "1 day", Anchor: catalog.AnchorCalendar, Kind: catalog.PeriodFixed}))
	require.False(t, IsThrottle(catalog.UsagePeriod{Interval: "2 days", Anchor: catalog.AnchorCalendar, Kind: catalog.PeriodFixed}))
	require.False(t, IsThrottle(catalog.UsagePeriod{Interval: "1 hour", Anchor: catalog.AnchorFirstUse, Kind: catalog.PeriodFixed}))
	require.True(t, IsThrottle(catalog.UsagePeriod{Interval: "1 week", Anchor: catalog.AnchorCalendar, Kind: catalog.PeriodRolling}))
}

// A meter allowance's unit is a hold's unit for any meter key.
func TestMeterUnit(t *testing.T) {
	require.Equal(t, "api_calls", MeterUnit("api-calls"))
	require.Equal(t, "mixed_case_jobs", MeterUnit("Mixed Case.Jobs"))
	require.Equal(t, "m9lives", MeterUnit("9lives"))
}

// A use counts in the window its instant falls in under the anchors in
// force when it is read: a subscription starting or ending after the grant
// was stored moves the windows, never the uses.
func TestSettleMovingAnchors(t *testing.T) {
	monthly := Definition{Key: "votes", Meter: "votes", Amount: 100, UsagePeriod: catalog.UsagePeriod{Interval: "1 month", Anchor: catalog.AnchorSubscription, Kind: catalog.PeriodFixed}}
	require.Equal(t, 8*time.Hour, grid(monthly.UsagePeriod))
	jan, feb, mar := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC), time.Date(2027, 2, 1, 0, 0, 0, 0, time.UTC), time.Date(2027, 3, 1, 0, 0, 0, 0, time.UTC)
	subscribed := jan.AddDate(0, 0, 19).Add(13*time.Hour + 47*time.Minute)
	floored := jan.AddDate(0, 0, 19).Add(8 * time.Hour)
	stamp := func(anchors Anchors, at time.Time, units int64) Use {
		t.Helper()
		w, err := Stamp(monthly, anchors, at)
		require.NoError(t, err)
		require.True(t, !w.StartsAt.After(at) && w.EndsAt.After(at))
		return Use{Start: w.StartsAt, Units: units}
	}
	settle := func(prior Stored, anchors Anchors, now time.Time, uses ...Use) Settled {
		t.Helper()
		s, err := Settle(monthly, &prior, anchors, now, uses)
		require.NoError(t, err)
		return s
	}
	sub := Anchors{Subscription: &subscribed}

	// Stored in January's calendar month; subscribed on the 20th; fifty
	// votes in February count in the window from February 1st, January's
	// end, to the subscription's renewal on its grid.
	january := Stored{Key: "votes", Terms: monthly.Terms(), Balance: 99, Window: Window{StartsAt: jan, EndsAt: &feb, Open: true}}
	s := settle(january, sub, feb.AddDate(0, 0, 4), stamp(sub, feb.AddDate(0, 0, 2).Add(5*time.Hour), 50))
	require.EqualValues(t, 50, s.Balance)
	require.True(t, s.Window.StartsAt.Equal(feb))
	require.True(t, s.Window.EndsAt.Equal(floored.AddDate(0, 1, 0)))

	// Stored under the subscription, which ends on February 10th: thirty
	// votes on the 15th count in the stored window, forty on the 25th in
	// the calendar month's rest.
	subscribedWindow := Stored{Key: "votes", Terms: monthly.Terms(), Balance: 99, Window: Window{StartsAt: floored, EndsAt: ptr(floored.AddDate(0, 1, 0)), Open: true}}
	thirty := stamp(Anchors{}, feb.AddDate(0, 0, 14), 30)
	require.EqualValues(t, 69, settle(subscribedWindow, Anchors{}, feb.AddDate(0, 0, 15), thirty).Balance)
	s = settle(subscribedWindow, Anchors{}, feb.AddDate(0, 0, 25), thirty, stamp(Anchors{}, feb.AddDate(0, 0, 24), 40))
	require.EqualValues(t, 60, s.Balance)
	require.True(t, s.Window.StartsAt.Equal(floored.AddDate(0, 1, 0)), "the calendar month from the stored window's end")
	require.True(t, s.Window.EndsAt.Equal(mar))

	// Pricing periods move the same way: a period floored to the grid holds
	// the instants of its buckets.
	period := Definition{Key: "period", Meter: "votes", Amount: 100, UsagePeriod: catalog.UsagePeriod{Interval: catalog.BillingPeriodInterval, Anchor: catalog.AnchorCalendar, Kind: catalog.PeriodFixed}}
	billing := Anchors{Period: func(at time.Time) (time.Time, time.Time, error) {
		start := subscribed
		for !at.Before(start.AddDate(0, 1, 0)) {
			start = start.AddDate(0, 1, 0)
		}
		for at.Before(start) {
			start = start.AddDate(0, -1, 0)
		}
		return start, start.AddDate(0, 1, 0), nil
	}}
	w, err := Locate(period.UsagePeriod, onGrid(period.UsagePeriod, billing), floored.AddDate(0, 1, 0).Add(time.Hour))
	require.NoError(t, err)
	require.True(t, w.StartsAt.Equal(floored.AddDate(0, 1, 0)), "the bucket from 08:00 holds the renewal at 13:47")
	require.True(t, w.EndsAt.Equal(floored.AddDate(0, 2, 0)))
}

// A use at the instant read counts, as one dated past it does at it: a
// first use at noon read at noon opens its window holding it.
func TestSettleCountsUsageAtNow(t *testing.T) {
	noon := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	fiveHours := Definition{Key: "five-hour", Meter: "work", Amount: 100,
		UsagePeriod: catalog.UsagePeriod{Interval: "5 hours", Anchor: catalog.AnchorFirstUse, Kind: catalog.PeriodFixed}}
	weekly := Definition{Key: "weekly", Meter: "work", Amount: 300,
		UsagePeriod: catalog.UsagePeriod{Interval: "1 week", Anchor: catalog.AnchorCalendar, Kind: catalog.PeriodFixed}}
	for _, d := range []Definition{fiveHours, weekly} {
		for _, at := range []time.Time{noon, noon.Add(time.Minute)} {
			s, err := Settle(d, nil, Anchors{}, noon, []Use{{Start: at, Units: 80}})
			require.NoError(t, err)
			require.EqualValues(t, [2]int64{80, d.Amount - 80}, [2]int64{s.Used, s.Balance}, "%s, a use at %s", d.Key, at)
		}
	}
}
