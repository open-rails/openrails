package allowances

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/catalog"
)

// Resets are computed from the stored grant, the instant read and the event
// store's usage of each window since.
func TestSettleResets(t *testing.T) {
	week := catalog.UsagePeriod{Interval: "1 week", Kind: catalog.PeriodFixed}
	votes := Definition{Key: "votes", Meter: "votes", Amount: 1, UsagePeriod: week}
	credits := Definition{Key: "credits", Meter: "ai", Amount: 10, UsagePeriod: week, MaxRolloverAmount: 20}
	monday := time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)
	wednesday := monday.AddDate(0, 0, 2)
	weekOf := func(start time.Time) Window { return span(start, 7*24*time.Hour) }
	settle := func(d Definition, prior *Stored, now time.Time, uses ...Use) Settled {
		t.Helper()
		s, err := Settle(d, prior, Anchors{Customer: calendar}, now, uses)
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
	month := Definition{Key: "month", Amount: 10, UsagePeriod: catalog.UsagePeriod{Interval: "1 month", Kind: catalog.PeriodFixed}, MaxRolloverAmount: 90}
	jan := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	require.EqualValues(t, 40, settle(month, &Stored{Key: "month", Terms: month.Terms(), Balance: 10, Window: Window{StartsAt: jan, EndsAt: ptr(jan.AddDate(0, 1, 0))}}, time.Date(2026, 4, 15, 0, 0, 0, 0, time.UTC)).Balance)

	// Another customer's weeks are its own, from Sunday 04:00: a vote spent
	// in one stays spent to its end, whenever the calendar's week ends.
	other := Anchors{Customer: uuid.MustParse("0193a5b2-7c4e-7d1a-9f3b-2c5d6e7f8a90")}
	sunday := time.Date(2026, 11, 29, 4, 0, 0, 0, time.UTC)
	theirs := func(prior *Stored, now time.Time) Settled {
		t.Helper()
		s, err := Settle(votes, prior, other, now, nil)
		require.NoError(t, err)
		return s
	}
	require.True(t, theirs(nil, wednesday).Window.StartsAt.Equal(sunday))
	spentSunday := &Stored{Key: "votes", Terms: Terms{Amount: 1}, Balance: 0, Window: weekOf(sunday)}
	require.EqualValues(t, 0, theirs(spentSunday, sunday.AddDate(0, 0, 7).Add(-time.Second)).Balance)
	require.EqualValues(t, 1, theirs(spentSunday, sunday.AddDate(0, 0, 7)).Balance)

	// A grant stored in a week of another grid reads on to that week's end;
	// the rest of the customer's week is a window of its own.
	carried := theirs(spent, monday.AddDate(0, 0, 7).Add(time.Hour))
	require.EqualValues(t, 1, carried.Balance)
	require.True(t, carried.Window.StartsAt.Equal(monday.AddDate(0, 0, 7)))
	require.True(t, carried.Window.EndsAt.Equal(sunday.AddDate(0, 0, 14)))

	// An allowance that never resets never refreshes.
	ever := Definition{Key: "ever", Amount: 5}
	require.EqualValues(t, 2, settle(ever, &Stored{Key: "ever", Terms: ever.Terms(), Balance: 2, Window: Window{StartsAt: Epoch}}, monday.AddDate(1, 0, 0)).Balance)
}

