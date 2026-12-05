package moneyutil

import (
	"testing"

	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/currency"
)

func TestWireDecimalHelpers(t *testing.T) {
	u, err := currency.Unit("CREDITS", "Credits", "CR", 2)
	if err != nil {
		t.Fatalf("currency.Unit: %v", err)
	}
	reg, err := currency.NewRegistry([]currency.Units{u})
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}

	if got := FormatWire(9_990_000, "USD"); got != "9.99" {
		t.Fatalf("FormatWire USD = %q, want 9.99", got)
	}
	if got := FormatWire(5_000_000, "JPY"); got != "500" {
		t.Fatalf("FormatWire JPY = %q, want 500", got)
	}
	if got := FormatWire(1_500_000_000, "SOL"); got != "1.5" {
		t.Fatalf("FormatWire SOL = %q, want 1.5", got)
	}
	if got := FormatWireIn(reg, 1250, "CREDITS"); got != "12.5" {
		t.Fatalf("FormatWireIn CREDITS = %q, want 12.5", got)
	}
	if got := FormatUnitWire(reg, 250_000, "api_calls"); got != "0.25" {
		t.Fatalf("FormatUnitWire meter = %q, want 0.25", got)
	}
	if got := FormatUnitWire(reg, 1250, "CREDITS"); got != "12.5" {
		t.Fatalf("FormatUnitWire CREDITS = %q, want 12.5", got)
	}

	if n, err := ParseWire("USD", "9.99"); err != nil || n != 9_990_000 {
		t.Fatalf("ParseWire USD = %d, %v", n, err)
	}
	if n, err := ParseWireIn(reg, "CREDITS", "12.50"); err != nil || n != 1250 {
		t.Fatalf("ParseWireIn CREDITS = %d, %v", n, err)
	}
	if _, err := ParseWireIn(reg, "CREDITS", "12.501"); err == nil {
		t.Fatalf("ParseWireIn CREDITS excess precision: want error")
	}
	if n, err := ParseUnitWire(reg, "api_calls", "0.25"); err != nil || n != 250_000 {
		t.Fatalf("ParseUnitWire meter = %d, %v", n, err)
	}

	usd, _ := LookupCurrency("USD")
	if got := FormatDecimalDisplay(catalog.Decimal("12.5"), usd); got != "12.50 USD" {
		t.Fatalf("FormatDecimalDisplay USD = %q, want 12.50 USD", got)
	}
	if got := FormatDecimalDisplay(catalog.Decimal("12.5"), u); got != "12.50 CREDITS" {
		t.Fatalf("FormatDecimalDisplay CREDITS = %q, want 12.50 CREDITS", got)
	}
}
