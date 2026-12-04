package allowances

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/catalog"
)

// Usage is included while it fits every charge allowance on its meter, a
// quarter hour at a time in time order; past the first it outgrows, it is
// not. A decision marks where each stands, and a walk resumed from the
// marks decides the rest as one walk would.
func TestIncludeFitsEveryChargeAllowance(t *testing.T) {
	charge := func(key string, amount int64, period catalog.UsagePeriod) Definition {
		return Definition{Key: key, Meter: "tokens", Amount: amount, UsagePeriod: period, Overage: catalog.OverageCharge}
	}
	fiveHours := charge("five-hour", 100, catalog.UsagePeriod{Interval: "5 hours", Anchor: catalog.AnchorFirstUse, Kind: catalog.PeriodFixed})
	weekly := charge("weekly", 250, catalog.UsagePeriod{Interval: "1 week", Anchor: catalog.AnchorCalendar, Kind: catalog.PeriodFixed})
	monday := time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)
	at := func(hours, quarters int) time.Time {
		return monday.Add(time.Duration(hours)*time.Hour + time.Duration(quarters)*15*time.Minute)
	}
	walks := func(marks map[string]Mark) []Charged {
		out := []Charged{{Def: fiveHours, Floor: monday}, {Def: weekly, Floor: monday}}
		for i := range out {
			if m, ok := marks[out[i].Def.Key]; ok {
				out[i].Mark = &m
			}
		}
		return out
	}
	buckets := []Bucket{
		{at(9, 0), 60},  // opens five hours: 60 of 100, 60 of 250
		{at(9, 2), 70},  // 40 left of five hours: 40 included, 30 past it
		{at(15, 0), 90}, // a new five hours: all 90 (the week has 120 left)
		{at(15, 1), 50}, // ten left of five hours, thirty of the week: ten
		{at(21, 0), 40}, // five hours fresh, the week has none left: none
	}
	now := at(22, 0)
	all, err := Include(walks(nil), buckets, time.Time{}, time.Time{}, now)
	require.NoError(t, err)
	require.Equal(t, []int64{60, 40, 90, 10, 0}, all.Included)
	require.Empty(t, all.Marks, "a read keeps nothing")

	// Decided through 15:00, then the rest from the marks: the same.
	through := at(15, 0)
	first, err := Include(walks(nil), buckets, time.Time{}, through, now)
	require.NoError(t, err)
	require.Equal(t, all.Included, first.Included)
	require.Len(t, first.Marks, 2)
	require.EqualValues(t, 130, first.Marks["weekly"].Used, "the week's usage before the mark")
	require.False(t, first.Marks["five-hour"].Window.Open, "the five hours from 9:00 closed at 14:00")
	rest, err := Include(walks(first.Marks), buckets, time.Time{}, time.Time{}, now)
	require.NoError(t, err)
	require.True(t, through.Equal(rest.From), "decided through 15:00")
	require.Equal(t, []int64{0, 0, 90, 10, 0}, rest.Included, "the decided quarter hours are not decided again")

	// A level gained in the week moves its current window by the
	// difference, as a balance moves: the week has thirty for the last
	// quarter hour.
	raised := walks(first.Marks)
	raised[1].Def.Amount = 300
	more, err := Include(raised, buckets, time.Time{}, time.Time{}, now)
	require.NoError(t, err)
	require.Equal(t, []int64{0, 0, 90, 10, 30}, more.Included)
}
