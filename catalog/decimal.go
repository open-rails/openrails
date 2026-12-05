package catalog

import (
	"fmt"
	"strconv"
	"strings"
)

// Decimal is an exact major-unit base-10 decimal string as carried on the wire
// and in the Go SDK ("9.99", "10", "0.0001", "0", "-5.5", "0.25").
//
// OpenRails formats values as the shortest exact plain decimal with no trailing
// zeros, no scientific notation, and no leading "+". Parsing accepts strict
// base-10 decimals with trailing zeros past the target scale only when all
// excess digits are zero; non-zero digits past scale or values outside int64
// are refused.
type Decimal string

// FormatDecimal formats a native-unit int64 at scale decimal places into its
// shortest exact plain decimal representation. Safe for math.MinInt64.
func FormatDecimal(native int64, scale int) Decimal {
	if native == 0 {
		return "0"
	}
	text := strconv.FormatInt(native, 10)
	if scale <= 0 {
		return Decimal(text)
	}
	sign := ""
	if text[0] == '-' {
		sign, text = "-", text[1:]
	}
	if len(text) <= scale {
		text = strings.Repeat("0", scale-len(text)+1) + text
	}
	whole := text[:len(text)-scale]
	fraction := strings.TrimRight(text[len(text)-scale:], "0")
	if fraction == "" {
		return Decimal(sign + whole)
	}
	return Decimal(sign + whole + "." + fraction)
}

// ParseInt64 parses d as an exact base-10 decimal scaled by 10^scale into an
// int64 without floating point or rounding. Trailing zeros past scale are
// accepted only if every excess digit is '0'.
func (d Decimal) ParseInt64(scale int) (int64, error) {
	if scale < 0 {
		return 0, fmt.Errorf("invalid decimal scale %d", scale)
	}
	raw := string(d)
	if raw == "" {
		return 0, fmt.Errorf("decimal value is empty")
	}
	digitsPart, neg := strings.CutPrefix(raw, "-")
	whole, fraction, hasDot := strings.Cut(digitsPart, ".")
	if whole == "" || (hasDot && fraction == "") || !digits(whole) || !digits(fraction) {
		return 0, fmt.Errorf("invalid decimal %q", raw)
	}
	if len(fraction) > scale {
		if strings.Trim(fraction[scale:], "0") != "" {
			if scale == 0 {
				return 0, fmt.Errorf("decimal %q must be a whole number", raw)
			}
			return 0, fmt.Errorf("decimal %q has more than %d decimal places", raw, scale)
		}
		fraction = fraction[:scale]
	}
	scaled := strings.TrimLeft(whole, "0") + fraction + strings.Repeat("0", scale-len(fraction))
	scaled = strings.TrimLeft(scaled, "0")
	if scaled == "" {
		return 0, nil
	}
	if neg {
		scaled = "-" + scaled
	}
	v, err := strconv.ParseInt(scaled, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("decimal %q overflows int64 at scale %d", raw, scale)
	}
	return v, nil
}

// FormatQuantity writes micro-units as the shortest exact decimal in the
// meter's unit: 250000 is "0.25".
func FormatQuantity(micro int64) Decimal {
	return FormatDecimal(micro, UnitScale)
}

// ParseQuantity parses d as an exact meter quantity in micro-units (UnitScale).
func (d Decimal) ParseQuantity() (int64, error) {
	return d.ParseInt64(UnitScale)
}

// Valid reports whether d is a syntactically valid strict base-10 decimal
// matching ^-?[0-9]+(\.[0-9]+)?$.
func (d Decimal) Valid() bool {
	raw := string(d)
	if raw == "" {
		return false
	}
	digitsPart, _ := strings.CutPrefix(raw, "-")
	whole, fraction, hasDot := strings.Cut(digitsPart, ".")
	return whole != "" && (!hasDot || fraction != "") && digits(whole) && digits(fraction)
}

// Sign returns -1 if d < 0, +1 if d > 0, and 0 if d == 0 or invalid.
func (d Decimal) Sign() int {
	if !d.Valid() {
		return 0
	}
	digitsPart, neg := strings.CutPrefix(string(d), "-")
	for i := 0; i < len(digitsPart); i++ {
		if digitsPart[i] >= '1' && digitsPart[i] <= '9' {
			if neg {
				return -1
			}
			return 1
		}
	}
	return 0
}

// IsZero reports whether d is a valid decimal equal to zero.
func (d Decimal) IsZero() bool {
	return d.Valid() && d.Sign() == 0
}

// String returns the underlying decimal string.
func (d Decimal) String() string {
	return string(d)
}
