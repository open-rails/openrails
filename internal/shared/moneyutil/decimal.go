package moneyutil

import (
	"fmt"

	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/currency"
)

// FormatWire formats native units of a registered currency into a canonical
// major-unit Decimal string.
func FormatWire(native int64, code string) catalog.Decimal {
	if cur, ok := LookupCurrency(code); ok {
		return catalog.FormatDecimal(native, cur.Decimals)
	}
	return catalog.FormatDecimal(native, 0)
}

// FormatWirePtr formats a nullable native amount of a registered currency.
func FormatWirePtr(native *int64, code string) *catalog.Decimal {
	if native == nil {
		return nil
	}
	d := FormatWire(*native, code)
	return &d
}

// FormatWireIn formats native units of a registered currency or merchant unit
// into a canonical major-unit Decimal string.
func FormatWireIn(reg currency.Registry, native int64, code string) catalog.Decimal {
	if cur, ok := reg.Lookup(code); ok {
		return catalog.FormatDecimal(native, cur.Decimals)
	}
	return catalog.FormatDecimal(native, 0)
}

// FormatWireInPtr formats a nullable native amount using reg.
func FormatWireInPtr(reg currency.Registry, native *int64, code string) *catalog.Decimal {
	if native == nil {
		return nil
	}
	d := FormatWireIn(reg, *native, code)
	return &d
}

// FormatUnitWire formats a polymorphic allowance/hold amount: if unit is a
// registry currency or merchant unit in reg, uses its scale; otherwise uses
// catalog.UnitScale (meter micro-units).
func FormatUnitWire(reg currency.Registry, native int64, unit string) catalog.Decimal {
	if cur, ok := reg.Lookup(unit); ok {
		return catalog.FormatDecimal(native, cur.Decimals)
	}
	return catalog.FormatDecimal(native, catalog.UnitScale)
}

// ParseWire parses a major-unit Decimal string into native units of a
// registered currency.
func ParseWire(code string, d catalog.Decimal) (int64, error) {
	cur, ok := LookupCurrency(code)
	if !ok {
		return 0, fmt.Errorf("money: unknown currency %q", code)
	}
	return d.ParseInt64(cur.Decimals)
}

// ParseWireIn parses a major-unit Decimal string into native units of a
// registered currency or merchant unit in reg.
func ParseWireIn(reg currency.Registry, code string, d catalog.Decimal) (int64, error) {
	cur, ok := reg.Lookup(code)
	if !ok {
		return 0, fmt.Errorf("money: unknown currency %q", code)
	}
	return d.ParseInt64(cur.Decimals)
}

// ParseUnitWire parses a polymorphic allowance/hold Decimal string: if unit is
// a registry currency or merchant unit in reg, uses its scale; otherwise uses
// catalog.UnitScale.
func ParseUnitWire(reg currency.Registry, unit string, d catalog.Decimal) (int64, error) {
	if cur, ok := reg.Lookup(unit); ok {
		return d.ParseInt64(cur.Decimals)
	}
	return d.ParseInt64(catalog.UnitScale)
}

// FormatDecimalDisplay renders a major-unit Decimal for human display (e.g.
// customer emails) at cur's display precision ("12.50 USD", "500 JPY", "1.5 SOL").
func FormatDecimalDisplay(d catalog.Decimal, cur Currency) string {
	native, err := d.ParseInt64(cur.Decimals)
	if err != nil {
		return string(d) + " " + cur.Code
	}
	return FormatUnits(native, cur)
}
