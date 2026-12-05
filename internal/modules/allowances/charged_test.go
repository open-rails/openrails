package allowances

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/eventstore"
)

var (
	monday    = time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)
	fiveHours = Definition{Key: "five-hours", Meter: "tokens", Amount: 100, Overage: catalog.OverageCharge,
		UsagePeriod: catalog.UsagePeriod{Interval: "5 hours", Anchor: catalog.AnchorFirstUse, Kind: catalog.PeriodFixed}}
	weekly = Definition{Key: "weekly", Meter: "tokens", Amount: 250, Overage: catalog.OverageCharge,
		UsagePeriod: catalog.UsagePeriod{Interval: "1 week", Anchor: catalog.AnchorCalendar, Kind: catalog.PeriodFixed}}
	priced = eventstore.ChargeLine{Currency: "CREDITS", PeriodStartsAt: monday, PriceID: uuid.MustParse("019a0000-0000-7000-8000-000000000001")}
)

func use(at time.Time, units int64) ChargeUse { return ChargeUse{At: at, Line: priced, Units: units} }

func excessOf(t *testing.T, charging []Charging, uses []ChargeUse, now time.Time) int64 {
	t.Helper()
	defs := make([]Definition, len(charging))
	for i, c := range charging {
		defs[i] = c.Def
	}
	out, err := NewWalk(charging, ChargeGrid(defs, "tokens"), now, nil).Take(uses, time.Time{})
	require.NoError(t, err)
	total := int64(0)
	for _, e := range out {
		total += e.Units
	}
	return total
}

// A use is free while it fits every charge allowance on its meter, each
// counting all the meter's usage: past either, it is paid, whatever order
// the usage arrived in.
func TestExcessFitsEveryChargeAllowance(t *testing.T) {
	h := func(hours, minutes int) time.Time {
		return monday.Add(time.Duration(hours)*time.Hour + time.Duration(minutes)*time.Minute)
	}
	uses := []ChargeUse{
		use(h(9, 0), 60), use(h(9, 30), 70), // opens five hours: 30 past them
		use(h(15, 0), 90), use(h(15, 15), 50), // a new five hours: 40 past them
		use(h(21, 0), 40), // the week is spent: all 40 past it
	}
	charging := []Charging{{Def: fiveHours}, {Def: weekly}}
	require.EqualValues(t, 110, excessOf(t, charging, slices.Clone(uses), h(22, 0)))
	slices.Reverse(uses)
	require.EqualValues(t, 110, excessOf(t, charging, uses, h(22, 0)), "the order usage arrived in changes nothing")
}

// A level applies from when it is held: a use before it is judged at the
// amount then, and one after it against the window's usage so far; a lower
// level frees nothing used before it.
func TestExcessLevelsFromWhenHeld(t *testing.T) {
	month := Definition{Key: "included", Meter: "compute", Overage: catalog.OverageCharge, UsagePeriod: catalog.UsagePeriod{Interval: "1 month"}}
	day := func(d int) time.Time { return monday.AddDate(0, 0, 1+d) }
	at := func(steps ...Step) []Charging { return []Charging{{Def: month, Amounts: steps}} }
	defs := []Definition{month}
	sum := func(c []Charging, uses ...ChargeUse) int64 {
		for i := range uses {
			uses[i].Line.PriceID = priced.PriceID
		}
		out, err := NewWalk(c, ChargeGrid(defs, "compute"), day(20), nil).Take(uses, time.Time{})
		require.NoError(t, err)
		total := int64(0)
		for _, e := range out {
			total += e.Units
		}
		return total
	}
	upgrade := at(Step{day(0), 100}, Step{day(2), 1000})
	require.EqualValues(t, 50+850, sum(upgrade, use(day(1), 150), use(day(3), 1700)), "150 at 100, then 1000 less the 150 used")
	downgrade := at(Step{day(0), 1000}, Step{day(2), 100})
	require.EqualValues(t, 10, sum(downgrade, use(day(1), 500), use(day(3), 10)), "the 500 used at 1000 stay free")
	require.EqualValues(t, 300, sum(at(Step{day(0), 0}, Step{day(5), 250}), use(day(1), 300)), "nothing is included before the level")
}

// A first-use window opened at 14:20 holds 19:16 and ends at 19:20, where
// the next use opens the next; late usage is judged in the window the usage
// places it in, whatever a fold stored.
func TestExcessFirstUseWindows(t *testing.T) {
	opened := monday.Add(14*time.Hour + 20*time.Minute)
	only := []Charging{{Def: fiveHours}}
	require.EqualValues(t, 20, excessOf(t, only, []ChargeUse{use(opened, 60), use(opened.Add(4*time.Hour+56*time.Minute), 60)}, opened.Add(5*time.Hour)))
	require.EqualValues(t, 0, excessOf(t, only, []ChargeUse{use(opened, 60), use(opened.Add(5*time.Hour+time.Minute), 60)}, opened.Add(6*time.Hour)))

	late := []ChargeUse{use(opened, 60), use(opened.Add(time.Minute), 30), use(opened.Add(2*time.Minute), 20), use(opened.Add(6*time.Hour), 50)}
	require.EqualValues(t, 10, excessOf(t, only, late, opened.Add(7*time.Hour)), "the late 30 fit, 10 of the 20 do not, and a use after opens a new window")
	earlier := append([]ChargeUse{use(opened.Add(-time.Hour), 10)}, late...)
	require.EqualValues(t, 20, excessOf(t, only, earlier, opened.Add(7*time.Hour)), "a use an hour before opens the window there: 20 of the 14:22 use are past it")
}

