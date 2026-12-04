package catalog

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/open-rails/openrails/internal/currency"
)

// Amount is money, or a merchant's unit, as a person writes it: a plain
// decimal in major units and its currency ("9.99 USD", "0.001 USD",
// "1.5 CREDITS"). Value counts native units: those of a currency's scale in
// OpenRails' registry, a merchant's unit's millionths.
type Amount struct {
	Value    int64
	Currency Currency
}

// UnitScale is the decimal places a merchant's unit is written with: the
// most a unit counts.
const UnitScale = 6

// ParseAmount reads a written amount exactly, never through floating point.
// More decimal places than the currency's scale is refused.
func ParseAmount(s string) (Amount, error) {
	parts := strings.Fields(s)
	if len(parts) != 2 {
		return Amount{}, fmt.Errorf("amount %q needs a decimal value and a currency, as in \"9.99 USD\"", s)
	}
	code := Currency(strings.ToUpper(parts[1]))
	value, err := ParseAmountIn(parts[0], code)
	if err != nil {
		return Amount{}, err
	}
	return Amount{Value: value, Currency: code}, nil
}

// ParseAmountIn reads a plain decimal in a currency's major units: its native
// units.
func ParseAmountIn(value string, code Currency) (int64, error) {
	scale, err := AmountScale(code)
	if err != nil {
		return 0, err
	}
	whole, fraction, point := strings.Cut(value, ".")
	if whole == "" || point && fraction == "" || !digits(whole) || !digits(fraction) {
		return 0, fmt.Errorf("amount %q must be a non-negative plain decimal", value)
	}
	if len(fraction) > scale {
		return 0, fmt.Errorf("amount in %s must have at most %d decimal places", strings.ToUpper(string(code)), scale)
	}
	n := strings.TrimLeft(whole, "0") + fraction + strings.Repeat("0", scale-len(fraction))
	if n == "" {
		return 0, nil
	}
	amount, err := strconv.ParseInt(n, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("amount %q exceeds what %s counts", value, strings.ToUpper(string(code)))
	}
	return amount, nil
}

// AmountScale is the decimal places a currency's amounts are written with:
// its registry scale, or UnitScale for a merchant's unit.
func AmountScale(code Currency) (int, error) {
	if units, ok := currency.Lookup(string(code)); ok {
		return units.Decimals, nil
	}
	if currency.IsUnitCode(string(code)) {
		return UnitScale, nil
	}
	return 0, fmt.Errorf("unknown currency %q; recognized currencies: %s, or a merchant's unit", code, recognizedCurrencies())
}

// String writes the amount as a person reads it: the shortest exact decimal
// and its currency.
func (a Amount) String() string {
	code := strings.ToUpper(string(a.Currency))
	scale, err := AmountScale(Currency(code))
	if err != nil || a.Value < 0 {
		return strconv.FormatInt(a.Value, 10) + " " + code
	}
	digits := strconv.FormatInt(a.Value, 10)
	if len(digits) <= scale {
		digits = strings.Repeat("0", scale-len(digits)+1) + digits
	}
	whole, fraction := digits[:len(digits)-scale], strings.TrimRight(digits[len(digits)-scale:], "0")
	if fraction == "" {
		return whole + " " + code
	}
	return whole + "." + fraction + " " + code
}

func digits(s string) bool {
	for _, d := range s {
		if d < '0' || d > '9' {
			return false
		}
	}
	return true
}

func recognizedCurrencies() string {
	var codes []string
	for _, units := range currency.List() {
		codes = append(codes, units.Code)
	}
	return strings.Join(codes, ", ")
}
