package service

import (
	"context"
	"strings"

	"github.com/open-rails/openrails/billing"
	catalogwire "github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/currency"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/shared/apperr"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

func normalizeCreditGrant(spec *catalogwire.CreditGrantSpec) (*catalogwire.CreditGrantSpec, error) {
	if spec == nil {
		return nil, nil
	}
	out := *spec
	out.Currency = catalogwire.Currency(moneyutil.NormalizeCurrency(string(out.Currency)))
	isUnit := currency.IsUnitCode(string(out.Currency))
	if !isUnit && moneyutil.ValidateCurrency(string(out.Currency)) != nil {
		return nil, apperr.Invalidf("credit_grant.currency %q must be a registered currency or a declared merchant unit", out.Currency).WithParam("credit_grant.currency")
	}
	if (out.Amount != nil) == out.FromPayment {
		return nil, apperr.Invalidf("credit_grant requires exactly one of amount or from_payment")
	}
	if price := out.UnitPrice; price != nil {
		code := moneyutil.NormalizeCurrency(string(price.Currency))
		if !out.FromPayment {
			return nil, apperr.Invalidf("credit_grant.unit_price prices the units a from_payment grant buys; a pack names its amount").WithParam("credit_grant.unit_price")
		}
		if !isUnit {
			return nil, apperr.Invalidf("credit_grant.unit_price: a %s top-up grants what was paid and takes no unit_price", out.Currency).WithParam("credit_grant.unit_price")
		}
		if _, err := currency.ForPrice(code); err != nil {
			return nil, apperr.Invalidf("credit_grant.unit_price: %v", err)
		}
		if _, err := moneyutil.ParseMoney(code, price.Amount); err != nil {
			return nil, apperr.Invalidf("credit_grant.unit_price: %v", err)
		}
		if price.Amount.Sign() <= 0 {
			return nil, apperr.Invalidf("credit_grant.unit_price must be positive")
		}
		out.UnitPrice = &catalogwire.UnitPrice{Amount: price.Amount, Currency: catalogwire.Currency(code)}
	}
	// A unit's top-up grants what was paid divided by one unit's price; a
	// currency's grants what was paid.
	if out.FromPayment && isUnit && out.UnitPrice == nil {
		return nil, apperr.Invalidf("credit_grant.from_payment in a unit names what one unit costs in a real currency (unit_price)").WithParam("credit_grant.unit_price")
	}
	if out.Amount != nil {
		if !out.Amount.Valid() || out.Amount.Sign() <= 0 {
			return nil, apperr.Invalidf("credit_grant.amount must be positive")
		}
		if !isUnit {
			if _, err := moneyutil.ParseMoney(string(out.Currency), *out.Amount); err != nil {
				return nil, apperr.Invalidf("credit_grant.amount: %v", err)
			}
		}
		amount := *out.Amount
		out.Amount = &amount
	}
	days := 365
	if out.ExpiresAfterDays != nil {
		days = *out.ExpiresAfterDays
	}
	if days <= 0 || days > 36500 {
		return nil, apperr.Invalidf("credit_grant.expires_after_days must be between 1 and 36500")
	}
	out.ExpiresAfterDays = &days
	return &out, nil
}

// creditSale is what a credit product's prices must agree with: its credit's
// currency, whether it grants what was paid, and the currency a unit's price
// is in ("" with none).
type creditSale struct {
	currency          catalogwire.Currency
	fromPayment       bool
	unitPriceCurrency catalogwire.Currency
}

func storedCreditSale(c *models.CreditGrant) *creditSale {
	if c == nil {
		return nil
	}
	out := &creditSale{currency: c.Currency, fromPayment: c.FromPayment}
	if c.UnitPrice != nil {
		out.unitPriceCurrency = c.UnitPrice.Currency
	}
	return out
}

func wireCreditSale(c *catalogwire.CreditGrantSpec) *creditSale {
	if c == nil {
		return nil
	}
	out := &creditSale{currency: c.Currency, fromPayment: c.FromPayment}
	if c.UnitPrice != nil {
		out.unitPriceCurrency = c.UnitPrice.Currency
	}
	return out
}

// storedCreditGrant validates a product's credit grant and gives it as its
// row stores it: amounts in native units, a unit's at its declared scale.
func (s *Service) storedCreditGrant(ctx context.Context, spec *catalogwire.CreditGrantSpec) (*models.CreditGrant, error) {
	credit, err := normalizeCreditGrant(spec)
	if err != nil || credit == nil {
		return nil, err
	}
	if err := s.ownUnit(ctx, "credit_grant.currency", string(credit.Currency)); err != nil {
		return nil, err
	}
	reg, err := s.registryFor(ctx, string(credit.Currency))
	if err != nil {
		return nil, err
	}
	stored, err := models.StoredCreditGrant(reg, credit)
	if err != nil {
		return nil, apperr.Invalidf("%v", err).WithParam("credit_grant")
	}
	return stored, nil
}

func validateCreditPrice(credit *creditSale, price billing.CreatePriceParams) error {
	if price.Archived || price.Metered != nil {
		return nil
	}
	if credit == nil {
		if price.CustomerAmount != nil {
			return apperr.Invalidf("customer_amount requires a credit deposit product")
		}
		return nil
	}
	if price.Quantity != nil {
		return apperr.Invalidf("credit products do not support per-seat prices")
	}
	if price.BillingIntervalHours != nil || price.BillingIntervalMonths != nil {
		return apperr.Invalidf("a recurring price grants no credit_grant: credit a plan delivers each period is an allowance with an amount in a currency or unit and an entitlement: level").WithParam("credit_grant")
	}
	if currency.IsUnitCode(string(price.Currency)) {
		return apperr.Invalidf("a credit product is bought with money, never with a merchant's unit")
	}
	// Credit in a currency is sold in it (no FX); a unit's top-up in its
	// unit_price's currency, and a unit's pack in any.
	isUnit := currency.IsUnitCode(string(credit.currency))
	if !isUnit {
		if !strings.EqualFold(string(credit.currency), string(price.Currency)) {
			return apperr.Invalidf("a %s credit product is priced in %s", credit.currency, credit.currency)
		}
	} else if credit.fromPayment {
		if credit.unitPriceCurrency == "" || !strings.EqualFold(string(credit.unitPriceCurrency), string(price.Currency)) {
			return apperr.Invalidf("a credit_grant.from_payment product is sold in its unit_price's currency")
		}
	}
	if price.CustomerAmount != nil && !credit.fromPayment {
		return apperr.Invalidf("customer_amount requires credit_grant.from_payment")
	}
	if price.CustomerAmount == nil && (!price.UnitAmount.Valid() || price.UnitAmount.Sign() <= 0) {
		return apperr.Invalidf("purchased credit prices must have a positive amount")
	}
	return nil
}

// Validate available prices against the current benefit. Historical prices stay
// intact; reactivation checks their compatibility before making them available.
func (s *Service) validateProductCreditUpdate(ctx context.Context, id billing.ProductID, credit *creditSale) error {
	prices, err := s.ListPricesByProduct(ctx, id, true)
	if err != nil {
		return err
	}
	for _, price := range prices {
		if err := validateCreditPrice(credit, billing.CreatePriceParams{Currency: price.Currency, Kind: price.Kind, FixedPriceTerms: price.FixedPriceTerms, Metered: price.Metered}); err != nil {
			return err
		}
	}
	return nil
}
