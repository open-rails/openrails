package moneyutil

import (
	"fmt"
	"math"
	"math/big"
	"strconv"
)

// ConvertAtRate expresses amount in the target currency's internal units, with
// one final ceiling. The rate converts source major units to target major units.
func ConvertAtRate(from, to string, amount int64, rate float64) (int64, error) {
	from, to = NormalizeCurrency(from), NormalizeCurrency(to)
	if amount < 0 {
		return 0, fmt.Errorf("amount must be non-negative")
	}
	fromScale, ok := CurrencyScale(from)
	if !ok {
		return 0, fmt.Errorf("money: unknown currency %q", from)
	}
	toScale, ok := CurrencyScale(to)
	if !ok {
		return 0, fmt.Errorf("money: unknown currency %q", to)
	}
	if amount == 0 || from == to {
		return amount, nil
	}
	ratio, err := ratFromRate(rate)
	if err != nil {
		return 0, err
	}
	// The rate is a float, the amount never is: amount * rate *
	// 10^(toScale-fromScale) is an exact rational with one final ceiling. A
	// float multiply + math.Ceil would round representation error up into a
	// phantom unit.
	v := new(big.Rat).SetInt64(amount)
	v.Mul(v, ratio)
	if shift := toScale - fromScale; shift >= 0 {
		v.Mul(v, new(big.Rat).SetInt(pow10Big(shift)))
	} else {
		v.Quo(v, new(big.Rat).SetInt(pow10Big(-shift)))
	}
	n := ceilRat(v)
	if !n.IsInt64() {
		return 0, fmt.Errorf("converted amount overflows int64")
	}
	return n.Int64(), nil
}

// ratFromRate converts an FX rate to the exact rational of its shortest decimal
// form (1.08 -> 108/100, not the binary double). Past this point no amount
// touches a float.
func ratFromRate(rate float64) (*big.Rat, error) {
	if math.IsNaN(rate) || math.IsInf(rate, 0) || rate <= 0 {
		return nil, fmt.Errorf("invalid fx rate %v", rate)
	}
	r, ok := new(big.Rat).SetString(strconv.FormatFloat(rate, 'g', -1, 64))
	if !ok || r.Sign() <= 0 {
		return nil, fmt.Errorf("invalid fx rate %v", rate)
	}
	return r, nil
}

func pow10Big(n int) *big.Int {
	return new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(n)), nil)
}

// ceilRat returns ceil(r) for r >= 0.
func ceilRat(r *big.Rat) *big.Int {
	q, rem := new(big.Int).QuoRem(r.Num(), r.Denom(), new(big.Int))
	if rem.Sign() > 0 {
		q.Add(q, big.NewInt(1))
	}
	return q
}