// What a bucket does not include falls on its latest usage: a later
// period's line first, and usage no price took before any priced line.
func TestExcessFallsOnTheLatestLine(t *testing.T) {
	at := monday.Add(9 * time.Hour)
	next := priced
	next.PeriodStartsAt = monday.Add(9*time.Hour + 2*time.Minute)
	out, err := NewWalk([]Charging{{Def: fiveHours}}, ChargeGrid([]Definition{fiveHours}, "tokens"), at, nil).
		Take([]ChargeUse{use(at, 80), {At: at, Line: next, Units: 50}, {At: at, Units: 10}}, time.Time{})
	require.NoError(t, err)
	same := func(line eventstore.ChargeLine) int64 {
		for _, e := range out {
			if e.Line == line {
				return e.Units
			}
		}
		return 0
	}
	require.Equal(t, [2]int64{30, 0}, [2]int64{same(next), same(priced)}, "40 past: 10 unpriced, then 30 of the later period")
}

func usesOf(out []ChargeUse) []string {
	var s []string
	for _, e := range out {
		s = append(s, fmt.Sprintf("%s %s %s %d", e.At.UTC().Format(time.RFC3339), e.Line.PeriodStartsAt.UTC().Format(time.RFC3339), e.Line.PriceID, e.Units))
	}
	return s
}

func standingsOf(out []ChargeStanding) []string {
	var s []string
	for _, e := range out {
		w := "none"
		if e.Window != nil {
			w = e.Window.StartsAt.UTC().Format(time.RFC3339)
		}
		s = append(s, fmt.Sprintf("%s %s %d %d", e.Allowance, w, e.Amount, e.Used))
	}
	return s
}

// A walk resumed from the state another reached at an instant judges the
// usage after it as that walk does, and takes none before it: a reader of
// a checkpoint reads only the usage after it.
func TestWalkResumesFromItsState(t *testing.T) {
	h := func(hours int) time.Time { return monday.Add(time.Duration(hours) * time.Hour) }
	var uses []ChargeUse
	for i := range 20 {
		uses = append(uses, use(h(9*i+1), int64(40+7*i)))
	}
	charging := []Charging{{Def: fiveHours}, {Def: weekly}}
	grid := ChargeGrid([]Definition{fiveHours, weekly}, "tokens")
	now := h(200)
	sum := func(out []ChargeUse) int64 {
		total := int64(0)
		for _, e := range out {
			total += e.Units
		}
		return total
	}
	whole, err := NewWalk(charging, grid, now, nil).Take(slices.Clone(uses), time.Time{})
	require.NoError(t, err)
	for _, cut := range []time.Time{h(48), h(100), h(171)} {
		first := NewWalk(charging, grid, now, nil)
		before, err := first.Take(slices.Clone(uses), cut)
		require.NoError(t, err)
		state := first.State(cut)
		for _, e := range before {
			require.True(t, e.At.Before(cut))
		}

		var after []ChargeUse
		for _, u := range uses {
			if !u.At.Before(cut) {
				after = append(after, u)
			}
		}
		resumed := NewWalk(charging, grid, now, &state)
		rest, err := resumed.Take(slices.Clone(uses), time.Time{})
		require.NoError(t, err)
		only, err := NewWalk(charging, grid, now, &state).Take(after, time.Time{})
		require.NoError(t, err)
		require.Equal(t, usesOf(rest), usesOf(only), "usage before the state is never taken again")
		require.Equal(t, sum(whole), sum(before)+sum(rest), "cut at %s", cut)

		standing, err := resumed.Standings(now)
		require.NoError(t, err)
		full := NewWalk(charging, grid, now, nil)
		_, err = full.Take(slices.Clone(uses), time.Time{})
		require.NoError(t, err)
		want, err := full.Standings(now)
		require.NoError(t, err)
		require.Equal(t, standingsOf(want), standingsOf(standing))
	}
}

