// Package fx provides foreign exchange rate conversion for billing operations.
package fx

import (
	"context"
	"fmt"
	"time"

	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

func normalizeCurrency(currency string) string {
	return moneyutil.NormalizeCurrency(currency)
}

// Quote represents an FX rate quote from a provider.
type Quote struct {
	// FromCurrency is the source currency (e.g., "EUR").
	FromCurrency string
	// ToCurrency is the target currency.
	ToCurrency string
	// Rate is the conversion rate (multiply source amount by this to get target amount).
	// For EUR->USD with rate 1.08, €10.00 * 1.08 = $10.80
	Rate float64
	// AsOf is when this rate was fetched/valid.
	AsOf time.Time
}

// ConvertAmount rounds a source amount up into the target currency's internal
// units. Enforcement paths use ceil so cross-currency spend cannot under-count
// because of fractional internal-unit conversion.
func ConvertAmount(ctx context.Context, provider *Rates, fromCurrency, toCurrency string, amount int64) (int64, *Quote, error) {
	from := normalizeCurrency(fromCurrency)
	to := normalizeCurrency(toCurrency)
	if err := moneyutil.ValidateCurrency(from); err != nil {
		return 0, nil, err
	}
	if err := moneyutil.ValidateCurrency(to); err != nil {
		return 0, nil, err
	}
	if amount < 0 {
		return 0, nil, fmt.Errorf("amount must be non-negative")
	}
	quote := &Quote{FromCurrency: from, ToCurrency: to, Rate: 1, AsOf: time.Now()}
	if amount == 0 || from == to {
		return amount, quote, nil
	}
	if provider == nil {
		return 0, nil, fmt.Errorf("FX conversion required for %s -> %s but no FX provider configured", from, to)
	}
	q, err := provider.Quote(ctx, from, to)
	if err != nil {
		return 0, nil, err
	}
	if q == nil || q.Rate <= 0 {
		return 0, nil, fmt.Errorf("invalid FX quote for %s -> %s", from, to)
	}
	converted, err := ConvertAtRate(from, to, amount, q.Rate)
	if err != nil {
		return 0, nil, err
	}
	return converted, q, nil
}

// ConvertAtRate expresses amount in the target currency's internal units, with
// one final ceiling. The rate converts source major units to target major units.
func ConvertAtRate(from, to string, amount int64, rate float64) (int64, error) {
	return moneyutil.ConvertAtRate(from, to, amount, rate)
}
