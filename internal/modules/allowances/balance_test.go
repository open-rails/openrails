package allowances

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/catalog"
)

// Refills are computed from the stored balance and the instant read.
func TestSettleRefills(t *testing.T) {
	week := catalog.UsagePeriod{Interval: "1 week", Anchor: catalog.AnchorCalendar, Kind: catalog.PeriodFixed}
	free := Definition{Key: "free", Meter: "votes", Amount: 1, UsagePeriod: week}
	premium := Definition{Key: "premium", Meter: "votes", Amount: 10, UsagePeriod: week}
	credits := Definition{Key: "credits", Meter: "ai", Amount: 10, UsagePeriod: week, MaxRolloverAmount: 20}
	monday := time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)
	wednesday := monday.AddDate(0, 0, 2)
	settleFrom := func(d Definition, prior *Stored, was *Definition, now time.Time, from *time.Time) Settled {
		t.Helper()
		s, err := Settle(d, prior, was, Anchors{}, now, from)
		require.NoError(t, err)
		return s
	}
	settle := func(d Definition, prior *Stored, was *Definition, now time.Time) Settled {
		t.Helper()
		return settleFrom(d, prior, was, now, nil)
	}

	// Never spent: a full allowance in the clock's window.
	s := settle(free, nil, nil, wednesday)
	require.EqualValues(t, 1, s.Balance)
	require.True(t, s.Window.StartsAt.Equal(monday))
	require.True(t, s.Window.EndsAt.Equal(monday.AddDate(0, 0, 7)))

	// A spent vote stays spent this week and refills to one, not two, next.
	spent := &Stored{Key: "free", Amount: 1, Balance: 0, RefilledAt: monday}
	require.EqualValues(t, 0, settle(free, spent, nil, wednesday).Balance)
	require.EqualValues(t, 1, settle(free, spent, nil, monday.AddDate(0, 0, 21)).Balance)

	// An upgrade keeps the week's used vote; a downgrade reads it against
	// the smaller allowance.
	up := settle(premium, spent, &free, wednesday)
	require.EqualValues(t, 9, up.Balance)
	require.True(t, up.Window.StartsAt.Equal(monday))
	down := settle(free, &Stored{Key: "premium", Amount: 10, Balance: 0, RefilledAt: monday}, &premium, wednesday)
	require.EqualValues(t, -9, down.Balance)
	require.EqualValues(t, 1, settle(free, &Stored{Key: "premium", Amount: 10, Balance: 0, RefilledAt: monday}, &premium, monday.AddDate(0, 0, 7)).Balance)

	// An amount edited mid-week moves the week's balance by the difference.
	raised := free
	raised.Amount = 3
	require.EqualValues(t, 2, settle(raised, spent, nil, wednesday).Balance)
	require.EqualValues(t, 3, settle(raised, spent, nil, monday.AddDate(0, 0, 7)).Balance)

	// Rollover adds ten a week up to thirty; a fuller one carries at most
	// its max_rollover_amount.
	six := &Stored{Key: "credits", Amount: 10, Balance: 6, RefilledAt: monday}
	require.EqualValues(t, 16, settle(credits, six, nil, monday.AddDate(0, 0, 7)).Balance)
	require.EqualValues(t, 30, settle(credits, six, nil, monday.AddDate(0, 0, 21)).Balance)
	require.EqualValues(t, 30, settle(credits, &Stored{Key: "credits", Amount: 10, Balance: 40, RefilledAt: monday}, nil, monday.AddDate(0, 0, 7)).Balance)
	require.EqualValues(t, 10, settle(credits, &Stored{Key: "credits", Amount: 10, Balance: -5, RefilledAt: monday}, nil, monday.AddDate(0, 0, 7)).Balance, "a reset clears an overrun")
	kept := credits
	kept.PreserveOverageAtReset = true
	require.EqualValues(t, 5, settle(kept, &Stored{Key: "credits", Amount: 10, Balance: -5, RefilledAt: monday}, nil, monday.AddDate(0, 0, 7)).Balance, "an overrun is kept")
	require.EqualValues(t, 15, settle(kept, &Stored{Key: "credits", Amount: 10, Balance: -5, RefilledAt: monday}, nil, monday.AddDate(0, 0, 14)).Balance)

	// A rollover balance never stored counts its refills from its grant: an
	// idle three weeks holds thirty, as a week-0 spend of one would.
	tuesday := monday.AddDate(0, 0, 1)
	require.EqualValues(t, 30, settleFrom(credits, nil, nil, monday.AddDate(0, 0, 21), &tuesday).Balance)
	require.EqualValues(t, 10, settleFrom(credits, nil, nil, monday.AddDate(0, 0, 21), nil).Balance, "unknown grant: this week's")
	require.EqualValues(t, 30, settle(credits, &Stored{Key: "credits", Amount: 10, Balance: 9, RefilledAt: monday}, nil, monday.AddDate(0, 0, 21)).Balance)

	// A change of allowance settles under the old one only until it began:
	// twenty-five banked, then pro (twenty a week, no rollover) from Tuesday
	// holds twenty, never forty.
	pro := Definition{Key: "pro", Meter: "ai", Amount: 20, UsagePeriod: week}
	banked := &Stored{Key: "credits", Amount: 10, Balance: 25, RefilledAt: monday}
	require.EqualValues(t, 20, settleFrom(pro, banked, &credits, wednesday, &tuesday).Balance)
	require.EqualValues(t, 20, settleFrom(pro, banked, &credits, monday.AddDate(0, 0, 14), &tuesday).Balance)
	// And premium to credits from Tuesday rolls over from then: thirty.
	seven := &Stored{Key: "premium", Amount: 10, Balance: 7, RefilledAt: monday}
	require.EqualValues(t, 30, settleFrom(credits, seven, &premium, monday.AddDate(0, 0, 21), &tuesday).Balance)
	// Premium revoked mid-week, three of ten used: free reads them against
	// its one.
	require.EqualValues(t, -2, settleFrom(free, seven, &premium, wednesday.Add(time.Hour), &wednesday).Balance)
	require.EqualValues(t, 1, settleFrom(free, seven, &premium, monday.AddDate(0, 0, 7), &wednesday).Balance)

	// A clock behind the stored refill never moves it back.
	behind := settle(free, &Stored{Key: "free", Amount: 1, Balance: 0, RefilledAt: monday.AddDate(0, 0, 7)}, nil, wednesday)
	require.True(t, behind.Window.StartsAt.Equal(monday.AddDate(0, 0, 7)))
	require.EqualValues(t, 0, behind.Balance)

	// A month counts the months between.
	month := Definition{Key: "month", Amount: 10, UsagePeriod: catalog.UsagePeriod{Interval: "1 month", Anchor: catalog.AnchorCalendar, Kind: catalog.PeriodFixed}, MaxRolloverAmount: 90}
	jan := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	require.EqualValues(t, 30, settle(month, &Stored{Key: "month", Amount: 10, Balance: 0, RefilledAt: jan}, nil, time.Date(2026, 4, 15, 0, 0, 0, 0, time.UTC)).Balance)

	// A first-use allowance opens at its first use.
	daily := Definition{Key: "daily", Amount: 2, UsagePeriod: catalog.UsagePeriod{Interval: "1 day", Anchor: catalog.AnchorFirstUse, Kind: catalog.PeriodFixed}}
	fresh := settle(daily, nil, nil, wednesday)
	require.False(t, fresh.Window.Open)
	opened := fresh.Spent(daily, 1, wednesday.Add(90*time.Minute+500*time.Millisecond))
	require.True(t, opened.Window.StartsAt.Equal(wednesday.Add(90*time.Minute)))
	require.True(t, opened.Window.EndsAt.Equal(wednesday.Add(24*time.Hour+90*time.Minute)))

	// A first-use window ends and the next use opens another, full.
	session := Definition{Key: "visit", Amount: 3, UsagePeriod: catalog.UsagePeriod{Interval: "1 hour", Anchor: catalog.AnchorFirstUse, Kind: catalog.PeriodFixed}}
	visit := &Stored{Key: "visit", Amount: 3, Balance: 0, RefilledAt: wednesday}
	require.EqualValues(t, 0, settle(session, visit, nil, wednesday.Add(30*time.Minute)).Balance)
	ended := settle(session, visit, nil, wednesday.Add(2*time.Hour))
	require.EqualValues(t, 3, ended.Balance)
	require.False(t, ended.Window.Open)
	_, refill, ok := settle(session, visit, nil, wednesday.Add(30*time.Minute)).Next(session)
	require.True(t, ok)
	require.EqualValues(t, 3, refill)

	// One without a usage period never refills.
	ever := Definition{Key: "ever", Amount: 5}
	require.EqualValues(t, 2, settle(ever, &Stored{Key: "ever", Amount: 5, Balance: 2, RefilledAt: monday}, nil, monday.AddDate(1, 0, 0)).Balance)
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
