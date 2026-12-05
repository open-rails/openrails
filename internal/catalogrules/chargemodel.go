// Package catalogrules is the catalog engine's rules: charge-model rating and
// the validation of meters, rate cards and their prices.
package catalogrules

import (
	"fmt"
	"math/big"

	"github.com/open-rails/openrails/catalog"
)

// A ChargeModel is the pricing engine of metered usage: it turns a period's
// quantity, in micro-units (catalog.Unit to a unit), into a cost in native
// units of money.
//
// A unit amount is money per unit, so a quantity's price is computed exactly
// on the period's total and rounded once: cost = round(quantity * unit_amount
// / (divide_by * catalog.Unit)), by the price's round for per_unit and half up
// for tiers. It never rounds usage up to whole units (use the package model
// for that, which counts started packages exactly).

// ChargeModel is a normalized, YAML-independent pricing rule.
type ChargeModel struct {
	Kind catalog.Model

	// per_unit: cost = round(quantity * UnitAmount / (DivideBy units)). DivideBy<=0 == 1.
	UnitAmount int64
	DivideBy   int64
	Round      catalog.Round

	// flat: a fixed fee independent of quantity.
	FlatAmount int64

	// tiered: Mode volume|graduated over Tiers (bounds in micro-units).
	Mode  catalog.TierMode
	Tiers []ChargeTier

	// package: ceil(max(0, quantity-FreeUnits)/PackageSize) * PackageAmount,
	// sizes in micro-units.
	PackageSize   int64
	PackageAmount int64
	FreeUnits     int64

	// cap applied to the computed cost (0 = uncapped). There is no per-line
	// floor: minimums are an account commitment, not pricing.
	MaximumAmount int64
}

// ChargeTier is one band of a tiered price.
type ChargeTier struct {
	UpTo       *int64 // inclusive ceiling in micro-units; nil = unbounded (last tier)
	UnitAmount int64  // money per unit within the band
	FlatAmount int64  // flat micros added once when the band is reached
}

// Rate computes the cost in native units for quantity >= 0 micro-units. It is
// non-decreasing in quantity for flat/per_unit/package/graduated; volume rates
// may have tier cliffs.
func (cm ChargeModel) Rate(quantity int64) (int64, error) {
	if quantity < 0 {
		return 0, fmt.Errorf("quantity must be >= 0")
	}
	var cost int64
	var err error
	switch cm.Kind {
	case catalog.ModelPerUnit:
		cost, err = ratePerUnit(quantity, cm.UnitAmount, cm.DivideBy, cm.Round)
	case catalog.ModelTiered:
		cost, err = rateTiered(quantity, cm.Mode, cm.Tiers)
	case catalog.ModelPackage:
		cost, err = ratePackage(quantity, cm.PackageSize, cm.PackageAmount, cm.FreeUnits)
	default:
		return 0, fmt.Errorf("unknown charge model %q", cm.Kind)
	}
	if err != nil {
		return 0, err
	}
	if cm.MaximumAmount > 0 && cost > cm.MaximumAmount {
		cost = cm.MaximumAmount
	}
	return cost, nil
}

func ratePerUnit(quantity, unitAmount, divideBy int64, round catalog.Round) (int64, error) {
	if unitAmount < 0 {
		return 0, fmt.Errorf("unit_amount must be >= 0")
	}
	if divideBy <= 0 {
		divideBy = 1
	}
	return mulDivRound(big.NewInt(quantity), unitAmount, new(big.Int).Mul(big.NewInt(divideBy), big.NewInt(catalog.Unit)), round)
}

func rateTiered(quantity int64, mode catalog.TierMode, tiers []ChargeTier) (int64, error) {
	if len(tiers) == 0 {
		return 0, fmt.Errorf("tiered price requires tiers")
	}
	switch mode {
	case catalog.TierModeVolume:
		return rateVolume(quantity, tiers)
	case catalog.TierModeGraduated:
		return rateGraduated(quantity, tiers)
	default:
		return 0, fmt.Errorf("tiered mode must be %q or %q, got %q", catalog.TierModeVolume, catalog.TierModeGraduated, mode)
	}
}

