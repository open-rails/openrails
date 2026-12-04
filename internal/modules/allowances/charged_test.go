package allowances

import (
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
	out, err := Excess(charging, uses, ChargeGrid(defs, "tokens"), now)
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
		out, err := Excess(c, uses, ChargeGrid(defs, "compute"), day(20))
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
// the next use opens the next; usage reaching a window a fold closed is
// judged in it.
func TestExcessFirstUseWindows(t *testing.T) {
	opened := monday.Add(14*time.Hour + 20*time.Minute)
	only := []Charging{{Def: fiveHours}}
	require.EqualValues(t, 20, excessOf(t, only, []ChargeUse{use(opened, 60), use(opened.Add(4*time.Hour+56*time.Minute), 60)}, opened.Add(5*time.Hour)))
	require.EqualValues(t, 0, excessOf(t, only, []ChargeUse{use(opened, 60), use(opened.Add(5*time.Hour+time.Minute), 60)}, opened.Add(6*time.Hour)))

	end := opened.Add(5 * time.Hour)
	folded := []Charging{{Def: fiveHours, Closed: []Window{{StartsAt: opened, EndsAt: &end, Open: true}}}}
	late := []ChargeUse{use(opened, 60), use(opened.Add(time.Minute), 30), use(opened.Add(2*time.Minute), 20), use(opened.Add(6*time.Hour), 50)}
	require.EqualValues(t, 10, excessOf(t, folded, late, opened.Add(7*time.Hour)), "the late 30 fit, 10 of the 20 do not, and a use after opens a new window")
}

// What a bucket does not include falls on its latest usage: a later
// period's line first, and usage no price took before any priced line.
func TestExcessFallsOnTheLatestLine(t *testing.T) {
	at := monday.Add(9 * time.Hour)
	next := priced
	next.PeriodStartsAt = monday.Add(9*time.Hour + 2*time.Minute)
	out, err := Excess([]Charging{{Def: fiveHours}}, []ChargeUse{use(at, 80), {At: at, Line: next, Units: 50}, {At: at, Units: 10}}, ChargeGrid([]Definition{fiveHours}, "tokens"), at)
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
