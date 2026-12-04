package ledger

import "testing"

// Two units share one $10 dollar line: GOLD's shortfall holds $3 of it and
// CREDITS' $4. Dollars spend what neither holds; each unit buys with what
// the other leaves, its own shortfall never held against it. One unit
// short $12.50 on the line still buys the whole $10.
func TestLineLeftHoldsEachShortfallOnce(t *testing.T) {
	const dollar = int64(1_000_000)
	shared := map[string]int64{"GOLD": 3 * dollar, "CREDITS": 4 * dollar}
	alone := map[string]int64{"CREDITS": 12*dollar + dollar/2}
	for _, c := range []struct {
		name  string
		holds map[string]int64
		spend string
		want  int64
	}{
		{"dollars", shared, "", 3 * dollar},
		{"credits", shared, "CREDITS", 7 * dollar},
		{"gold", shared, "GOLD", 6 * dollar},
		{"one-unit-buys-the-line", alone, "CREDITS", 10 * dollar},
		{"dollars-behind-one-unit", alone, "", 0},
		{"no-units", nil, "", 10 * dollar},
	} {
		if got := lineLeft(10*dollar, c.holds, c.spend); got != c.want {
			t.Errorf("%s: lineLeft = %d, want %d", c.name, got, c.want)
		}
	}
	// What the line left buys at $0.50 a credit (scale 2): 20 credits.
	if got := (onAccount{currency: "USD", price: dollar / 2, scale: 2}).cost(2000); got != 10*dollar {
		t.Errorf("20 credits cost %d, want %d", got, 10*dollar)
	}
}
