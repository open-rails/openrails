// Package ratecard is a metered price's terms as OpenRails stores and rates
// them: money in native units of the price's currency, quantities in
// micro-units of the meter's unit. The catalog's types carry the same terms as
// the wire's major-unit decimals; FromWire and ToWire convert between them at
// the boundary, so a stored price never holds a decimal.
package ratecard

import (
	"fmt"
	"maps"
	"slices"

	"github.com/open-rails/openrails/catalog"
)

// MeteredTerms is a metered price's stored terms (prices.metered_terms).
type MeteredTerms struct {
	Filter  map[string][]string `json:"filter,omitempty"`
	Pricing RatePrice           `json:"pricing"`
}

// RatePrice is a charge model: Model names the one block that is set, except
// dynamic, which has none.
type RatePrice struct {
	Model   catalog.Model `json:"model"`
	PerUnit *PerUnitPrice `json:"per_unit,omitempty"`
	Tiered  *TieredPrice  `json:"tiered,omitempty"`
	Package *PackagePrice `json:"package,omitempty"`
}

// PerUnitPrice costs round(quantity × unit_amount ÷ divide_by), capped at
// maximum_amount per period.
type PerUnitPrice struct {
	UnitAmount    int64         `json:"unit_amount,omitempty,string"`
	DivideBy      int64         `json:"divide_by,omitempty"`
	Round         catalog.Round `json:"round,omitempty"`
	MaximumAmount int64         `json:"maximum_amount,omitempty,string"`
	Matrix        *Matrix       `json:"matrix,omitempty"`
}

// TieredPrice prices usage in ascending bands; the last is unbounded.
type TieredPrice struct {
	Mode  catalog.TierMode `json:"mode,omitempty"`
	Tiers []RateTier       `json:"tiers,omitempty"`
}

// PackagePrice charges Amount per started PackageSize after FreeUnits, both
// in micro-units.
type PackagePrice struct {
	Amount      int64 `json:"amount,omitempty,string"`
	PackageSize int64 `json:"package_size,omitempty,string"`
	FreeUnits   int64 `json:"free_units,omitempty,string"`
}

// RateTier is one band: UpTo its inclusive ceiling in micro-units, nil for
// the last.
type RateTier struct {
	UpTo       *int64 `json:"up_to,string"`
	UnitAmount int64  `json:"unit_amount,omitempty,string"`
	FlatAmount int64  `json:"flat_amount,omitempty,string"`
}

// Matrix prices combinations of one or more meter dimensions separately.
type Matrix struct {
	Dimensions []string              `json:"dimensions"`
	Cells      map[string]MatrixCell `json:"cells"`
}

// MatrixCell is one dimension combination's per-unit amount and its cap.
type MatrixCell struct {
	UnitAmount    int64 `json:"unit_amount,string"`
	MaximumAmount int64 `json:"maximum_amount,omitempty,string"`
}

// EachAmount calls f with each money field, which f may change in place.
func (r *RatePrice) EachAmount(f func(*int64) error) error {
	var fields []*int64
	if p := r.PerUnit; p != nil {
		fields = append(fields, &p.UnitAmount, &p.MaximumAmount)
	}
	if t := r.Tiered; t != nil {
		for i := range t.Tiers {
			fields = append(fields, &t.Tiers[i].UnitAmount, &t.Tiers[i].FlatAmount)
		}
	}
	if p := r.Package; p != nil {
		fields = append(fields, &p.Amount)
	}
	for _, field := range fields {
		if err := f(field); err != nil {
			return err
		}
	}
	if p := r.PerUnit; p != nil && p.Matrix != nil {
		for _, key := range slices.Sorted(maps.Keys(p.Matrix.Cells)) {
			cell := p.Matrix.Cells[key]
			if err := f(&cell.UnitAmount); err != nil {
				return err
			}
			if err := f(&cell.MaximumAmount); err != nil {
				return err
			}
			p.Matrix.Cells[key] = cell
		}
	}
	return nil
}

// FromWire reads the wire's terms into native units: money at scale, the
// price currency's, quantities at catalog.UnitScale. A value with more places
// than its scale, or past int64, is refused naming its field.
func FromWire(w catalog.MeteredTerms, scale int) (MeteredTerms, error) {
	p, err := PriceFromWire(w.Pricing, scale)
	return MeteredTerms{Filter: cloneFilter(w.Filter), Pricing: p}, err
}

func cloneFilter(f map[string][]string) map[string][]string {
	if f == nil {
		return nil
	}
	out := make(map[string][]string, len(f))
	for k, v := range f {
		out[k] = slices.Clone(v)
	}
	return out
}

