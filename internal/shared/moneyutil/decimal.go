package moneyutil

import (
	"fmt"
	"strings"

	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/currency"
)

// Amounts cross the wire as major-unit decimals beside their currency and
// are native units everywhere else. These convert at that boundary, each at
// its code's scale in a registry: OpenRails' currencies, and the merchant's
// units its configuration declares. A code the registry does not hold is an
// error, never another scale.

// FormatWire is native units of code as the wire's decimal.
func FormatWire(reg currency.Registry, native int64, code string) (catalog.Decimal, error) {
	u, ok := reg.Lookup(code)
	if !ok {
		return "", fmt.Errorf("money: unknown currency %q", code)
	}
	return catalog.FormatDecimal(native, u.Decimals), nil
}

// FormatWirePtr is FormatWire of a nullable amount.
func FormatWirePtr(reg currency.Registry, native *int64, code string) (*catalog.Decimal, error) {
	if native == nil {
		return nil, nil
	}
	d, err := FormatWire(reg, *native, code)
	return &d, err
}

// ParseWire is the wire's decimal as native units of code, refusing more
// places than code counts or a value past int64.
func ParseWire(reg currency.Registry, code string, d catalog.Decimal) (int64, error) {
	u, ok := reg.Lookup(code)
	if !ok {
		return 0, fmt.Errorf("money: unknown currency %q", code)
	}
	return d.ParseInt64(u.Decimals)
}

// FormatMoney and ParseMoney are FormatWire and ParseWire of OpenRails'
// registry alone: a merchant's unit is an error.
func FormatMoney(native int64, code string) (catalog.Decimal, error) {
	return FormatWire(currency.Registry{}, native, code)
}

// FormatMoneyPtr is FormatMoney of a nullable amount.
func FormatMoneyPtr(native *int64, code string) (*catalog.Decimal, error) {
	return FormatWirePtr(currency.Registry{}, native, code)
}

// ParseMoney is ParseWire of OpenRails' registry alone.
func ParseMoney(code string, d catalog.Decimal) (int64, error) {
	return ParseWire(currency.Registry{}, code, d)
}

// FormatLineWire formats an allowance or hold amount: in a currency or a
// merchant's unit (an upper-case code) at its scale in reg, in a meter's
// unit (lower case) at catalog.UnitScale.
func FormatLineWire(reg currency.Registry, native int64, unit string) (catalog.Decimal, error) {
	if meterUnit(unit) {
		return catalog.FormatQuantity(native), nil
	}
	return FormatWire(reg, native, unit)
}

// ParseLineWire is FormatLineWire's inverse.
func ParseLineWire(reg currency.Registry, unit string, d catalog.Decimal) (int64, error) {
	if meterUnit(unit) {
		return d.ParseQuantity()
	}
	return ParseWire(reg, unit, d)
}

// meterUnit reports a meter's unit: never an upper-case currency or unit code.
func meterUnit(unit string) bool { return unit != strings.ToUpper(unit) || unit == "" }

// FormatDecimalDisplay renders a major-unit Decimal for a person, at cur's
// display precision ("12.50 USD", "500 JPY", "1.5 SOL").
func FormatDecimalDisplay(d catalog.Decimal, cur Currency) string {
	native, err := d.ParseInt64(cur.Decimals)
	if err != nil {
		return string(d) + " " + cur.Code
	}
	return FormatUnits(native, cur)
}

// Wire converts a view's amounts at reg's scales, keeping the first error in
// Err, so a view builds its fields inline and answers Err once.
type Wire struct {
	Reg currency.Registry
	Err error
}

// Amount is FormatWire of native units of code.
func (w *Wire) Amount(native int64, code string) catalog.Decimal {
	d, err := FormatWire(w.Reg, native, code)
	w.keep(err)
	return d
}

// Ptr is FormatWirePtr of a nullable amount.
func (w *Wire) Ptr(native *int64, code string) *catalog.Decimal {
	d, err := FormatWirePtr(w.Reg, native, code)
	w.keep(err)
	return d
}

// Line is FormatLineWire of an allowance or hold amount.
func (w *Wire) Line(native int64, unit string) catalog.Decimal {
	d, err := FormatLineWire(w.Reg, native, unit)
	w.keep(err)
	return d
}

func (w *Wire) keep(err error) {
	if w.Err == nil {
		w.Err = err
	}
}
