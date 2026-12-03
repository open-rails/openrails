package nmi

import (
	"testing"

	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

// TestWireAmount pins NMI's amount at each scale: major units with the
// currency's decimals, x.xx kept for a zero-decimal currency.
func TestWireAmount(t *testing.T) {
	for _, c := range []struct {
		minor    moneyutil.Cents
		currency string
		want     string
	}{
		{999, "USD", "9.99"}, {5, "USD", "0.05"}, {100, "EUR", "1.00"},
		{1000, "JPY", "1000.00"}, {1, "JPY", "1.00"}, {400, "JPY", "400.00"},
		{15000, "KRW", "15000.00"},
	} {
		got, err := WireAmount(c.minor, c.currency)
		if err != nil || got != c.want {
			t.Errorf("WireAmount(%d, %s) = %q, %v; want %q", c.minor, c.currency, got, err, c.want)
		}
	}
	for _, currency := range []string{"SOL", "USDC", "XYZ"} {
		if got, err := WireAmount(100, currency); err == nil {
			t.Errorf("WireAmount(100, %s) = %q; want refused", currency, got)
		}
	}
}
