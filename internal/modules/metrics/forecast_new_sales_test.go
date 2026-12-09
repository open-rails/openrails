package metrics

import (
	"math"
	"testing"
	"time"
)

func TestFitNewSalesOLS(t *testing.T) {
	const dollar = int64(1_000_000)

	t.Run("empty history", func(t *testing.T) {
		if fit := fitNewSalesOLS(nil, false); fit.ok {
			t.Fatalf("nil daily: got ok=true")
		}
		if fit := fitNewSalesOLS(make([]int64, 90), true); fit.ok {
			t.Fatalf("all-zero daily: got ok=true")
		}
	})

	t.Run("flat daily sales", func(t *testing.T) {
		daily := make([]int64, 90)
		for i := range daily {
			daily[i] = 100 * dollar
		}
		fit := fitNewSalesOLS(daily, true)
		if !fit.ok {
			t.Fatalf("expected ok=true")
		}
		if fit.currentDaily != 100*dollar {
			t.Fatalf("currentDaily = %d, want %d", fit.currentDaily, 100*dollar)
		}
		if math.Abs(fit.trend30d) > 1e-12 {
			t.Fatalf("trend30d = %v, want 0", fit.trend30d)
		}
		var sum30 float64
		for j := range 30 {
			sum30 += fit.projectDay(j)
		}
		if got := int64(math.Round(sum30)); got != 3000*dollar {
			t.Fatalf("30d projection = %d, want %d", got, 3000*dollar)
		}
	})

	t.Run("growing linear trend", func(t *testing.T) {
		// Day 0 = $100, +$1/day -> Day 89 = $189.
		daily := make([]int64, 90)
		for i := range daily {
			daily[i] = (100 + int64(i)) * dollar
		}
		fit := fitNewSalesOLS(daily, true)
		if !fit.ok {
			t.Fatalf("expected ok=true")
		}
		if fit.currentDaily != 189*dollar {
			t.Fatalf("currentDaily = %d, want %d", fit.currentDaily, 189*dollar)
		}
		wantTrend := 30.0 / 144.5
		if math.Abs(fit.trend30d-wantTrend) > 1e-9 {
			t.Fatalf("trend30d = %v, want %v", fit.trend30d, wantTrend)
		}
		// Days 90..119: $190 + $191 + ... + $219 = 30 * (190 + 219) / 2 = $6,135.
		var sum30 float64
		for j := range 30 {
			sum30 += fit.projectDay(j)
		}
		if got := int64(math.Round(sum30)); got != 6135*dollar {
			t.Fatalf("30d projection = %d, want %d", got, 6135*dollar)
		}
	})

	t.Run("declining trend clamps projected days at zero", func(t *testing.T) {
		// Day 0 = $100, -$1/day -> Day 89 = $11.
		// Days 90..100: $10, $9, ..., $0 -> sum = $55. Days 101..119 clamp to $0.
		daily := make([]int64, 90)
		for i := range daily {
			daily[i] = (100 - int64(i)) * dollar
		}
		fit := fitNewSalesOLS(daily, true)
		if !fit.ok {
			t.Fatalf("expected ok=true")
		}
		if fit.currentDaily != 11*dollar {
			t.Fatalf("currentDaily = %d, want %d", fit.currentDaily, 11*dollar)
		}
		if fit.trend30d >= 0 {
			t.Fatalf("trend30d = %v, want negative", fit.trend30d)
		}
		var sum30 float64
		for j := range 30 {
			p := fit.projectDay(j)
			if p < 0 {
				t.Fatalf("day %d projected negative: %v", j, p)
			}
			sum30 += p
		}
		if got := int64(math.Round(sum30)); got != 55*dollar {
			t.Fatalf("30d clamped projection = %d, want %d", got, 55*dollar)
		}
	})

	t.Run("short history trims pre-launch zeros when no earlier sales exist", func(t *testing.T) {
		daily := make([]int64, 90)
		for i := 76; i < 90; i++ {
			daily[i] = 50 * dollar
		}
		fit := fitNewSalesOLS(daily, false)
		if !fit.ok {
			t.Fatalf("expected ok=true")
		}
		if fit.activeDays != 14 {
			t.Fatalf("activeDays = %d, want 14", fit.activeDays)
		}
		if fit.currentDaily != 50*dollar {
			t.Fatalf("currentDaily = %d, want %d", fit.currentDaily, 50*dollar)
		}
		if math.Abs(fit.trend30d) > 1e-12 {
			t.Fatalf("trend30d = %v, want 0 (flat over 14 active days)", fit.trend30d)
		}
	})

	t.Run("single day history projects flat", func(t *testing.T) {
		daily := make([]int64, 90)
		daily[89] = 42 * dollar
		fit := fitNewSalesOLS(daily, false)
		if !fit.ok || fit.activeDays != 1 || fit.currentDaily != 42*dollar || fit.trend30d != 0 {
			t.Fatalf("unexpected single-day fit: %+v", fit)
		}
	})
}

func TestHorizonDaySlots(t *testing.T) {
	from := time.Date(2026, 12, 8, 0, 0, 0, 0, time.UTC)
	to := from.AddDate(0, 0, 30)
	slots := horizonDaySlots(from, to, time.UTC)
	if len(slots) != 30 {
		t.Fatalf("len(slots) = %d, want 30", len(slots))
	}
	for i, s := range slots {
		if s.weight != 1.0 {
			t.Fatalf("slot[%d].weight = %v, want 1.0", i, s.weight)
		}
	}
}
