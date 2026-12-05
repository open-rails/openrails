package service

import (
	"context"

	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/currency"
	"github.com/open-rails/openrails/internal/modules/merchantconfig"
	"github.com/open-rails/openrails/internal/shared/apperr"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

func (s *Service) currencyRegistry(ctx context.Context) (currency.Registry, error) {
	return merchantconfig.NewStore(s.rt.DB).Registry(ctx)
}

// scaleForCurrency returns the native decimal scale for a registered currency
// or a merchant-declared unit. Registered currencies resolve in memory without
// touching the database.
func (s *Service) scaleForCurrency(ctx context.Context, code catalog.Currency) (int, error) {
	if cur, ok := currency.Lookup(string(code)); ok {
		return cur.Decimals, nil
	}
	reg, err := s.currencyRegistry(ctx)
	if err != nil {
		return 0, err
	}
	if cur, ok := reg.Lookup(string(code)); ok {
		return cur.Decimals, nil
	}
	return 0, apperr.Invalidf("unknown currency %q", code).WithParam("currency")
}

// scaleForUnit returns the native decimal scale for a polymorphic allowance or
// hold unit: registry currency scale, merchant unit scale, or catalog.UnitScale
// for a meter.
func (s *Service) scaleForUnit(ctx context.Context, unit string) (int, error) {
	if cur, ok := currency.Lookup(unit); ok {
		return cur.Decimals, nil
	}
	if currency.IsUnitCode(unit) {
		reg, err := s.currencyRegistry(ctx)
		if err != nil {
			return 0, err
		}
		if cur, ok := reg.Unit(unit); ok {
			return cur.Decimals, nil
		}
	}
	return catalog.UnitScale, nil
}

func parseMoneyAmount(param string, code catalog.Currency, d catalog.Decimal) (int64, error) {
	cur, ok := currency.Lookup(string(code))
	if !ok {
		return 0, apperr.Invalidf("unknown currency %q", code).WithParam("currency")
	}
	n, err := d.ParseInt64(cur.Decimals)
	if err != nil {
		return 0, apperr.Invalidf("%s: %v", param, err).WithParam(param)
	}
	return n, nil
}

func parseQuantityAmount(param string, d catalog.Decimal) (int64, error) {
	n, err := d.ParseQuantity()
	if err != nil {
		return 0, apperr.Invalidf("%s: %v", param, err).WithParam(param)
	}
	return n, nil
}

func formatMoneyAmount(code catalog.Currency, native int64) catalog.Decimal {
	return moneyutil.FormatWire(native, string(code))
}

func formatMoneyAmountPtr(code catalog.Currency, native *int64) *catalog.Decimal {
	return moneyutil.FormatWirePtr(native, string(code))
}

func (s *Service) parseCurrencyAmount(ctx context.Context, param string, code catalog.Currency, d catalog.Decimal) (int64, error) {
	scale, err := s.scaleForCurrency(ctx, code)
	if err != nil {
		return 0, err
	}
	n, err := d.ParseInt64(scale)
	if err != nil {
		return 0, apperr.Invalidf("%s: %v", param, err).WithParam(param)
	}
	return n, nil
}

func (s *Service) parseOptionalCurrencyAmount(ctx context.Context, param string, code catalog.Currency, d catalog.Decimal) (int64, bool, error) {
	if d == "" {
		return 0, false, nil
	}
	n, err := s.parseCurrencyAmount(ctx, param, code, d)
	if err != nil {
		return 0, false, err
	}
	return n, true, nil
}

func (s *Service) parseCurrencyAmountPtr(ctx context.Context, param string, code catalog.Currency, d *catalog.Decimal) (*int64, error) {
	if d == nil {
		return nil, nil
	}
	n, err := s.parseCurrencyAmount(ctx, param, code, *d)
	if err != nil {
		return nil, err
	}
	return &n, nil
}

func (s *Service) parseCurrencyField(ctx context.Context, param string, code catalog.Currency, f catalog.Field[catalog.Decimal]) (catalog.Field[int64], error) {
	if !f.Set {
		return catalog.Field[int64]{}, nil
	}
	if f.Null {
		return catalog.Null[int64](), nil
	}
	n, err := s.parseCurrencyAmount(ctx, param, code, f.Value)
	if err != nil {
		return catalog.Field[int64]{}, err
	}
	return catalog.Value(n), nil
}

func (s *Service) formatCurrencyAmount(ctx context.Context, code catalog.Currency, native int64) (catalog.Decimal, error) {
	if cur, ok := currency.Lookup(string(code)); ok {
		return catalog.FormatDecimal(native, cur.Decimals), nil
	}
	reg, err := s.currencyRegistry(ctx)
	if err != nil {
		return "", err
	}
	return moneyutil.FormatWireIn(reg, native, string(code)), nil
}

func (s *Service) formatCurrencyAmountPtr(ctx context.Context, code catalog.Currency, native *int64) (*catalog.Decimal, error) {
	if native == nil {
		return nil, nil
	}
	d, err := s.formatCurrencyAmount(ctx, code, *native)
	if err != nil {
		return nil, err
	}
	return &d, nil
}

func (s *Service) parseUnitAmount(ctx context.Context, param string, unit string, d catalog.Decimal) (int64, error) {
	scale, err := s.scaleForUnit(ctx, unit)
	if err != nil {
		return 0, err
	}
	n, err := d.ParseInt64(scale)
	if err != nil {
		return 0, apperr.Invalidf("%s: %v", param, err).WithParam(param)
	}
	return n, nil
}

func (s *Service) formatUnitAmount(ctx context.Context, unit string, native int64) (catalog.Decimal, error) {
	scale, err := s.scaleForUnit(ctx, unit)
	if err != nil {
		return "", err
	}
	return catalog.FormatDecimal(native, scale), nil
}
