package service

import (
	"context"
	"maps"
	"math"
	"slices"

	"github.com/open-rails/openrails/billing"
	catalogwire "github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/currency"
	"github.com/open-rails/openrails/internal/modules/merchantconfig"
	"github.com/open-rails/openrails/internal/shared/apperr"
)

// A document writes a merchant's unit to catalog.UnitScale places, and its
// declaration holds millionths of the unit; OpenRails stores a unit's
// amounts in its declared scale. documentUnits rescales a document's unit
// amounts: to the declared scale as it applies, back as one is written, and
// answers the scales it used, by code. A unit the merchant does not declare
// is left for checkCatalogUnits to refuse.
func (s *Service) documentUnits(ctx context.Context, app *catalogwire.Application, applying bool) (map[string]int, error) {
	var registry *currency.Registry
	used := map[string]int{}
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
		used[string(code)] = unit.Decimals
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
				return nil, err
			}
		}
		for _, name := range slices.Sorted(maps.Keys(product.Prices)) {
			price, field := product.Prices[name], at+".prices."+name
			code := price.Currency.Value
			if fixed := price.ApplyFixedPrice; fixed != nil {
				if fixed.UnitAmount.Set && !fixed.UnitAmount.Null {
					if err := rescale(field+".fixed.amount", code, &fixed.UnitAmount.Value); err != nil {
						return nil, err
					}
				}
				if bounds := &fixed.CustomerAmount; bounds.Set && !bounds.Null {
					for _, v := range []*int64{&bounds.Value.MinAmount, &bounds.Value.MaxAmount} {
						if err := rescale(field+".fixed.customer_amount", code, v); err != nil {
							return nil, err
						}
					}
				}
			}
			if price.Metered != nil {
				if err := price.Metered.Pricing.EachAmount(func(v *int64) error { return rescale(field+".metered", code, v) }); err != nil {
					return nil, err
				}
			}
		}
	}
	return used, nil
}

// sameUnitScales refuses an application whose units were rescaled after its
// amounts were: run under the catalog lock, which a settings edit rescaling a
// unit also takes.
func (s *Service) sameUnitScales(ctx context.Context, used map[string]int) error {
	if len(used) == 0 {
		return nil
	}
	registry, err := merchantconfig.NewStore(s.rt.DB).Registry(ctx)
	if err != nil {
		return err
	}
	for _, code := range slices.Sorted(maps.Keys(used)) {
		if unit, ok := registry.Unit(code); !ok || unit.Decimals != used[code] {
			return apperr.New(409, billing.CodeCatalogRevisionConflict, "a unit's scale changed during the declarative application; retry")
		}
	}
	return nil
}
