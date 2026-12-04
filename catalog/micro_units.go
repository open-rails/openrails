package catalog

import (
	"fmt"
	"strconv"
	"strings"
)

// Unit is one unit of a meter in micro-units. Every quantity OpenRails
// counts is an int64 of micro-units, millionths of its meter's unit, as money
// counts native units: 0.25 GB-hours is 250000, and a count meter counts an
// event as Unit. The API carries a quantity as that integer in a decimal
// string; a document writes it in the meter's unit, to UnitScale places.
const Unit int64 = 1_000_000

// ParseQuantity reads a decimal in a meter's unit, written as a JSON number
// or a numeric string writes it ("0.25", "1e3", "2.50"), exactly into
// micro-units, never through floating point. A negative value, more than
// UnitScale decimal places (trailing zeros are none) or more micro-units
// than an int64 holds is refused.
func ParseQuantity(text string) (int64, error) {
	s := strings.TrimSpace(text)
	negative := strings.HasPrefix(s, "-")
	mantissa, exponent, hasExponent := strings.Cut(strings.ToLower(strings.TrimPrefix(s, "-")), "e")
	whole, fraction, point := strings.Cut(mantissa, ".")
	if whole == "" || point && fraction == "" || !digits(whole) || !digits(fraction) {
		return 0, fmt.Errorf("%q is not a decimal number", text)
	}
	shift := UnitScale - len(fraction)
	if hasExponent {
		e, err := strconv.Atoi(exponent)
		if err != nil || e > 1<<16 || e < -(1<<16) {
			return 0, fmt.Errorf("%q is not a decimal number", text)
		}
		shift += e
	}
	n := strings.TrimLeft(whole+fraction, "0")
	switch {
	case n == "":
		return 0, nil
	case negative:
		return 0, fmt.Errorf("%q is negative", text)
	case shift < 0 && (len(n)+shift <= 0 || strings.Trim(n[len(n)+shift:], "0") != ""):
		return 0, fmt.Errorf("%q has more than %d decimal places", text, UnitScale)
	case shift < 0:
		n = n[:len(n)+shift]
	case len(n)+shift > 19:
		return 0, fmt.Errorf("%q is more than %s", text, FormatQuantity(maxQuantity))
	default:
		n += strings.Repeat("0", shift)
	}
	v, err := strconv.ParseInt(n, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("%q is more than %s", text, FormatQuantity(maxQuantity))
	}
	return v, nil
}

const maxQuantity = int64(^uint64(0) >> 1)

// FormatQuantity writes micro-units as the shortest exact decimal in the
// meter's unit: 250000 is "0.25".
func FormatQuantity(micro int64) string {
	sign := ""
	u := uint64(micro)
	if micro < 0 {
		sign, u = "-", uint64(-(micro + 1))+1
	}
	text := strconv.FormatUint(u, 10)
	if len(text) <= UnitScale {
		text = strings.Repeat("0", UnitScale-len(text)+1) + text
	}
	whole, fraction := text[:len(text)-UnitScale], strings.TrimRight(text[len(text)-UnitScale:], "0")
	if fraction == "" {
		return sign + whole
	}
	return sign + whole + "." + fraction
}
