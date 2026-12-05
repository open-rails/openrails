package allowances

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/catalog"
)

// A credit allowance's windows are its usage period's on the calendar; a
// window's amount is the most the customer's levels gave it at any instant
// of it so far.
func TestCreditWindowsAndLevels(t *testing.T) {
	week := catalog.UsagePeriod{Interval: "1 week", Anchor: catalog.AnchorCalendar, Kind: catalog.PeriodFixed}
	credits := Definition{Key: "api-credits", Currency: "CREDITS", Amount: 0, UsagePeriod: week, Levels: []Level{
		{Entitlement: "pro", Amount: 100},
		{Entitlement: "max", Amount: 300},
	}}
	monday := time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)
	day := func(n int) time.Time { return monday.AddDate(0, 0, n) }

	w, err := CreditWindow(credits, Anchors{}, day(2).Add(5*time.Hour))
	require.NoError(t, err)
	require.True(t, w.StartsAt.Equal(monday))
	require.True(t, w.EndsAt.Equal(day(7)))
	require.Equal(t, "allowance:api-credits:2026-11-30T00:00:00Z", CreditSourceID("api-credits", w.StartsAt, 0))
	require.Equal(t, "allowance:api-credits:2026-11-30T00:00:00Z:300", CreditSourceID("api-credits", w.StartsAt, 300))

	// Stamps fall in their weeks, each week once, in order.
	used, err := CreditUsed(credits, Anchors{}, []time.Time{day(9), day(1), day(3), day(8)})
	require.NoError(t, err)
	require.Len(t, used, 2)
	require.True(t, used[0].StartsAt.Equal(monday))
	require.True(t, used[1].StartsAt.Equal(day(7)))

	// No level held: the base, 0. Pro from Tuesday: 100 for the week, and
	// the next week too while it is held.
	reader := Customer{}
	at := func(def Definition, h History, w Window, now time.Time) Definition {
		return reader.CreditLevel(def, nil, h, w, now)
	}
	week1 := Window{StartsAt: monday, EndsAt: ptr(day(7)), Open: true}
	week2 := Window{StartsAt: day(7), EndsAt: ptr(day(14)), Open: true}
	require.Zero(t, at(credits, History{}, week1, day(3)).Amount)
	pro := History{Held: []Held{{Entitlement: "pro", From: day(1)}}}
	require.EqualValues(t, 100, at(credits, pro, week1, day(3)).Amount)
	require.EqualValues(t, 100, at(credits, pro, week2, day(8)).Amount)
	require.Zero(t, at(credits, pro, week1, day(1).Add(-time.Hour)).Amount, "not before it is held")

	// Max for a day mid-week gives the week 300; the week after, pro alone
	// again, 100.
	upgraded := History{Held: []Held{{Entitlement: "pro", From: day(1)}, {Entitlement: "max", From: day(3), To: ptr(day(4))}}}
	require.EqualValues(t, 300, at(credits, upgraded, week1, day(6)).Amount)
	require.EqualValues(t, 100, at(credits, upgraded, week2, day(8)).Amount)

	// Pro lost on Wednesday: the week keeps 100, the next none. A level
	// gained at a window's end belongs to the next.
	lost := History{Held: []Held{{Entitlement: "pro", From: monday, To: ptr(day(2))}}}
	require.EqualValues(t, 100, at(credits, lost, week1, day(6)).Amount)
	require.Zero(t, at(credits, lost, week2, day(9)).Amount)
	late := History{Held: []Held{{Entitlement: "pro", From: day(7)}}}
	require.Zero(t, at(credits, late, week1, day(9)).Amount)
}
