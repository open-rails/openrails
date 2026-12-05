package models

import (
	"errors"
	"fmt"
	"math/big"
	"strings"
	"time"

	"github.com/open-rails/openrails/catalog"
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
// of a price in priceCurrency at priceAmount: either a closed-loop billing
// credit in the same ISO registry currency (fixed pack or 1:1 from_payment),
// or an amount of a merchant's unit (which any real currency buys as a pack,
// or which a top-up grants as the payment divided by its unit price, rounded
// down, at unitScale). Credit packs are always bought with real money on a
// payment rail, never with existing billing credits or merchant units.
func AcceptCreditGrant(policy *catalog.CreditGrantSpec, priceCurrency string, priceAmount int64, unitScale int) (*CreditGrantSnapshot, error) {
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
			return nil, fmt.Errorf("a %s billing credit product must be priced in %s, not %s", code, code, priceCurrency)
		}
	}
	var amount int64
	switch {
	case policy.Amount != nil:
		scale := unitScale
		if !isUnit {
			cur, _ := currency.Lookup(code)
			scale = cur.Decimals
		} else if scale < 0 || scale > currency.MaxUnitScale {
			return nil, fmt.Errorf("credit pack of %s: scale %d is outside 0 to %d", code, scale, currency.MaxUnitScale)
		}
		parsed, err := policy.Amount.ParseInt64(scale)
		if err != nil {
			return nil, fmt.Errorf("credit_grant.amount: %w", err)
		}
		amount = parsed
	case policy.FromPayment && !isUnit:
		if policy.UnitPrice != nil {
			return nil, fmt.Errorf("a %s from_payment billing credit grants 1:1 with the payment and takes no unit_price", code)
		}
		amount = priceAmount
	case policy.FromPayment:
		unitPriceDec, unitCurrency, err := policy.UnitPriceAmount()
		if err != nil {
			return nil, err
		}
		if !strings.EqualFold(string(unitCurrency), priceCurrency) {
			return nil, fmt.Errorf("a top-up of %s is quoted in %s and paid in %s: it is paid in its unit price's currency", code, unitCurrency, priceCurrency)
		}
		priceCur, ok := currency.Lookup(priceCurrency)
		if !ok {
			return nil, fmt.Errorf("unknown price currency %q", priceCurrency)
		}
		unitPrice, err := unitPriceDec.ParseInt64(priceCur.Decimals)
		if err != nil {
			return nil, fmt.Errorf("a top-up of %s has invalid unit price: %w", code, err)
		}
		switch {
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