// PriceFromWire is FromWire of a rate card alone.
func PriceFromWire(w catalog.RatePrice, scale int) (RatePrice, error) {
	money := func(field string, d catalog.Decimal) (int64, error) {
		if d == "" {
			return 0, nil
		}
		n, err := d.ParseInt64(scale)
		if err != nil {
			return 0, fmt.Errorf("%s: %w", field, err)
		}
		return n, nil
	}
	quantity := func(field string, d catalog.Decimal) (int64, error) {
		if d == "" {
			return 0, nil
		}
		n, err := d.ParseQuantity()
		if err != nil {
			return 0, fmt.Errorf("%s: %w", field, err)
		}
		return n, nil
	}
	out := RatePrice{Model: w.Model}
	var err error
	if p := w.PerUnit; p != nil {
		n := &PerUnitPrice{DivideBy: p.DivideBy, Round: p.Round}
		if n.UnitAmount, err = money("per_unit.unit_amount", p.UnitAmount); err != nil {
			return out, err
		}
		if n.MaximumAmount, err = money("per_unit.maximum_amount", p.MaximumAmount); err != nil {
			return out, err
		}
		if m := p.Matrix; m != nil {
			n.Matrix = &Matrix{Dimensions: slices.Clone(m.Dimensions), Cells: make(map[string]MatrixCell, len(m.Cells))}
			for _, key := range slices.Sorted(maps.Keys(m.Cells)) {
				var c MatrixCell
				if c.UnitAmount, err = money(fmt.Sprintf("per_unit.matrix.cells[%q].unit_amount", key), m.Cells[key].UnitAmount); err != nil {
					return out, err
				}
				if c.MaximumAmount, err = money(fmt.Sprintf("per_unit.matrix.cells[%q].maximum_amount", key), m.Cells[key].MaximumAmount); err != nil {
					return out, err
				}
				n.Matrix.Cells[key] = c
			}
		}
		out.PerUnit = n
	}
	if t := w.Tiered; t != nil {
		n := &TieredPrice{Mode: t.Mode}
		for i, tier := range t.Tiers {
			var r RateTier
			if tier.UpTo != nil {
				v, err := quantity(fmt.Sprintf("tiered.tiers[%d].up_to", i), *tier.UpTo)
				if err != nil {
					return out, err
				}
				r.UpTo = &v
			}
			if r.UnitAmount, err = money(fmt.Sprintf("tiered.tiers[%d].unit_amount", i), tier.UnitAmount); err != nil {
				return out, err
			}
			if r.FlatAmount, err = money(fmt.Sprintf("tiered.tiers[%d].flat_amount", i), tier.FlatAmount); err != nil {
				return out, err
			}
			n.Tiers = append(n.Tiers, r)
		}
		out.Tiered = n
	}
	if p := w.Package; p != nil {
		n := &PackagePrice{}
		if n.Amount, err = money("package.amount", p.Amount); err != nil {
			return out, err
		}
		if n.PackageSize, err = quantity("package.package_size", p.PackageSize); err != nil {
			return out, err
		}
		if n.FreeUnits, err = quantity("package.free_units", p.FreeUnits); err != nil {
			return out, err
		}
		out.Package = n
	}
	return out, nil
}

// ToWire writes stored terms as the wire's decimals: money at scale,
// quantities at catalog.UnitScale. A per-unit or package price is always
// written, "0" for nothing; a zero optional amount stays omitted.
func ToWire(t MeteredTerms, scale int) catalog.MeteredTerms {
	return catalog.MeteredTerms{Filter: cloneFilter(t.Filter), Pricing: PriceToWire(t.Pricing, scale)}
}

// PriceToWire is ToWire of a rate card alone.
func PriceToWire(r RatePrice, scale int) catalog.RatePrice {
	money := func(n int64) catalog.Decimal {
		if n == 0 {
			return ""
		}
		return catalog.FormatDecimal(n, scale)
	}
	quantity := func(n int64) catalog.Decimal {
		if n == 0 {
			return ""
		}
		return catalog.FormatQuantity(n)
	}
	out := catalog.RatePrice{Model: r.Model}
	if p := r.PerUnit; p != nil {
		w := &catalog.PerUnitPrice{UnitAmount: catalog.FormatDecimal(p.UnitAmount, scale), DivideBy: p.DivideBy, Round: p.Round, MaximumAmount: money(p.MaximumAmount)}
		if m := p.Matrix; m != nil {
			w.Matrix = &catalog.Matrix{Dimensions: slices.Clone(m.Dimensions), Cells: make(map[string]catalog.MatrixCell, len(m.Cells))}
			for key, c := range m.Cells {
				w.Matrix.Cells[key] = catalog.MatrixCell{UnitAmount: catalog.FormatDecimal(c.UnitAmount, scale), MaximumAmount: money(c.MaximumAmount)}
			}
		}
		out.PerUnit = w
	}
	if t := r.Tiered; t != nil {
		w := &catalog.TieredPrice{Mode: t.Mode}
		for _, tier := range t.Tiers {
			wt := catalog.RateTier{UnitAmount: money(tier.UnitAmount), FlatAmount: money(tier.FlatAmount)}
			if tier.UpTo != nil {
				d := catalog.FormatQuantity(*tier.UpTo)
				wt.UpTo = &d
			}
			w.Tiers = append(w.Tiers, wt)
		}
		out.Tiered = w
	}
	if p := r.Package; p != nil {
		out.Package = &catalog.PackagePrice{Amount: catalog.FormatDecimal(p.Amount, scale), PackageSize: quantity(p.PackageSize), FreeUnits: quantity(p.FreeUnits)}
	}
	return out
}
