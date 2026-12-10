package service

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/open-rails/openrails/billing"
	catalogwire "github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/currency"
	"github.com/open-rails/openrails/internal/modules/merchantconfig"
	"github.com/open-rails/openrails/internal/shared/apperr"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

// ErrCurrencyUnsupported refuses a currency outside the supported registry.
var ErrCurrencyUnsupported = apperr.New(http.StatusBadRequest, billing.CodeCurrencyUnsupported, "unknown currency")

// requireCurrency validates and normalizes a supported currency.
func requireCurrency(currency string) (string, error) {
	currency = strings.TrimSpace(currency)
	if currency == "" {
		return "", apperr.Invalidf("currency required")
	}
	normalized := moneyutil.NormalizeCurrency(currency)
	if err := moneyutil.ValidateCurrency(normalized); err != nil {
		return "", fmt.Errorf("%w: %q", ErrCurrencyUnsupported.WithParam("currency"), normalized)
	}
	return normalized, nil
}

// registryCurrency is requireCurrency for an operation of the merchant in
// ctx that takes money, naming param when it refuses (currencyRefusal).
func (s *Service) registryCurrency(ctx context.Context, param, code string) (string, error) {
	if strings.TrimSpace(code) == "" {
		return "", apperr.Invalidf("currency required").WithParam(param)
	}
	normalized, err := requireCurrency(code)
	if errors.Is(err, ErrCurrencyUnsupported) {
		return "", s.currencyRefusal(ctx, param, moneyutil.NormalizeCurrency(code))
	}
	return normalized, err
}

// balanceCurrency is code normalized when it is a registry currency or one of
// the own units of the merchant in ctx: what a balance, grant or spend may be
// in. Any other code is currency_unsupported, naming param.
func (s *Service) balanceCurrency(ctx context.Context, param, code string) (string, error) {
	normalized := moneyutil.NormalizeCurrency(code)
	if normalized == "" {
		return "", apperr.Invalidf("currency required").WithParam(param)
	}
	if _, ok := moneyutil.LookupCurrency(normalized); ok {
		return normalized, nil
	}
	registry, err := merchantconfig.NewStore(s.rt.DB).Registry(ctx)
	if err != nil {
		return "", err
	}
	if _, ok := registry.Unit(normalized); ok {
		return normalized, nil
	}
	return "", fmt.Errorf("%w: %q", ErrCurrencyUnsupported.WithParam(param), normalized)
}

// withUnits gives each wallet in one of the merchant's own units that unit,
// to show its amounts at.
func (s *Service) withUnits(ctx context.Context, balances []billing.CreditBalance) error {
	var registry *currency.Registry
	for i := range balances {
		code := string(balances[i].Currency)
		if !currency.IsUnitCode(code) {
			continue
		}
		if registry == nil {
			r, err := merchantconfig.NewStore(s.rt.DB).Registry(ctx)
			if err != nil {
				return err
			}
			registry = &r
		}
		if u, ok := registry.Unit(code); ok {
			balances[i].Unit = &billing.PricingUnit{Code: catalogwire.Currency(u.Code), Name: u.Name, Symbol: u.Symbol, Scale: u.Decimals}
		}
	}
	return nil
}

// currencyRefusal refuses code, which OpenRails' registry does not hold:
// merchant_unit_unsupported when it is one of the merchant's own units, else
// currency_unsupported.
func (s *Service) currencyRefusal(ctx context.Context, param, code string) error {
	if err := s.unitRefusal(ctx, param, code); err != nil {
		return err
	}
	return fmt.Errorf("%w: %q", ErrCurrencyUnsupported.WithParam(param), code)
}

// unitRefusal is merchant_unit_unsupported when code is one of the own units
// of the merchant in ctx, else nil.
func (s *Service) unitRefusal(ctx context.Context, param, code string) error {
	if _, known := moneyutil.LookupCurrency(code); known || s == nil || s.rt == nil || s.rt.DB == nil {
		return nil
	}
	settings, err := merchantconfig.NewStore(s.rt.DB).Settings(ctx)
	if err != nil {
		return nil
	}
	if _, err := settings.Currencies.Money(code); errors.Is(err, currency.ErrMerchantUnit) {
		return merchantconfig.UnitRefusal(param, err)
	}
	return nil
}

// merchantUnits is the merchant's currency registry: its own units' scales.
func (s *Service) merchantUnits(ctx context.Context) (currency.Registry, error) {
	return merchantconfig.NewStore(s.rt.DB).Registry(ctx)
}

// registryFor is the registry codes are read in: OpenRails' currencies, with
// the merchant's own units loaded only when a code names one.
func (s *Service) registryFor(ctx context.Context, codes ...string) (currency.Registry, error) {
	if !slices.ContainsFunc(codes, currency.IsUnitCode) {
		return currency.Registry{}, nil
	}
	return s.merchantUnits(ctx)
}
