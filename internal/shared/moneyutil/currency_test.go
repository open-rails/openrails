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

func TestNativeWholeMinor(t *testing.T) {
	for _, c := range []struct {
		currency string
		amount   int64
		want     int64
	}{
		{"USD", 30_333_333, 30_330_000},
		{"USD", 30_330_000, 30_330_000},
		{"USD", 9_999, 0},
		{"JPY", 12_345, 10_000},
	} {
		got, err := NativeWholeMinor(c.currency, c.amount)
		if err != nil || got != c.want {
			t.Errorf("NativeWholeMinor(%q, %d) = %d, %v; want %d", c.currency, c.amount, got, err, c.want)
		}
	}
	if _, err := NativeWholeMinor("unknown", 1); err == nil {
		t.Error("NativeWholeMinor accepted an unregistered currency")
	}
}
