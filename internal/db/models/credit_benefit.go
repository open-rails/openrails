package models

import (
	"errors"
	"fmt"
	"math/big"
	"strings"
	"time"

	"github.com/open-rails/openrails/internal/currency"
)

// CreditGrantSnapshot is the prepaid value promised by one accepted payment.
// Admission freezes the amount, currency and expiration policy. First successful
// fulfillment fills the absolute dates, persisted on the immutable payment.
// Nil means the agreement promised no credit; it never falls back to a product.
type CreditGrantSnapshot struct {
	Amount           int64      `json:"amount,string"`
	Currency         string     `json:"currency"`
	ExpiresAfterDays int        `json:"expires_after_days"`
	StartsAt         time.Time  `json:"starts_at,omitzero"`
	ExpiresAt        *time.Time `json:"expires_at,omitempty"`
}

// Validate rejects contradictory or lossy persisted accepted credit terms.
func (s *CreditGrantSnapshot) Validate() error {
	if s == nil {
		return nil
	}
	if s.Amount <= 0 || s.Currency == "" || s.Currency != strings.ToUpper(strings.TrimSpace(s.Currency)) || s.ExpiresAfterDays <= 0 || s.ExpiresAfterDays > 36500 {
		return errors.New("accepted credit benefit is incomplete or invalid")
	}
	if s.StartsAt.IsZero() {
		if s.ExpiresAt != nil {
			return errors.New("unfulfilled credit has an expiration instant")
		}
		return nil
	}
	if !s.StartsAt.Equal(s.StartsAt.Truncate(time.Microsecond)) || s.ExpiresAt == nil || !s.ExpiresAt.Equal(s.StartsAt.AddDate(0, 0, s.ExpiresAfterDays)) {
		return errors.New("fulfilled credit dates contradict accepted expiration policy")
	}
	return nil
}

// AcceptCreditGrant is what a product's credit policy promises for one unit
// of a price in priceCurrency at priceAmount: credit in the price's own
// currency (a pack, or a top-up of what was paid), or an amount of a
// merchant's unit, which any currency buys as a pack, or which a top-up
// grants as the payment divided by its unit price (in the price's currency,
// rounded down), at the unit's scale unitScale. Credit is bought with money,
// never with a merchant's unit.
func AcceptCreditGrant(policy *CreditGrant, priceCurrency string, priceAmount int64, unitScale int) (*CreditGrantSnapshot, error) {
	if policy == nil {
		return nil, nil
	}
	code := strings.ToUpper(strings.TrimSpace(string(policy.Currency)))
	priceCurrency = strings.ToUpper(strings.TrimSpace(priceCurrency))
	if currency.IsUnitCode(priceCurrency) {
		return nil, errors.New("credit is bought with money, never with a merchant's unit")
	}
	isUnit := currency.IsUnitCode(code)
	if !isUnit {
		if _, ok := currency.Lookup(code); !ok {
			return nil, fmt.Errorf("unknown credit currency %q", code)
		}
		if code != priceCurrency {
			return nil, fmt.Errorf("a %s credit product is priced in %s, not %s", code, code, priceCurrency)
		}
	}
	var amount int64
	switch {
	case policy.Amount != nil:
		amount = *policy.Amount
	case policy.FromPayment && !isUnit:
		if policy.UnitPrice != nil {
			return nil, fmt.Errorf("a %s top-up grants what was paid and takes no unit_price", code)
		}
		amount = priceAmount
	case policy.FromPayment:
		unitPrice, unitCurrency, err := policy.UnitPriceAmount()
		if err != nil {
			return nil, err
		}
		switch {
		case !strings.EqualFold(string(unitCurrency), priceCurrency):
			return nil, fmt.Errorf("a top-up of %s is quoted in %s and paid in %s: it is paid in its unit price's currency", code, unitCurrency, priceCurrency)
		case unitPrice <= 0:
			return nil, fmt.Errorf("a top-up of %s has no positive unit price", code)
		case unitScale < 0 || unitScale > currency.MaxUnitScale:
			return nil, fmt.Errorf("a top-up of %s: scale %d is outside 0 to %d", code, unitScale, currency.MaxUnitScale)
		}
		units := new(big.Int).Mul(big.NewInt(priceAmount), new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(unitScale)), nil))
		units.Quo(units, big.NewInt(unitPrice))
		if !units.IsInt64() {
			return nil, errors.New("a top-up's credit overflows")
		}
		amount = units.Int64()
	default:
		return nil, errors.New("credit benefit requires an amount or from_payment")
	}
	days := 365
	if policy.ExpiresAfterDays != nil {
		days = *policy.ExpiresAfterDays
	}
	out := &CreditGrantSnapshot{Amount: amount, Currency: code, ExpiresAfterDays: days}
	return out, out.Validate()
}

// CreditCut reports whether a promise of next gives less than accepted: none
// where there was some, another currency, a smaller amount or a shorter
// expiry.
func CreditCut(accepted, next *CreditGrantSnapshot) bool {
	switch {
	case accepted == nil:
		return false
	case next == nil:
		return true
	}
	return next.Currency != accepted.Currency || next.Amount < accepted.Amount || next.ExpiresAfterDays < accepted.ExpiresAfterDays
}
