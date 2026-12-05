package moneyutil

import (
	"testing"

	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/currency"
)

func TestWireDecimals(t *testing.T) {
	u, err := currency.Unit("CREDITS", "Credits", "CR", 2)
	if err != nil {
		t.Fatal(err)
	}
	reg, err := currency.NewRegistry([]currency.Units{u})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		reg    currency.Registry
		native int64
		code   string
		want   catalog.Decimal
	}{
		{currency.Registry{}, 9_990_000, "USD", "9.99"},
		{currency.Registry{}, 5_000_000, "JPY", "500"},
		{currency.Registry{}, 1_500_000_000, "SOL", "1.5"},
		{reg, 1250, "CREDITS", "12.5"},
		{reg, 9_990_000, "USD", "9.99"},
	} {
		got, err := FormatWire(c.reg, c.native, c.code)
		if err != nil || got != c.want {
			t.Errorf("FormatWire(%d %s) = %q, %v; want %q", c.native, c.code, got, err, c.want)
		}
		back, err := ParseWire(c.reg, c.code, got)
		if err != nil || back != c.native {
			t.Errorf("ParseWire(%s %q) = %d, %v", c.code, got, back, err)
		}
	}
	for _, code := range []string{"CREDITS", "GOLD", "XYZ"} {
		if _, err := FormatMoney(100, code); err == nil {
			t.Errorf("FormatMoney(%s): no error for a code the registry does not hold", code)
		}
		if _, err := ParseMoney(code, "1"); err == nil {
			t.Errorf("ParseMoney(%s): no error for a code the registry does not hold", code)
		}
	}
	if _, err := FormatWire(reg, 1, "GOLD"); err == nil {
		t.Error("FormatWire: an undeclared unit took a scale")
	}
	if _, err := ParseWire(reg, "CREDITS", "12.501"); err == nil {
		t.Error("ParseWire: more places than the unit counts")
	}
	if got, err := FormatLineWire(reg, 250_000, "api_calls"); err != nil || got != "0.25" {
		t.Errorf("FormatLineWire meter = %q, %v", got, err)
	}
	if got, err := FormatLineWire(reg, 1250, "CREDITS"); err != nil || got != "12.5" {
		t.Errorf("FormatLineWire CREDITS = %q, %v", got, err)
	}
	if _, err := FormatLineWire(reg, 1, "GOLD"); err == nil {
		t.Error("FormatLineWire: an undeclared unit read as a meter's")
	}
	if n, err := ParseLineWire(reg, "api_calls", "0.25"); err != nil || n != 250_000 {
		t.Errorf("ParseLineWire meter = %d, %v", n, err)
	}
	usd, _ := LookupCurrency("USD")
	if got := FormatDecimalDisplay("12.5", usd); got != "12.50 USD" {
		t.Errorf("FormatDecimalDisplay = %q", got)
	}
}
