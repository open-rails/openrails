package service

import (
	"context"
	"strings"

	"github.com/google/uuid"
	"github.com/open-rails/openrails/billing"
	catalogwire "github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/currency"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/shared/apperr"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

func normalizeCreditGrant(spec *catalogwire.CreditGrantSpec) (*catalogwire.CreditGrantSpec, error) {
	if spec == nil {
		return nil, nil
	}
	out := *spec
	out.Currency = catalogwire.Currency(moneyutil.NormalizeCurrency(string(out.Currency)))
	if !currency.IsUnitCode(string(out.Currency)) {
		if moneyutil.ValidateCurrency(string(out.Currency)) == nil {
			return nil, apperr.Invalidf("credit_grant.currency %s is a real currency, which no wallet holds: declare a unit in settings.currencies (for example CREDITS) and grant that", out.Currency).WithParam("credit_grant.currency")
		}
		return nil, apperr.Invalidf("credit_grant.currency %q is not one of the merchant's units", out.Currency).WithParam("credit_grant.currency")
	}
	if (out.Amount != nil) == out.FromPayment {
		return nil, apperr.Invalidf("credit_grant requires exactly one of amount or from_payment")
	}
	if price := out.UnitPrice; price != nil {
		code := moneyutil.NormalizeCurrency(string(price.Currency))
		if !out.FromPayment {
			return nil, apperr.Invalidf("credit_grant.unit_price prices the units a from_payment grant buys; a pack names its amount").WithParam("credit_grant.unit_price")
		}
		if _, err := currency.ForPrice(code); err != nil {
			return nil, apperr.Invalidf("credit_grant.unit_price: %v", err)
		}
		if price.Amount <= 0 {
			return nil, apperr.Invalidf("credit_grant.unit_price must be positive")
		}
		out.UnitPrice = &catalogwire.UnitPrice{Amount: price.Amount, Currency: catalogwire.Currency(code)}
	}
	// A top-up grants what was paid divided by one unit's price.
	if out.FromPayment && out.UnitPrice == nil {
		return nil, apperr.Invalidf("credit_grant.from_payment names what one unit costs in a real currency (unit_price)").WithParam("credit_grant.unit_price")
	}
	if out.Amount != nil {
		if *out.Amount <= 0 {
			return nil, apperr.Invalidf("credit_grant.amount must be positive")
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

func validateCreditPrice(credit *catalogwire.CreditGrantSpec, price billing.CreatePriceParams) error {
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
		return apperr.Invalidf("a recurring price grants no credit_grant: credits a plan delivers each period are an allowance with a credits amount and an entitlement: level").WithParam("credit_grant")
	}
	if currency.IsUnitCode(string(price.Currency)) {
		return apperr.Invalidf("a credit product is bought with money, never with a merchant's unit")
	}
	// Any currency buys a pack, at the pack's amount; a top-up is sold in
	// its unit price's currency.
	if credit.FromPayment {
		if _, code, err := credit.UnitPriceAmount(); err != nil || !strings.EqualFold(string(code), string(price.Currency)) {
			return apperr.Invalidf("a credit_grant.from_payment product is sold in its unit_price's currency")
		}
	}
	if price.CustomerAmount != nil && !credit.FromPayment {
		return apperr.Invalidf("customer_amount requires credit_grant.from_payment")
	}
	if price.CustomerAmount == nil && price.UnitAmount <= 0 {
		return apperr.Invalidf("purchased credit prices must have a positive amount")
	}
	return nil
}

// Validate available prices against the current benefit. Historical prices stay
// intact; reactivation checks their compatibility before making them available.
func (s *Service) validateProductCreditUpdate(ctx context.Context, id billing.ProductID, credit *catalogwire.CreditGrantSpec) error {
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

// listPriceKey is the unit and real currency a pay-any-amount credit product
// is the list price of; ok is false for a pack.
func listPriceKey(credit *catalogwire.CreditGrantSpec) ([2]string, bool) {
	if credit == nil || !credit.FromPayment {
		return [2]string{}, false
	}
	_, code, err := credit.UnitPriceAmount()
	if err != nil {
		return [2]string{}, false
	}
	return [2]string{strings.ToUpper(string(credit.Currency)), string(code)}, true
}

// listPriceTaken refuses a second pay-any-amount product for one unit and
// currency: the first is the unit's list price there.
func listPriceTaken(key [2]string, holder string) error {
	return apperr.Invalidf("credit_grant: product %q is already the list price of %s in %s; a unit has one pay-any-amount product per currency", holder, key[0], key[1]).WithParam("credit_grant.unit_price")
}

// storedListPrices are the merchant's live pay-any-amount products, by the
// unit and currency each is the list price of.
func storedListPrices(ctx context.Context, q *gen.Queries, merchantID uuid.UUID) (map[[2]string]string, error) {
	rows, err := q.ListUnitListPrices(ctx, merchantID)
	if err != nil {
		return nil, err
	}
	out := map[[2]string]string{}
	for _, r := range rows {
		spec := catalogwire.CreditGrantSpec{Currency: catalogwire.Currency(r.Unit), FromPayment: true, UnitPrice: &catalogwire.UnitPrice{Amount: r.Price, Currency: catalogwire.Currency(r.PriceCurrency)}}
		if k, ok := listPriceKey(&spec); ok {
			if _, held := out[k]; !held {
				out[k] = r.Key
			}
		}
	}
	return out, nil
}

// checkListPrice refuses credit on product key when another live product is
// already the list price of its unit in its currency.
func (s *Service) checkListPrice(ctx context.Context, key string, credit *catalogwire.CreditGrantSpec) error {
	k, ok := listPriceKey(credit)
	if !ok {
		return nil
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	held, err := storedListPrices(ctx, s.catalogDatabase().Gen(ctx), mid.UUID())
	if err != nil {
		return err
	}
	if holder, taken := held[k]; taken && holder != key {
		return listPriceTaken(k, holder)
	}
	return nil
}
