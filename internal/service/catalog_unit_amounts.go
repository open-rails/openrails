package service

import (
	"context"
	"maps"
	"math"
	"slices"

	catalogwire "github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/currency"
	"github.com/open-rails/openrails/internal/modules/merchantconfig"
	"github.com/open-rails/openrails/internal/shared/apperr"
)

// A document writes a merchant's unit to catalog.UnitScale places, and its
// declaration holds millionths of the unit; OpenRails stores a unit's
// amounts in its declared scale. documentUnits rescales a document's unit
// amounts: to the declared scale as it applies, back as one is written. A
// unit the merchant does not declare is left for checkCatalogUnits to refuse.
func (s *Service) documentUnits(ctx context.Context, app *catalogwire.Application, applying bool) error {
	var registry *currency.Registry
	rescale := func(field string, code catalogwire.Currency, v *int64) error {
		if *v == 0 || !currency.IsUnitCode(string(code)) {
			return nil
		}
		if registry == nil {
			r, err := merchantconfig.NewStore(s.rt.DB).Registry(ctx)
			if err != nil {
				return err
			}
			registry = &r
		}
		unit, ok := registry.Unit(string(code))
		if !ok {
			return nil
		}
		factor := int64(math.Pow10(catalogwire.UnitScale - unit.Decimals))
		switch {
		case !applying && (*v > math.MaxInt64/factor || *v < math.MinInt64/factor):
			return apperr.Invalidf("%s: %d %s is past what a document writes", field, *v, code)
		case !applying:
			*v *= factor
		case *v%factor != 0:
			return apperr.Invalidf("%s %q: %s counts %d decimal places", field, catalogwire.Amount{Value: *v, Currency: code}.String(), code, unit.Decimals).WithParam(field)
		default:
			*v /= factor
		}
		return nil
	}
	for _, key := range slices.Sorted(maps.Keys(app.Products)) {
		product := app.Products[key]
		at := "products." + key
		if grant := product.CreditGrant; grant.Set && !grant.Null && grant.Value.Amount != nil {
			if err := rescale(at+".credit_grant.amount", grant.Value.Currency, grant.Value.Amount); err != nil {
				return err
			}
		}
		for _, name := range slices.Sorted(maps.Keys(product.Prices)) {
			price, field := product.Prices[name], at+".prices."+name
			code := price.Currency.Value
			if fixed := price.ApplyFixedPrice; fixed != nil {
				if fixed.UnitAmount.Set && !fixed.UnitAmount.Null {
					if err := rescale(field+".fixed.amount", code, &fixed.UnitAmount.Value); err != nil {
						return err
					}
				}
				if bounds := &fixed.CustomerAmount; bounds.Set && !bounds.Null {
					for _, v := range []*int64{&bounds.Value.MinAmount, &bounds.Value.MaxAmount} {
						if err := rescale(field+".fixed.customer_amount", code, v); err != nil {
							return err
						}
					}
				}
			}
			if price.Metered != nil {
				if err := price.Metered.Pricing.EachAmount(func(v *int64) error { return rescale(field+".metered", code, v) }); err != nil {
					return err
				}
			}
		}
	}
	return nil
}
