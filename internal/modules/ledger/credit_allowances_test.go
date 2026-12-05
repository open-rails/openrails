package ledger

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/modules/allowances"
)

// A week's carry reads back through the weeks that issued nothing: each held
// what its level gave it plus its own carry, back to a week that issued, one
// that gave nothing, or the lookback; a level at or above what the next week
// may keep saturates it.
func TestCreditCarryThroughIdleWeeks(t *testing.T) {
	keep := int64(150)
	def := allowances.Definition{Key: "api-credits", Currency: "CREDITS", UsagePeriod: catalog.UsagePeriod{Interval: "1 week", Anchor: catalog.AnchorCalendar, Kind: catalog.PeriodFixed},
		Levels: []allowances.Level{{Entitlement: "pro", Amount: 100, MaxRolloverAmount: &keep}}}
	monday := time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)
	week := func(n int) allowances.Window {
		end := monday.AddDate(0, 0, 7*(n+1))
		return allowances.Window{StartsAt: monday.AddDate(0, 0, 7*n), EndsAt: &end, Open: true}
	}
	now := monday.AddDate(0, 0, 14).Add(time.Hour)
	first := creditGrant{window: week(0), issued: 100, expired: 80}
	pro := allowances.History{Held: []allowances.Held{{Entitlement: "pro", From: monday}}}
	terms := allowances.Terms{Amount: 100, MaxRollover: 150}
	carry := func(h allowances.History, grants []creditGrant, from time.Time, t2 allowances.Terms) (int64, bool) {
		t.Helper()
		c := creditChain{def: def, versions: nil, history: h, grants: grants, from: from, now: now}
		got, ok, err := c.carry(week(2), t2)
		require.NoError(t, err)
		return got, ok
	}

	// 80 left of the first week, the idle second held 180: the third keeps 150.
	got, ok := carry(pro, []creditGrant{first}, monday, terms)
	require.True(t, ok)
	require.EqualValues(t, 150, got)

	// Keeping at most 50, the idle week's own 100 saturates it.
	got, _ = carry(pro, []creditGrant{first}, monday, allowances.Terms{Amount: 100, MaxRollover: 50})
	require.EqualValues(t, 50, got)

	// Pro only in the first week: the second gave nothing and ended with it.
	lapsed := allowances.History{Held: []allowances.Held{{Entitlement: "pro", From: monday, To: ptr(monday.AddDate(0, 0, 7))}}}
	got, _ = carry(lapsed, []creditGrant{first}, monday, terms)
	require.Zero(t, got)

	// Two idle weeks back to the lookback: 100, then 200, kept at 150.
	got, _ = carry(pro, nil, monday, terms)
	require.EqualValues(t, 150, got)

	// A week before that has not settled yet carries nothing for now.
	open := creditGrant{window: week(1), issued: 100, remaining: 30}
	_, ok = carry(pro, []creditGrant{open}, monday, terms)
	require.False(t, ok)

	// Without rollover nothing carries, idle or not.
	got, ok = carry(pro, []creditGrant{first}, monday, allowances.Terms{Amount: 100})
	require.True(t, ok)
	require.Zero(t, got)
}