// rateVolume prices the WHOLE quantity at the band it lands in.
func rateVolume(quantity int64, tiers []ChargeTier) (int64, error) {
	for _, t := range tiers {
		if t.UpTo == nil || quantity <= *t.UpTo {
			cost, err := mulDivRound(new(big.Int).Mul(big.NewInt(quantity), big.NewInt(t.UnitAmount)), 1, big.NewInt(catalog.Unit), catalog.RoundHalfUp)
			if err != nil {
				return 0, err
			}
			return addMoney(cost, t.FlatAmount)
		}
	}
	return 0, fmt.Errorf("no tier matched quantity %d (last tier must be unbounded)", quantity)
}

// rateGraduated slices the quantity across bands, prices each slice at its
// band's rate and adds a band's flat amount once it is reached; the slices'
// sum is rounded once.
func rateGraduated(quantity int64, tiers []ChargeTier) (int64, error) {
	units, flat := new(big.Int), int64(0)
	var lower int64 // previous band ceiling (exclusive lower bound of this band)
	remaining := quantity
	for _, t := range tiers {
		if remaining <= 0 {
			break
		}
		var slice int64
		if t.UpTo == nil {
			slice = remaining
		} else {
			width := max(*t.UpTo-lower, 0)
			slice = min(remaining, width)
			lower = *t.UpTo
		}
		if slice > 0 {
			units.Add(units, new(big.Int).Mul(big.NewInt(slice), big.NewInt(t.UnitAmount)))
			var err error
			if flat, err = addMoney(flat, t.FlatAmount); err != nil {
				return 0, err
			}
			remaining -= slice
		}
	}
	if remaining > 0 {
		return 0, fmt.Errorf("quantity %d exceeds top tier (last tier must be unbounded)", quantity)
	}
	cost, err := mulDivRound(units, 1, big.NewInt(catalog.Unit), catalog.RoundHalfUp)
	if err != nil {
		return 0, err
	}
	return addMoney(cost, flat)
}

func addMoney(a, b int64) (int64, error) {
	c := new(big.Int).Add(big.NewInt(a), big.NewInt(b))
	if !c.IsInt64() {
		return 0, fmt.Errorf("tier cost overflows int64")
	}
	return c.Int64(), nil
}

// ratePackage counts the started packages of the quantity past free units
// exactly.
func ratePackage(quantity, size, amount, free int64) (int64, error) {
	if size <= 0 {
		return 0, fmt.Errorf("package_size must be > 0")
	}
	billable := quantity - free
	if billable <= 0 {
		return 0, nil
	}
	packages := billable / size
	if billable%size != 0 {
		packages++
	}
	c := new(big.Int).Mul(big.NewInt(packages), big.NewInt(amount))
	if !c.IsInt64() {
		return 0, fmt.Errorf("package cost overflows int64")
	}
	return c.Int64(), nil
}

// mulDivRound computes round(a*b/denom) in big.Int (overflow-safe), with a,b>=0
// and denom>0 so truncation == floor.
func mulDivRound(a *big.Int, b int64, d *big.Int, mode catalog.Round) (int64, error) {
	if d.Sign() <= 0 {
		return 0, fmt.Errorf("denominator must be positive")
	}
	n := new(big.Int).Mul(a, big.NewInt(b))
	q, r := new(big.Int).QuoRem(n, d, new(big.Int))
	if r.Sign() != 0 {
		switch mode {
		case catalog.RoundUp:
			q.Add(q, big.NewInt(1))
		case catalog.RoundDown:
			// QuoRem already truncated toward zero; with non-negative inputs that is floor.
		case catalog.RoundHalfUp, "":
			if new(big.Int).Mul(r, big.NewInt(2)).CmpAbs(d) >= 0 {
				q.Add(q, big.NewInt(1))
			}
		default:
			return 0, fmt.Errorf("unknown round mode %q", mode)
		}
	}
	if !q.IsInt64() {
		return 0, fmt.Errorf("rated amount overflows int64")
	}
	return q.Int64(), nil
}

func parseOptMoney(d catalog.Decimal, scale int) (int64, error) {
	if d == "" {
		return 0, nil
	}
	return d.ParseInt64(scale)
}