// What a walk stands at for a use now: each window holding it and its
// usage so far, and none for a first-use allowance with none open.
func TestWalkStandings(t *testing.T) {
	opened := monday.Add(14*time.Hour + 22*time.Minute)
	walk := NewWalk([]Charging{{Def: fiveHours}, {Def: weekly}}, ChargeGrid([]Definition{fiveHours, weekly}, "tokens"), opened.Add(time.Hour), nil)
	_, err := walk.Take([]ChargeUse{use(ChargeBucket(5*time.Minute, opened), 60)}, time.Time{})
	require.NoError(t, err)
	now, err := walk.Standings(opened.Add(time.Hour))
	require.NoError(t, err)
	require.Len(t, now, 2)
	sameInstant := func(want time.Time, got *Window) {
		t.Helper()
		require.NotNil(t, got)
		require.True(t, want.Equal(got.StartsAt), "%s, want %s", got.StartsAt, want)
	}
	sameInstant(monday.Add(14*time.Hour+20*time.Minute), now[0].Window)
	require.Equal(t, [2]int64{100, 60}, [2]int64{now[0].Amount, now[0].Used})
	sameInstant(monday, now[1].Window)
	require.Equal(t, [2]int64{250, 60}, [2]int64{now[1].Amount, now[1].Used})

	later, err := walk.Standings(opened.Add(6 * time.Hour))
	require.NoError(t, err)
	require.Nil(t, later[0].Window, "the five hours ended: the next use opens the next")
	require.Zero(t, later[0].Used)
}

// An allowance's amount is the definition and levels in force at each
// instant: an edit, a trust tier and a catalog grant each apply from when
// they took effect.
func TestStepsFromWhenInForce(t *testing.T) {
	day := func(d int) time.Time { return monday.AddDate(0, 0, d) }
	gold := "gold"
	def := Definition{Key: "weekly", Meter: "tokens", Amount: 250, Overage: catalog.OverageCharge, Levels: []Level{{Tier: gold, Amount: 1000}, {Entitlement: "pro", Amount: 2000}},
		UsagePeriod: catalog.UsagePeriod{Interval: "1 week", Anchor: catalog.AnchorCalendar, Kind: catalog.PeriodFixed}}
	c := Customer{Tiers: []string{"default"}, TierOrder: []string{"default", gold}}
	versions := []Version{{From: day(0), Amount: 250, Levels: def.Levels}, {From: day(3), Amount: 100, Levels: def.Levels}}
	h := History{
		Tiers:  []TierSet{{At: day(1), Tiers: []string{gold}}, {At: day(2), Tiers: []string{"default"}}},
		Grants: []GrantVersion{{Tier: "", From: day(0)}, {Tier: "", Entitlements: []string{"pro"}, From: day(5)}},
	}
	var steps []string
	for _, s := range c.Steps(def, versions, h, day(0), day(7)) {
		steps = append(steps, fmt.Sprintf("%s %d", s.At.UTC().Format(time.RFC3339), s.Amount))
	}
	want := []string{}
	for _, s := range []Step{{day(0), 250}, {day(1), 1000}, {day(2), 250}, {day(3), 100}, {day(5), 2000}} {
		want = append(want, fmt.Sprintf("%s %d", s.At.UTC().Format(time.RFC3339), s.Amount))
	}
	require.Equal(t, want, steps)
}

// A level held from the instant read applies to usage at that instant: Pro
// taken and used at once includes what Pro gives.
func TestStepsTakeALevelHeldFromNow(t *testing.T) {
	now := monday.Add(9 * time.Hour)
	def := fiveHours
	def.Amount, def.Levels = 0, []Level{{Entitlement: "pro", Amount: 100}}
	steps := Customer{}.Steps(def, nil, History{Held: []Held{{Entitlement: "pro", From: now}}}, now.Add(-24*time.Hour), now)
	require.Len(t, steps, 2)
	require.True(t, steps[1].At.Equal(now), "Pro's level steps in at %s", steps[1].At)
	require.Equal(t, [2]int64{0, 100}, [2]int64{steps[0].Amount, steps[1].Amount})
	require.Zero(t, excessOf(t, []Charging{{Def: def, Amounts: steps}}, []ChargeUse{use(now, 60)}, now), "the 60 fit Pro's hundred")
}

// An allowance declared inside a bucket counts the bucket's usage, as a
// level that changes inside it does: a use a minute after the declaration
// fits it.
func TestExcessCountsTheBucketAnAllowanceIsDeclaredIn(t *testing.T) {
	declared := monday.Add(9*time.Hour + time.Minute)
	grid := ChargeGrid([]Definition{fiveHours}, "tokens")
	require.Less(t, time.Minute, grid, "the declaration falls inside a bucket")
	at := ChargeBucket(grid, declared.Add(time.Minute))
	require.Zero(t, excessOf(t, []Charging{{Def: fiveHours, Declared: declared}}, []ChargeUse{use(at, 60)}, declared.Add(time.Hour)))
	require.EqualValues(t, 60, excessOf(t, []Charging{{Def: fiveHours, Declared: declared.Add(grid)}}, []ChargeUse{use(at, 60)}, declared.Add(time.Hour)),
		"none counts a bucket before the one it was declared in")
}
