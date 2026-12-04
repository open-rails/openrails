package ledger

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// A posting prices a period's running total as one total per line, less the
// price of what posted, which is what the period's earlier postings billed:
// two gates' usage at a graduated price crosses the band once, however it
// was split, and a volume tier's fall is a negative line.
func TestAPostingPricesThePeriodsTotalLessWhatPosted(t *testing.T) {
	nov := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	key := lineKey{"work", "", version(0)}
	posted, taken := periodTotals{}, periodTotals{}
	posted.add(nov, key, 80*u, 0)
	taken.add(nov, key, 80*u, 0)
	taken.add(nov, key, 15*u, 0)
	taken.add(nov, key, 15*u, 0)
	require.Equal(t, []periodQuantity{{period: nov, key: key, quantity: 110 * u}}, taken.quantities(nov)) //openrails:testequal values computed from UTC dates, no zone or monotonic reading
	ends := map[time.Time]time.Time{nov: nov.AddDate(0, 1, 0)}

	r := &posting{}
	require.NoError(t, r.priceUsage(versions(graduated(10, 5, 100)), posted, taken, ends))
	require.Equal(t, []postedLine{{periodStartsAt: nov, periodEndsAt: ends[nov], //openrails:testequal values computed from UTC dates, no zone or monotonic reading
		postingLine: postingLine{key: key, Quantity: 30 * u, Amount: 20*10 + 10*5}}}, r.lines, "the band is crossed once, at the period's total")

	r = &posting{}
	require.NoError(t, r.priceUsage(versions(volume(10, 5, 100)), posted, taken, ends))
	spent, credited := r.spent()
	require.Equal(t, [2]int64{0, 800 - 110*5}, [2]int64{spent, credited}, "the fall is credited at the posting that takes it")
}

// One posting holds both signs, and its falls are settled first: a period
// whose price fell is credited, and the rises and running charges are spent
// from the grants and that credit. In a merchant's unit a falling period first
// takes back at most what it forgave before, from its negative lines, and
// what neither the grants nor the credit can take is forgiven across the rising
// periods by their amounts and each period's across its positive lines.
func TestAPostingCreditsFallsBeforeItSpendsRises(t *testing.T) {
	oct, nov := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC), time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	line := func(period time.Time, meter string, amount int64) postedLine {
		return postedLine{periodStartsAt: period, periodEndsAt: period.AddDate(0, 1, 0), postingLine: postingLine{key: lineKey{meter: meter}, Amount: amount}}
	}
	both := func(charges ...postedCharge) *posting {
		return &posting{
			lines:   []postedLine{line(oct, "images", -30), line(nov, "images", 60), line(nov, "words", -20), line(nov, "words", 40)},
			periods: []periodNet{{start: oct, first: 0, last: 1, amount: -30}, {start: nov, first: 1, last: 4, amount: 80}},
			charges: charges,
		}
	}
	r := both(postedCharge{amount: 20, startsAt: nov.Add(time.Hour)})
	spend, credit := r.settle(false, 0, nil)
	require.Equal(t, [2]int64{100, 30}, [2]int64{spend, credit}, "a registry currency forgives nothing")
	require.Equal(t, []int64{0, 0, 0, 0}, forgiven(r))

	// October forgave 12 before: its fall of 30 takes it back first and
	// credits 18; the grants' 20 and that 18 pay 38 of November's 80, and
	// 42 is forgiven over its positive lines, 60:40, to the largest remainder.
	r = both()
	spend, credit = r.settle(true, 20, map[time.Time]int64{oct: 12})
	require.Equal(t, [2]int64{38, 18}, [2]int64{spend, credit})
	require.Equal(t, []int64{-12, 25, 0, 17}, forgiven(r))

	// With empty grants, a fall of 20 pays a rise of 15 and nothing is forgiven.
	small := &posting{
		lines:   []postedLine{line(oct, "images", -20), line(nov, "words", 15)},
		periods: []periodNet{{start: oct, first: 0, last: 1, amount: -20}, {start: nov, first: 1, last: 2, amount: 15}},
	}
	spend, credit = small.settle(true, 0, nil)
	require.Equal(t, [2]int64{15, 20}, [2]int64{spend, credit})
	require.Equal(t, []int64{0, 0}, forgiven(small), "the fall's credit pays the rise")

	r = both(postedCharge{amount: 20, startsAt: nov.Add(time.Hour)})
	cut, through := nov.AddDate(0, 0, 3), nov.AddDate(0, 0, 2)
	shares := r.owedShares(func(end time.Time) time.Time { return earlier(end, cut).Add(-time.Microsecond) }, through.Add(-time.Microsecond))
	require.Equal(t, []owedShare{{source: "metered:images", weight: 60, from: nov, at: cut.Add(-time.Microsecond)}, //openrails:testequal values computed from UTC dates, no zone or monotonic reading
		{source: "metered:words", weight: 40, from: nov, at: cut.Add(-time.Microsecond)},
		{source: runningChargeOwedSource, weight: 20, from: nov.Add(time.Hour), at: through.Add(-time.Microsecond)}}, shares,
		"usage owed per rising period and meter, dated by its period's end and the cut; running charges by their own instant")
}

func forgiven(r *posting) []int64 {
	out := make([]int64, len(r.lines))
	for i, l := range r.lines {
		out[i] = l.forgiven
	}
	return out
}
