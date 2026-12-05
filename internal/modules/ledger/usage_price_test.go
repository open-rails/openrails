package ledger

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/catalog"
)

// The tests count whole units: u micro-units each.
const u = catalog.Unit

func graduated(first, rest int64, upTo int64) catalog.RatePrice {
	up := catalog.FormatDecimal(upTo, 0)
	return catalog.RatePrice{Model: catalog.ModelTiered, Tiered: &catalog.TieredPrice{Mode: catalog.TierModeGraduated,
		Tiers: []catalog.RateTier{{UpTo: &up, UnitAmount: catalog.FormatDecimal(first, 0)}, {UnitAmount: catalog.FormatDecimal(rest, 0)}}}}
}

func volume(first, rest int64, upTo int64) catalog.RatePrice {
	up := catalog.FormatDecimal(upTo, 0)
	return catalog.RatePrice{Model: catalog.ModelTiered, Tiered: &catalog.TieredPrice{Mode: catalog.TierModeVolume,
		Tiers: []catalog.RateTier{{UpTo: &up, UnitAmount: catalog.FormatDecimal(first, 0)}, {UnitAmount: catalog.FormatDecimal(rest, 0)}}}}
}

func perUnit(amount int64) catalog.RatePrice {
	return catalog.RatePrice{Model: catalog.ModelPerUnit, PerUnit: &catalog.PerUnitPrice{UnitAmount: catalog.FormatDecimal(amount, 0), DivideBy: 1}}
}

// version is the i-th price version of the tests: a, b, ... in order.
func version(i int) uuid.UUID { return uuid.NewSHA1(uuid.Nil, []byte{byte('a' + i)}) }

func versions(cards ...catalog.RatePrice) priceVersions {
	out := priceVersions{}
	base := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	for i, price := range cards {
		out[version(i)] = versionCard{card: ratingCard{Version: version(i), MeterKey: "work", Aggregation: catalog.AggregationSum, Price: price}, order: base.Add(time.Duration(i) * time.Hour)}
	}
	return out
}

// A period's price is of its total, however its usage arrived: a graduated
// price prices the same total the same, a later version prices its own
// quantity on top of the earlier ones', and a volume tier reprices the
// period when its total reaches a cheaper band.
func TestCellPriceIsThePriceOfTheTotal(t *testing.T) {
	p := versions(graduated(10, 5, 100))
	one, err := p.cellPrice("", []versionQuantity{{version: version(0), quantity: 150 * u}})
	require.NoError(t, err)
	require.Equal(t, []int64{100*10 + 50*5}, one)

	// A new version mid-period: the second starts where the first left the
	// period, segment by segment.
	revised := versions(graduated(10, 5, 100), perUnit(2))
	amounts, err := revised.cellPrice("", []versionQuantity{{version: version(1), quantity: 30 * u}, {version: version(0), quantity: 120 * u}})
	require.NoError(t, err)
	require.Equal(t, []int64{100*10 + 20*5, 30 * 2}, amounts, "version order, not the order given")

	// A volume crossing: 90 units cost 90 each; at 110 the whole period
	// costs the cheaper band.
	v := versions(volume(10, 5, 100))
	before, err := v.cellPrice("", []versionQuantity{{version: version(0), quantity: 90 * u}})
	require.NoError(t, err)
	after, err := v.cellPrice("", []versionQuantity{{version: version(0), quantity: 110 * u}})
	require.NoError(t, err)
	require.EqualValues(t, 900, before[0])
	require.EqualValues(t, 550, after[0])

	// A dynamic price charges what was stated.
	d := versions(catalog.RatePrice{Model: catalog.ModelDynamic})
	stated, err := d.cellPrice("", []versionQuantity{{version: version(0), quantity: 7 * u, stated: 450}})
	require.NoError(t, err)
	require.Equal(t, []int64{450}, stated)

	_, err = p.cellPrice("", []versionQuantity{{version: uuid.New(), quantity: 1 * u}})
	require.Error(t, err, "a version not loaded is not priced")
}

