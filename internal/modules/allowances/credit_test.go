package allowances

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/catalog"
)

// A credit allowance's windows are its usage period's on the calendar, or
// for a first-use period opened by the first use after the last one ended;
// a window's amount is the most the customer's levels gave it at any
// instant of it so far, with that level's rollover; a carry keeps what the
// rollover amounts allow.
func TestCreditWindowsAndLevels(t *testing.T) {
	week := catalog.UsagePeriod{Interval: "1 week", Anchor: catalog.AnchorCalendar, Kind: catalog.PeriodFixed}
	maxRoll := int64(500)
	credits := Definition{Key: "api-credits", Currency: "CREDITS", Amount: 0, UsagePeriod: week, Levels: []Level{
		{Entitlement: "pro", Amount: 100},
		{Entitlement: "max", Amount: 300, MaxRolloverAmount: &maxRoll},
	}}
	monday := time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)
	day := func(n int) time.Time { return monday.AddDate(0, 0, n) }

	w, err := CreditWindow(credits, Anchors{}, nil, day(2).Add(5*time.Hour))
	require.NoError(t, err)
	require.True(t, w.StartsAt.Equal(monday))
	require.True(t, w.EndsAt.Equal(day(7)))
	require.Equal(t, "allowance:api-credits:2026-11-30T00:00:00Z", CreditSourceID("api-credits", w.StartsAt, 0))
	require.Equal(t, "allowance:api-credits:2026-11-30T00:00:00Z:300", CreditSourceID("api-credits", w.StartsAt, 300))

	// Stamps fall in their weeks, each week once, in order.
	used, err := CreditUsed(credits, Anchors{}, nil, []time.Time{day(9), day(1), day(3), day(8)})
	require.NoError(t, err)
	require.Len(t, used, 2)
	require.True(t, used[0].StartsAt.Equal(monday))
	require.True(t, used[1].StartsAt.Equal(day(7)))

	// A first-use window stays open until its end, then the next use opens
	// one at its bucket.
	session := Definition{Key: "session", Currency: "CREDITS", Amount: 10, UsagePeriod: catalog.UsagePeriod{Interval: "5 hours", Anchor: catalog.AnchorFirstUse, Kind: catalog.PeriodFixed}}
	opened, err := CreditWindow(session, Anchors{}, nil, monday.Add(90*time.Second))
	require.NoError(t, err)
	require.True(t, opened.StartsAt.Equal(monday), "a 5-hour window opens on its five-minute bucket")
	require.True(t, opened.EndsAt.Equal(monday.Add(5*time.Hour)))
	same, err := CreditWindow(session, Anchors{}, &opened, monday.Add(4*time.Hour))
	require.NoError(t, err)
	require.True(t, same.StartsAt.Equal(opened.StartsAt) && same.EndsAt.Equal(*opened.EndsAt), "the open window holds")
	sessions, err := CreditUsed(session, Anchors{}, []Window{opened}, []time.Time{monday.Add(time.Hour), monday.Add(6 * time.Hour), monday.Add(7 * time.Hour), monday.Add(12 * time.Hour)})
	require.NoError(t, err)
	require.Len(t, sessions, 3)
	require.True(t, sessions[1].StartsAt.Equal(monday.Add(6*time.Hour)))
	require.True(t, sessions[2].StartsAt.Equal(monday.Add(12*time.Hour)))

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

	// Max for a day mid-week gives the week 300, with max's rollover; the
	// week after, pro alone again, 100 without rollover.
	upgraded := History{Held: []Held{{Entitlement: "pro", From: day(1)}, {Entitlement: "max", From: day(3), To: ptr(day(4))}}}
	top := at(credits, upgraded, week1, day(6))
	require.EqualValues(t, 300, top.Amount)
	require.EqualValues(t, 500, top.MaxRolloverAmount)
	next := at(credits, upgraded, week2, day(8))
	require.EqualValues(t, 100, next.Amount)
	require.Zero(t, next.MaxRolloverAmount)

	// Pro lost on Wednesday: the week keeps 100, the next none. A level
	// gained at a window's end belongs to the next.
	lost := History{Held: []Held{{Entitlement: "pro", From: monday, To: ptr(day(2))}}}
	require.EqualValues(t, 100, at(credits, lost, week1, day(6)).Amount)
	require.Zero(t, at(credits, lost, week2, day(9)).Amount)
	late := History{Held: []Held{{Entitlement: "pro", From: day(7)}}}
	require.Zero(t, at(credits, late, week1, day(9)).Amount)

	// A carry keeps what remained between the rollover amounts.
	terms := Terms{Amount: 100, MaxRollover: 50, MinRollover: 10}
	require.EqualValues(t, 30, terms.Carry(30))
	require.EqualValues(t, 50, terms.Carry(80))
	require.EqualValues(t, 10, terms.Carry(0))
	require.Zero(t, Terms{Amount: 100}.Carry(80), "none without rollover")
}
