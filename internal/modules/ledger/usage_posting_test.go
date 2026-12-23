package ledger

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/eventstore"
)

func TestBalanceMovementCrossesAUsagePeriod(t *testing.T) {
	end := time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)
	key := lineKey{"work", "", version(0)}
	usage := newCustomerUsage()
	usage.total.add(end.AddDate(0, -1, 0), key, u, 0)
	usage.total.add(end, key, u, 0)
	p := pendingUsage{usage: usage}
	require.False(t, p.crosses(end, end, end))
	require.True(t, p.crosses(end, end.Add(time.Minute), end))

	usage.posted.add(end, key, u, 0)
	require.False(t, p.crosses(end, end.Add(time.Minute), end))
	p.charges = []gen.BillingUsageSession{{PostedThroughAt: end.Add(-time.Minute), StoppedAt: &end}}
	require.False(t, p.crosses(end, end.Add(time.Minute), end.Add(time.Minute)))
	p.charges[0].StoppedAt = nil
	require.True(t, p.crosses(end, end.Add(time.Minute), end.Add(time.Minute)))
}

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

// One posting holds both signs, and nets its falls against its rises and
// running charges.
func TestAPostingNetsFallsAndRises(t *testing.T) {
	oct, nov := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC), time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	line := func(period time.Time, meter string, amount int64) postedLine {
		return postedLine{periodStartsAt: period, periodEndsAt: period.AddDate(0, 1, 0), postingLine: postingLine{key: lineKey{meter: meter}, Amount: amount}}
	}
	r := &posting{
		lines:   []postedLine{line(oct, "images", -30), line(nov, "images", 60), line(nov, "words", -20), line(nov, "words", 40)},
		periods: []periodNet{{start: oct, first: 0, last: 1, amount: -30}, {start: nov, first: 1, last: 4, amount: 80}},
		charges: []postedCharge{{amount: 20, startsAt: nov.Add(time.Hour)}},
	}
	spend, credit := r.spent()
	require.Equal(t, [2]int64{100, 30}, [2]int64{spend, credit})
	require.Equal(t, int64(70), spend-credit)

	small := &posting{
		lines:   []postedLine{line(oct, "images", -20), line(nov, "words", 15)},
		periods: []periodNet{{start: oct, first: 0, last: 1, amount: -20}, {start: nov, first: 1, last: 2, amount: 15}},
	}
	spend, credit = small.spent()
	require.Equal(t, [2]int64{15, 20}, [2]int64{spend, credit})
	require.Equal(t, int64(-5), spend-credit)
}

func TestBackfillDetailCoversStatementCutAndAllowances(t *testing.T) {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	cut := start.Add(12 * time.Hour)
	price := version(0)
	before := eventstore.UsageEvent{
		OccurredAt: cut.Add(-time.Minute),
		Charges:    []eventstore.UsageCharge{{Meter: "work", PriceID: price, Quantity: 100 * u}},
	}
	after := eventstore.UsageEvent{
		OccurredAt: cut,
		Charges:    []eventstore.UsageCharge{{Meter: "work", PriceID: price, Quantity: 90 * u}},
	}
	billed := []gen.ListUsageInvoiceMeteredLinesRow{{
		Source: ptr("metered:work"), PeriodStartsAt: &start, MeteredQuantity: ptr(int64(10 * u)),
	}}
	history := []eventstore.PeriodUsage{{
		PeriodStartsAt: start, Meter: "work", PriceID: price, Quantity: 100 * u,
	}}
	require.True(t, BackfillDetailCovers(start, cut, cut, []eventstore.UsageEvent{before, after}, history, billed),
		"the allowance leaves only ten of the hundred units billable")
	require.False(t, BackfillDetailCovers(start, cut, cut, []eventstore.UsageEvent{after}, history, billed),
		"usage at the cut does not cover earlier billed usage")

	before.Charges[0].Quantity = 10 * u
	require.False(t, BackfillDetailCovers(start, cut, cut, []eventstore.UsageEvent{before, after}, history, billed),
		"matching the invoice's net quantity does not establish coverage")
}
