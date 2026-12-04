package checkout

import (
	"testing"
	"time"
)

// TestProrationWholeMinorUnits pins proration at the rail's minor unit: whole
// cents for USD, whole yen and won, credit rounded up and a charge down.
func TestProrationWholeMinorUnits(t *testing.T) {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		amount        PriceAmount
		period        time.Duration
		credit, share int64
	}{
		{PriceAmount{Micros: 10_000_000, Currency: "USD"}, 3 * time.Hour, 3_340_000, 3_330_000},
		{PriceAmount{Micros: 10_000_000, Currency: "JPY"}, 3 * time.Hour, 3_340_000, 3_330_000},
		{PriceAmount{Micros: 150_000_000, Currency: "KRW"}, 7 * time.Hour, 21_430_000, 21_420_000},
	} {
		credit, err := prorateCredit(c.amount, time.Hour, c.period)
		if err != nil || credit != c.credit {
			t.Errorf("prorateCredit(%+v) = %d, %v; want %d", c.amount, credit, err, c.credit)
		}
		end := start.Add(c.period)
		share, err := QuoteSeatIncrease(c.amount, start, end, end.Add(-time.Hour))
		if err != nil || share != c.share {
			t.Errorf("QuoteSeatIncrease(%+v) = %d, %v; want %d", c.amount, share, err, c.share)
		}
	}
}
