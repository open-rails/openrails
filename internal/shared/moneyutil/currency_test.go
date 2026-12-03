package moneyutil

import (
	"testing"

	"github.com/open-rails/openrails/internal/currency"
)

func TestFormatUnits(t *testing.T) {
	gold, _ := currency.Unit("GOLD", "Gold coins", "", 0)
	credits, _ := currency.Unit("CREDITS", "Credits", "", 2)
	usd, _ := LookupCurrency("USD")
	for _, c := range []struct {
		amount int64
		cur    Currency
		want   string
	}{{400, gold, "400 GOLD"}, {-5, gold, "-5 GOLD"}, {1250, credits, "12.50 CREDITS"}, {1, credits, "0.01 CREDITS"}, {19_990_000, usd, "19.99 USD"}} {
		if got := FormatUnits(c.amount, c.cur); got != c.want {
			t.Errorf("FormatUnits(%d, %s) = %q, want %q", c.amount, c.cur.Code, got, c.want)
		}
	}
}

// TestZeroDecimalRailMinor pins JPY and KRW: a whole yen or won is the rail's
// minor unit, 10^4 native units, and nothing smaller reaches a rail.
func TestZeroDecimalRailMinor(t *testing.T) {
	for _, code := range []string{"JPY", "KRW"} {
		if minor, err := NativeToRailMinorExact(code, 10_000_000); err != nil || minor != 1000 {
			t.Errorf("NativeToRailMinorExact(%s, 10_000_000) = %d, %v; want 1000", code, minor, err)
		}
		if minor, err := NativeToRailMinorExact(code, 10_000_001); err == nil {
			t.Errorf("NativeToRailMinorExact(%s, 10_000_001) = %d; want refused", code, minor)
		}
		if native, err := RailMinorToNative(code, 1000); err != nil || native != 10_000_000 {
			t.Errorf("RailMinorToNative(%s, 1000) = %d, %v; want 10_000_000", code, native, err)
		}
		if minor, err := DecimalToRailMinor(code, "1000.00"); err != nil || minor != 1000 {
			t.Errorf("DecimalToRailMinor(%s, 1000.00) = %d, %v; want 1000", code, minor, err)
		}
		if minor, err := DecimalToRailMinor(code, "1000.5"); err == nil {
			t.Errorf("DecimalToRailMinor(%s, 1000.5) = %d; want refused", code, minor)
		}
	}
	if minor, err := NativeToRailMinorExact("USD", 9_990_000); err != nil || minor != 999 {
		t.Errorf("NativeToRailMinorExact(USD, 9_990_000) = %d, %v; want 999", minor, err)
	}
}