// Synced usage is read from the store's windows: the current window's is
// spent, a closed window's burnt before its reset, once, and a window the
// grant has folded counts no more.
func TestSettleUsage(t *testing.T) {
	week := catalog.UsagePeriod{Interval: "1 week", Kind: catalog.PeriodFixed}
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
		return settleWith(d, prior, Anchors{Customer: calendar}, now, uses...)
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

	// A window never reaches back over the one that closed: a grant stored
	// in a 30-day tile of another grid is followed from its end by the
	// customer's own window, and a use stamped in that window before the end
	// counts once, in the closed one.
	month := Definition{Key: "month", Meter: "ai", Amount: 100, UsagePeriod: catalog.UsagePeriod{Interval: "30 days", Kind: catalog.PeriodFixed}}
	theirs := Anchors{Customer: uuid.MustParse("0193a5b2-7c4e-7d1a-9f3b-2c5d6e7f8a90")}
	tileStart := time.Date(2026, 11, 3, 0, 0, 0, 0, time.UTC)
	own, err := Locate(month.UsagePeriod, theirs, tileStart.AddDate(0, 0, 29))
	require.NoError(t, err)
	require.True(t, own.StartsAt.Equal(time.Date(2026, 11, 23, 4, 0, 0, 0, time.UTC)))
	closed := tileStart.AddDate(0, 0, 30).Add(time.Minute)
	closing := settleWith(month, &Stored{Key: "month", Terms: month.Terms(), Balance: 100, Window: span(tileStart, 30*24*time.Hour)}, theirs, closed, Use{Start: own.StartsAt, Units: 50})
	require.EqualValues(t, 100, closing.Balance)
	require.True(t, closing.Window.StartsAt.Equal(tileStart.AddDate(0, 0, 30)), "the next window starts where the closed one ended")
	require.True(t, closing.Window.EndsAt.Equal(*own.EndsAt), "and ends where the customer's does")
	folded := settleWith(month, &Stored{Key: "month", Terms: month.Terms(), Balance: closing.Start, Window: closing.Window}, theirs, closed, Use{Start: own.StartsAt, Units: 50})
	require.EqualValues(t, 100, folded.Balance, "folded, the use is not counted again")

	// An allowance that never resets counts every use, whatever its stored
	// window.
	ever := Definition{Key: "ever", Meter: "compute", Amount: 100}
	require.EqualValues(t, 60, settle(ever, &Stored{Key: "ever", Terms: ever.Terms(), Balance: 90, Window: Window{StartsAt: Epoch}}, next, Use{Start: Epoch, Units: 30}).Balance)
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
	require.EqualValues(t, 12, d.Refilled(0, 1), "the minimum carries")
	require.EqualValues(t, 17, d.Refilled(7, 1))
	require.EqualValues(t, 25, d.Refilled(40, 1), "at most the maximum carries")
	require.EqualValues(t, 25, d.Refilled(7, 5), "refills stop at the most")
	require.EqualValues(t, 12, d.Refilled(-8, 1), "a reset clears an overspend")
	d.PreserveOverageAtReset = true
	require.EqualValues(t, 2, d.Refilled(-8, 1), "an overspend is kept")
	require.EqualValues(t, 12, d.Refilled(-8, 2))
	require.EqualValues(t, 25, d.Refilled(-8, 9))
	none := Definition{Amount: 10}
	require.EqualValues(t, 10, none.Refilled(4, 1), "no rollover resets to the amount")
	require.EqualValues(t, 10, none.Most())
}

// The last level a customer qualifies for gives its amount, else the base;
// levels never add up.
func TestResolveLevels(t *testing.T) {
	max5 := int64(5)
	def := Definition{Key: "calls", Meter: "api-calls", Amount: 10, MaxRolloverAmount: 1, Levels: []Level{
		{Entitlement: "pro", Amount: 100, MaxRolloverAmount: &max5},
		{Entitlement: "premium", Amount: 50},
	}}
	at := func(entitlements ...string) Definition {
		e := Entitled{Entitlements: map[string]bool{}}
		for _, k := range entitlements {
			e.Entitlements[k] = true
		}
		return Customer{}.resolve(def, e)
	}
	require.EqualValues(t, 10, at().Amount)
	pro := at("pro")
	require.EqualValues(t, 100, pro.Amount)
	require.EqualValues(t, 5, pro.MaxRolloverAmount)
	both := at("pro", "premium")
	require.EqualValues(t, 50, both.Amount, "the later level wins")
	require.EqualValues(t, 1, both.MaxRolloverAmount, "the winning level keeps the base's rollover")
	require.EqualValues(t, 50, at("premium").Amount)
}

