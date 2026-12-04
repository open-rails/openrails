// Package revenue computes revenue on read from the billing record: paid
// invoice lines with their service periods, the payments and reversals that
// fund them, and wallet grants with their wallet transactions. Nothing here
// writes: the figures are a function of append-only facts, so a past month
// reads the same every time. Amounts are int64 native units; products and
// ratios are floored in 128 bits and spread with cumulative rounding.
package revenue

import (
	"math/big"
	"math/bits"
)

// Share is ⌊f × num ÷ den⌋ in 128 bits: 0 for a non-positive part, all of f
// from num ≥ den.
func Share(f, num, den int64) int64 {
	if f <= 0 || num <= 0 || den <= 0 {
		return 0
	}
	if num >= den {
		return f
	}
	hi, lo := bits.Mul64(uint64(f), uint64(num))
	q, _ := bits.Div64(hi, lo, uint64(den))
	return int64(q) // #nosec G115 -- q < f
}

// Spread divides amount over weights in proportion, rounding cumulatively so
// the parts sum to amount exactly; a part never exceeds its weight when amount
// does not exceed their sum. Negative weights count as zero.
func Spread(amount int64, weights []int64) []int64 {
	parts := make([]int64, len(weights))
	var total int64
	for _, w := range weights {
		total += max(w, 0)
	}
	if amount <= 0 || total <= 0 {
		return parts
	}
	var before, given int64
	for i, w := range weights {
		before += max(w, 0)
		upto := Share(amount, before, total)
		if before >= total {
			upto = amount
		}
		parts[i] = upto - given
		given = upto
	}
	return parts
}

// MulDiv is ⌊a × b ÷ c⌋ for non-negative a, b and positive c, exact past int64.
func MulDiv(a, b, c int64) int64 {
	if a <= 0 || b <= 0 || c <= 0 {
		return 0
	}
	p := new(big.Int).Mul(big.NewInt(a), big.NewInt(b))
	return p.Quo(p, big.NewInt(c)).Int64()
}

// Worth is what remaining of a grant's units are worth when units were bought
// for paid: paid less the money of the units drawn, rounded down, so drawing
// every unit releases exactly paid. A gift (paid 0) is worth nothing.
func Worth(paid, units, remaining int64) int64 {
	if paid <= 0 || units <= 0 {
		return 0
	}
	remaining = min(max(remaining, 0), units)
	return paid - MulDiv(paid, units-remaining, units)
}

func sum(parts []int64) int64 {
	var s int64
	for _, p := range parts {
		s += p
	}
	return s
}
