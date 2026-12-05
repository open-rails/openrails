package ledger

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/modules/allowances"
)

// A week's carry reads back through the weeks that issued nothing: each held
// what its level gave it plus its own carry, back to the last week that
// issued, whatever its age, or one that gave nothing; a level at or above
// what the next week may keep saturates it. Nothing banks before the first
// week that issued.
func TestCreditCarryThroughIdleWeeks(t *testing.T) {
	keep, most := int64(150), int64(1000)
	def := allowances.Definition{Key: "api-credits", Currency: "CREDITS", UsagePeriod: catalog.UsagePeriod{Interval: "1 week", Anchor: catalog.AnchorCalendar, Kind: catalog.PeriodFixed},
		Levels: []allowances.Level{{Entitlement: "pro", Amount: 100, MaxRolloverAmount: &keep}}}
	monday := time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)
	week := func(n int) allowances.Window {
		end := monday.AddDate(0, 0, 7*(n+1))
		return allowances.Window{StartsAt: monday.AddDate(0, 0, 7*n), EndsAt: &end, Open: true}
	}
	first := creditGrant{window: week(0), issued: 100, expired: 80}
	pro := allowances.History{Held: []allowances.Held{{Entitlement: "pro", From: monday}}}
	terms := allowances.Terms{Amount: 100, MaxRollover: 150}
	carryAt := func(d allowances.Definition, h allowances.History, grants []creditGrant, w allowances.Window, t2 allowances.Terms) (int64, bool) {
		t.Helper()
		c := creditChain{def: d, history: h, grants: grants, now: w.StartsAt.Add(time.Hour)}
		got, ok, err := c.carry(w, t2)
		require.NoError(t, err)
		return got, ok
	}
	carry := func(h allowances.History, grants []creditGrant, t2 allowances.Terms) (int64, bool) {
		t.Helper()
		return carryAt(def, h, grants, week(2), t2)
	}

	// 80 left of the first week, the idle second held 180: the third keeps 150.
	got, ok := carry(pro, []creditGrant{first}, terms)
	require.True(t, ok)
	require.EqualValues(t, 150, got)

	// Keeping at most 50, the idle week's own 100 saturates it.
	got, _ = carry(pro, []creditGrant{first}, allowances.Terms{Amount: 100, MaxRollover: 50})
	require.EqualValues(t, 50, got)

	// Pro only in the first week: the second gave nothing and ended with it.
	lapsed := allowances.History{Held: []allowances.Held{{Entitlement: "pro", From: monday, To: ptr(monday.AddDate(0, 0, 7))}}}
	got, _ = carry(lapsed, []creditGrant{first}, terms)
	require.Zero(t, got)

	// No week issued before: nothing was banked, however long Pro was held.
	got, ok = carry(pro, nil, terms)
	require.True(t, ok)
	require.Zero(t, got)

	// A week that issued twelve weeks back, past any stamp kept, still ends
	// the chain: 80 left, then eleven idle weeks of 100 each, kept at 1,000.
	wide := def
	wide.Levels = []allowances.Level{{Entitlement: "pro", Amount: 100, MaxRolloverAmount: &most}}
	got, ok = carryAt(wide, pro, []creditGrant{first}, week(12), allowances.Terms{Amount: 100, MaxRollover: most})
	require.True(t, ok)
	require.EqualValues(t, 1000, got)
	got, _ = carryAt(wide, pro, []creditGrant{first}, week(8), allowances.Terms{Amount: 100, MaxRollover: most})
	require.EqualValues(t, 780, got, "80 and seven idle weeks")

	// A week before that has not settled yet carries nothing for now.
	open := creditGrant{window: week(1), issued: 100, remaining: 30}
	_, ok = carry(pro, []creditGrant{open}, terms)
	require.False(t, ok)

	got, ok = carry(pro, []creditGrant{first}, allowances.Terms{Amount: 100})
	require.True(t, ok)
	require.Zero(t, got)
}
