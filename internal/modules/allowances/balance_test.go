package allowances

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/catalog"
)

// Refills are computed from the stored balance and the instant read.
func TestSettleRefills(t *testing.T) {
	week := catalog.UsagePeriod{Kind: catalog.PeriodWeek}
	free := Definition{Key: "free", Meter: "votes", Amount: 1, UsagePeriod: week}
	premium := Definition{Key: "premium", Meter: "votes", Amount: 10, UsagePeriod: week}
	credits := Definition{Key: "credits", Meter: "ai", Amount: 10, UsagePeriod: week, Rollover: true, MaxBalance: 30}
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

	// Rollover adds ten a week up to thirty, and never lowers a fuller one.
	six := &Stored{Key: "credits", Amount: 10, Balance: 6, RefilledAt: monday}
	require.EqualValues(t, 16, settle(credits, six, nil, monday.AddDate(0, 0, 7)).Balance)
	require.EqualValues(t, 30, settle(credits, six, nil, monday.AddDate(0, 0, 21)).Balance)
	require.EqualValues(t, 40, settle(credits, &Stored{Key: "credits", Amount: 10, Balance: 40, RefilledAt: monday}, nil, monday.AddDate(0, 0, 7)).Balance)
	require.EqualValues(t, 5, settle(credits, &Stored{Key: "credits", Amount: 10, Balance: -5, RefilledAt: monday}, nil, monday.AddDate(0, 0, 7)).Balance, "an overrun is carried")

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
	month := Definition{Key: "month", Amount: 10, UsagePeriod: catalog.UsagePeriod{Kind: catalog.PeriodMonth}, Rollover: true, MaxBalance: 100}
	jan := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	require.EqualValues(t, 30, settle(month, &Stored{Key: "month", Amount: 10, Balance: 0, RefilledAt: jan}, nil, time.Date(2026, 4, 15, 0, 0, 0, 0, time.UTC)).Balance)

	// A first-use allowance opens at its first use and tiles from it.
	daily := Definition{Key: "daily", Amount: 2, UsagePeriod: catalog.UsagePeriod{Kind: catalog.PeriodFixed, WindowSeconds: 86400, Anchor: catalog.AnchorFirstUse}}
	fresh := settle(daily, nil, nil, wednesday)
	require.False(t, fresh.Window.Open)
	opened := fresh.Spent(daily, 1, wednesday.Add(90*time.Minute+500*time.Millisecond))
	require.True(t, opened.Window.StartsAt.Equal(wednesday.Add(90*time.Minute)))
	tile := settle(daily, &Stored{Key: "daily", Amount: 2, Balance: 1, RefilledAt: opened.Window.StartsAt}, nil, wednesday.Add(50*time.Hour))
	require.EqualValues(t, 2, tile.Balance)
	require.True(t, tile.Window.StartsAt.Equal(wednesday.Add(48*time.Hour+90*time.Minute)))

	// A session ends and the next use opens another, full.
	session := Definition{Key: "visit", Amount: 3, UsagePeriod: catalog.UsagePeriod{Kind: catalog.PeriodSession, WindowSeconds: 3600}}
	visit := &Stored{Key: "visit", Amount: 3, Balance: 0, RefilledAt: wednesday}
	require.EqualValues(t, 0, settle(session, visit, nil, wednesday.Add(30*time.Minute)).Balance)
	ended := settle(session, visit, nil, wednesday.Add(2*time.Hour))
	require.EqualValues(t, 3, ended.Balance)
	require.False(t, ended.Window.Open)
	_, refill, ok := settle(session, visit, nil, wednesday.Add(30*time.Minute)).Next(session)
	require.True(t, ok)
	require.EqualValues(t, 3, refill)

	// A lifetime allowance never refills.
	ever := Definition{Key: "ever", Amount: 5, UsagePeriod: catalog.UsagePeriod{Kind: catalog.PeriodLifetime}}
	require.EqualValues(t, 2, settle(ever, &Stored{Key: "ever", Amount: 5, Balance: 2, RefilledAt: monday}, nil, monday.AddDate(1, 0, 0)).Balance)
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