// Each price rates its own usage from zero, with its own included units and
// tiers, whichever was made first: a plan change prices the old plan's usage
// on its terms and the new plan's from the change. A price's versions still
// stack on each other.
func TestCellPriceRatesEachPriceOnItsOwn(t *testing.T) {
	basic, pro := uuid.New(), uuid.New()
	base := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	p := priceVersions{
		// Pro's row is the older one.
		version(0): {card: ratingCard{Version: version(0), MeterKey: "work", Price: volume(60, 40, 1000)}, price: priceChain{pro, "work"}, order: base},
		version(1): {card: ratingCard{Version: version(1), MeterKey: "work", Price: perUnit(100)}, price: priceChain{basic, "work"}, order: base.Add(time.Hour)},
		version(2): {card: ratingCard{Version: version(2), MeterKey: "work", Price: perUnit(150)}, price: priceChain{basic, "work"}, order: base.Add(2 * time.Hour)},
	}
	amounts := func(qs ...versionQuantity) map[uuid.UUID]int64 {
		got, err := p.cellPrice("", qs)
		require.NoError(t, err)
		out := map[uuid.UUID]int64{}
		for i, q := range qs {
			out[q.version] = got[i]
		}
		return out
	}
	require.Equal(t, map[uuid.UUID]int64{version(1): 100 * 100, version(0): 900 * 60},
		amounts(versionQuantity{version: version(1), quantity: 100 * u}, versionQuantity{version: version(0), quantity: 900 * u}),
		"Basic's 100 and Pro's 900 each from zero: Pro's 900 is below its volume band")
	require.Equal(t, map[uuid.UUID]int64{version(1): 150 * 100, version(2): 30 * 150, version(0): 1200 * 40},
		amounts(versionQuantity{version: version(0), quantity: 1200 * u}, versionQuantity{version: version(2), quantity: 30 * u}, versionQuantity{version: version(1), quantity: 150 * u}),
		"Basic's second version stacks on its first; Pro's 1200 reach its band, not Basic's usage")
}

// A posting takes the price less the price of what posted before, line by
// line; a volume crossing leaves a negative remainder.
func TestPostingDeltaTakesWhatIsLeft(t *testing.T) {
	period := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	p := versions(volume(10, 5, 100))
	key := lineKey{"work", "", version(0)}
	target, err := p.priceQuantities([]periodQuantity{{period: period, key: key, quantity: 90 * u}})
	require.NoError(t, err)
	lines, amount := postingDelta(target[period], nil)
	require.EqualValues(t, 900, amount)
	require.Len(t, lines, 1)
	posted := map[lineKey]*postingLine{key: &lines[0]}
	again, err := p.priceQuantities([]periodQuantity{{period: period, key: key, quantity: 90 * u}})
	require.NoError(t, err)
	none, amount := postingDelta(again[period], posted)
	require.Empty(t, none)
	require.Zero(t, amount, "a repeated read posts nothing")
	crossed, err := p.priceQuantities([]periodQuantity{{period: period, key: key, quantity: 110 * u}})
	require.NoError(t, err)
	reversal, amount := postingDelta(crossed[period], posted)
	require.EqualValues(t, 550-900, amount)
	require.Equal(t, []postingLine{{key: key, Quantity: 20 * u, Amount: -350}}, reversal)
}

// A zone's days are bounded by its own midnights: Kolkata's fall on the
// half hour of UTC.
func TestLocalDaysAreTheZonesMidnights(t *testing.T) {
	at := func(day, hour, minute int) time.Time { return time.Date(2026, 11, day, hour, minute, 0, 0, time.UTC) }
	kolkata, err := time.LoadLocation("Asia/Kolkata")
	require.NoError(t, err)
	from, to := LocalDays(kolkata, at(1, 20, 0), at(1, 20, 1))
	require.WithinDuration(t, at(1, 18, 30), from, 0, "the Kolkata day 20:00 UTC falls in starts at 18:30 UTC")
	require.WithinDuration(t, at(2, 18, 30), to, 0)
}