// A customer whose phase is zero has the calendar's windows: lengths from
// the epoch, weeks from a Monday, months from the 1st. A fixed window of a
// day or less is a counter.
func TestLocate(t *testing.T) {
	now := time.Date(2026, 12, 3, 14, 37, 20, 0, time.UTC)
	at := func(interval string) Window {
		t.Helper()
		w, err := Locate(catalog.UsagePeriod{Interval: interval, Kind: catalog.PeriodFixed}, Anchors{Customer: calendar}, now)
		require.NoError(t, err)
		return w
	}
	require.True(t, at("1 minute").StartsAt.Equal(time.Date(2026, 12, 3, 14, 37, 0, 0, time.UTC)))
	require.True(t, at("1 hour").StartsAt.Equal(time.Date(2026, 12, 3, 14, 0, 0, 0, time.UTC)))
	require.True(t, at("1 day").StartsAt.Equal(time.Date(2026, 12, 3, 0, 0, 0, 0, time.UTC)))
	require.True(t, at("1 week").StartsAt.Equal(time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)))
	month := at("1 month")
	require.True(t, month.StartsAt.Equal(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)))
	require.True(t, month.EndsAt.Equal(time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)))
	require.True(t, at("3 months").StartsAt.Equal(time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)))
	require.True(t, IsThrottle(catalog.UsagePeriod{Interval: "1 day", Kind: catalog.PeriodFixed}))
	require.True(t, IsThrottle(catalog.UsagePeriod{Interval: "5 hours", Kind: catalog.PeriodFixed}))
	require.False(t, IsThrottle(catalog.UsagePeriod{Interval: "2 days", Kind: catalog.PeriodFixed}))
	require.True(t, IsThrottle(catalog.UsagePeriod{Interval: "1 week", Kind: catalog.PeriodRolling}))
}

// A meter allowance's unit is a hold's unit for any meter key.
func TestMeterUnit(t *testing.T) {
	require.Equal(t, "api_calls", MeterUnit("api-calls"))
	require.Equal(t, "mixed_case_jobs", MeterUnit("Mixed Case.Jobs"))
	require.Equal(t, "m9lives", MeterUnit("9lives"))
}

// A billing_period window is the pricing period floored to its grid, so a
// use stamped by bucket counts in the period its instant falls in under the
// periods in force when it is read.
func TestLocatePricingPeriod(t *testing.T) {
	period := Definition{Key: "period", Meter: "votes", Amount: 100, UsagePeriod: catalog.UsagePeriod{Interval: catalog.BillingPeriodInterval, Kind: catalog.PeriodFixed}}
	require.Equal(t, 8*time.Hour, grid(period.UsagePeriod))
	jan := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	renewed := jan.AddDate(0, 0, 19).Add(13*time.Hour + 47*time.Minute)
	floored := jan.AddDate(0, 0, 19).Add(8 * time.Hour)
	billing := Anchors{Customer: calendar, Period: func(at time.Time) (time.Time, time.Time, error) {
		start := renewed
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
	stamped, err := Stamp(period, billing, renewed.AddDate(0, 1, 0))
	require.NoError(t, err)
	require.True(t, stamped.StartsAt.Equal(floored.AddDate(0, 1, 0)), "%s", stamped.StartsAt)
}

// A use at the instant read counts, as one dated past it does at it: a
// first use at noon read at noon starts the grant in the window holding it.
func TestSettleCountsUsageAtNow(t *testing.T) {
	noon := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	fiveHours := Definition{Key: "five-hour", Meter: "work", Amount: 100,
		UsagePeriod: catalog.UsagePeriod{Interval: "5 hours", Kind: catalog.PeriodFixed}}
	weekly := Definition{Key: "weekly", Meter: "work", Amount: 300,
		UsagePeriod: catalog.UsagePeriod{Interval: "1 week", Kind: catalog.PeriodFixed}}
	for _, d := range []Definition{fiveHours, weekly} {
		for _, at := range []time.Time{noon, noon.Add(time.Minute)} {
			s, err := Settle(d, nil, Anchors{Customer: calendar}, noon, []Use{{Start: at, Units: 80}})
			require.NoError(t, err)
			require.EqualValues(t, [2]int64{80, d.Amount - 80}, [2]int64{s.Used, s.Balance}, "%s, a use at %s", d.Key, at)
		}
	}
}
