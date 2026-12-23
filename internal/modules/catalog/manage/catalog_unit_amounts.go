package manage

import (
	"context"
	"maps"
	"slices"

	"github.com/open-rails/openrails/billing"
	catalogwire "github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/currency"
	"github.com/open-rails/openrails/internal/modules/merchantconfig"
	"github.com/open-rails/openrails/internal/shared/apperr"
)

// normalizeDocumentAmounts validates every decimal amount in app against its
// currency or merchant unit's declared scale, canonicalizes it in place, and
// answers the merchant unit scales it checked, by code. A unit the merchant
// does not declare is left for checkCatalogUnits to refuse.
func (s *Service) normalizeDocumentAmounts(ctx context.Context, app *catalogwire.Application) (map[string]int, error) {
	var registry *currency.Registry
	used := map[string]int{}
	normalize := func(field string, code catalogwire.Currency, v *catalogwire.Decimal) error {
		if v == nil || *v == "" {
			return nil
		}
		var scale int
		if currency.IsUnitCode(string(code)) {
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
			scale = unit.Decimals
		} else if u, ok := currency.Lookup(string(code)); ok {
			scale = u.Decimals
		} else {
			return nil
		}
		native, err := v.ParseInt64(scale)
		if err != nil {
			return apperr.Invalidf("%s %q: %s counts %d decimal places", field, *v, code, scale).WithParam(field)
		}
		*v = catalogwire.FormatDecimal(native, scale)
		return nil
	}
	for _, key := range slices.Sorted(maps.Keys(app.Products)) {
		product := app.Products[key]
		at := "products." + key
		if grant := product.CreditGrant; grant.Set && !grant.Null {
			if grant.Value.Amount != nil {
				if err := normalize(at+".credit_grant.amount", grant.Value.Currency, grant.Value.Amount); err != nil {
					return nil, err
				}
			}
			if grant.Value.UnitPrice != nil {
				if err := normalize(at+".credit_grant.unit_price", grant.Value.UnitPrice.Currency, &grant.Value.UnitPrice.Amount); err != nil {
					return nil, err
				}
			}
		}
		for _, name := range slices.Sorted(maps.Keys(product.Prices)) {
			price, field := product.Prices[name], at+".prices."+name
			code := price.Currency.Value
			if fixed := price.ApplyFixedPrice; fixed != nil {
				if fixed.UnitAmount.Set && !fixed.UnitAmount.Null {
					if err := normalize(field+".fixed.amount", code, &fixed.UnitAmount.Value); err != nil {
						return nil, err
					}
				}
				if bounds := &fixed.CustomerAmount; bounds.Set && !bounds.Null {
					for _, v := range []*catalogwire.Decimal{&bounds.Value.MinAmount, &bounds.Value.MaxAmount} {
						if err := normalize(field+".fixed.customer_amount", code, v); err != nil {
							return nil, err
						}
					}
				}
			}
			if price.Metered != nil {
				if err := price.Metered.Pricing.EachAmount(func(v *catalogwire.Decimal) error { return normalize(field+".metered", code, v) }); err != nil {
					return nil, err
				}
			}
			for _, interval := range price.Schedule {
				if err := interval.Metered.Pricing.EachAmount(func(v *catalogwire.Decimal) error {
					return normalize(field+".schedule.metered", interval.Currency.Value, v)
				}); err != nil {
					return nil, err
				}
			}
		}
	}
	return used, nil
}

// sameUnitScales refuses an application whose units were rescaled after its
// amounts were validated: run under the catalog lock, which a settings edit
// rescaling a unit also takes.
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