func parseOptQty(d catalog.Decimal) (int64, error) {
	if d == "" {
		return 0, nil
	}
	return d.ParseQuantity()
}

// Of normalizes a RatePrice into its internal int64 ChargeModel at the
// price currency's scale. For a matrix price use ForCell.
func Of(rp catalog.RatePrice, scale int) (ChargeModel, error) {
	cm := ChargeModel{Kind: rp.Model}
	if rp.PerUnit != nil {
		var err error
		if cm.UnitAmount, err = parseOptMoney(rp.PerUnit.UnitAmount, scale); err != nil {
			return ChargeModel{}, fmt.Errorf("per_unit.unit_amount: %w", err)
		}
		cm.DivideBy = rp.PerUnit.DivideBy
		cm.Round = rp.PerUnit.Round
		if cm.MaximumAmount, err = parseOptMoney(rp.PerUnit.MaximumAmount, scale); err != nil {
			return ChargeModel{}, fmt.Errorf("per_unit.maximum_amount: %w", err)
		}
	}
	if rp.Tiered != nil {
		cm.Mode = rp.Tiered.Mode
		for i, t := range rp.Tiered.Tiers {
			var upTo *int64
			if t.UpTo != nil {
				v, err := t.UpTo.ParseQuantity()
				if err != nil {
					return ChargeModel{}, fmt.Errorf("tiered.tiers[%d].up_to: %w", i, err)
				}
				upTo = &v
			}
			unitAmt, err := parseOptMoney(t.UnitAmount, scale)
			if err != nil {
				return ChargeModel{}, fmt.Errorf("tiered.tiers[%d].unit_amount: %w", i, err)
			}
			flatAmt, err := parseOptMoney(t.FlatAmount, scale)
			if err != nil {
				return ChargeModel{}, fmt.Errorf("tiered.tiers[%d].flat_amount: %w", i, err)
			}
			cm.Tiers = append(cm.Tiers, ChargeTier{UpTo: upTo, UnitAmount: unitAmt, FlatAmount: flatAmt})
		}
	}
	if rp.Package != nil {
		var err error
		if cm.PackageSize, err = parseOptQty(rp.Package.PackageSize); err != nil {
			return ChargeModel{}, fmt.Errorf("package.package_size: %w", err)
		}
		if cm.PackageAmount, err = parseOptMoney(rp.Package.Amount, scale); err != nil {
			return ChargeModel{}, fmt.Errorf("package.amount: %w", err)
		}
		if cm.FreeUnits, err = parseOptQty(rp.Package.FreeUnits); err != nil {
			return ChargeModel{}, fmt.Errorf("package.free_units: %w", err)
		}
	}
	return cm, nil
}

// ForCell is the per-unit ChargeModel of one matrix cell: the cell's
// unit_amount with the price's divisor and rounding, and the cell's cap or else
// the price's. It is false when the price is not a matrix or has no such cell.
func ForCell(rp catalog.RatePrice, dimValue string, scale int) (ChargeModel, bool, error) {
	if rp.PerUnit == nil || rp.PerUnit.Matrix == nil {
		return ChargeModel{}, false, nil
	}
	cell, ok := rp.PerUnit.Matrix.Cells[dimValue]
	if !ok {
		return ChargeModel{}, false, nil
	}
	unitAmt, err := parseOptMoney(cell.UnitAmount, scale)
	if err != nil {
		return ChargeModel{}, false, fmt.Errorf("matrix.cells[%q].unit_amount: %w", dimValue, err)
	}
	maxAmt, err := parseOptMoney(cell.MaximumAmount, scale)
	if err != nil {
		return ChargeModel{}, false, fmt.Errorf("matrix.cells[%q].maximum_amount: %w", dimValue, err)
	}
	if maxAmt == 0 {
		if maxAmt, err = parseOptMoney(rp.PerUnit.MaximumAmount, scale); err != nil {
			return ChargeModel{}, false, fmt.Errorf("per_unit.maximum_amount: %w", err)
		}
	}
	return ChargeModel{Kind: catalog.ModelPerUnit, UnitAmount: unitAmt, DivideBy: rp.PerUnit.DivideBy, Round: rp.PerUnit.Round, MaximumAmount: maxAmt}, true, nil
}
