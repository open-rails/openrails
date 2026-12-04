package catalog

import (
	"maps"
	"slices"
)

// Model selects how a metered price charges usage.
type Model string

const (
	// ModelPerUnit is unit_amount per unit, divided by divide_by and rounded
	// once.
	ModelPerUnit Model = "per_unit"
	// ModelTiered prices usage in bands.
	ModelTiered Model = "tiered"
	// ModelPackage charges per started package of units.
	ModelPackage Model = "package"
	// ModelDynamic charges an event's stated amount when its sum meter takes
	// a positive quantity. It has no price block.
	ModelDynamic Model = "dynamic"
)

// TierMode is how a tiered price applies its bands.
type TierMode string

const (
	// TierModeVolume prices the whole quantity at the band it reaches.
	TierModeVolume TierMode = "volume"
	// TierModeGraduated prices each band's slice at that band's rate.
	TierModeGraduated TierMode = "graduated"
)

// Round is how a per-unit price rounds the divided amount.
type Round string

const (
	// RoundHalfUp is the money default.
	RoundHalfUp Round = "half_up"
	RoundUp     Round = "up"
	RoundDown   Round = "down"
)

// Aggregation is how a meter turns its events into one quantity per period.
// Only sum and count can be billed.
type Aggregation string

const (
	AggregationSum         Aggregation = "sum"
	AggregationCount       Aggregation = "count"
	AggregationMax         Aggregation = "max"
	AggregationMin         Aggregation = "min"
	AggregationUniqueCount Aggregation = "unique_count"
	AggregationLatest      Aggregation = "latest"
)

// RatePrice is a charge model: Model names the one block that is set, except
// dynamic, which takes the amount from the event and has no block. Amounts
// are native units of the price's currency: a currency's registry scale, or a
// merchant's unit's declared scale (as a Price the API reads holds them). In
// a document's declaration (ApplyPrice) a merchant's unit's amounts count its
// millionths (UnitScale) instead, until units count millionths everywhere.
type RatePrice struct {
	Model Model `json:"model"`

	PerUnit *PerUnitPrice `json:"per_unit,omitempty"`
	Tiered  *TieredPrice  `json:"tiered,omitempty"`
	Package *PackagePrice `json:"package,omitempty"`
}

// PerUnitPrice costs round(quantity × unit_amount ÷ divide_by), capped at
// maximum_amount per period. A matrix varies unit_amount by one meter
// dimension.
type PerUnitPrice struct {
	UnitAmount    int64   `json:"unit_amount,omitempty,string"`
	DivideBy      int64   `json:"divide_by,omitempty"`
	Round         Round   `json:"round,omitempty"`
	MaximumAmount int64   `json:"maximum_amount,omitempty,string"`
	Matrix        *Matrix `json:"matrix,omitempty"`
}

// TieredPrice prices usage in ascending bands; the last band is unbounded. A
// metered volume price may take only discounts.
type TieredPrice struct {
	Mode  TierMode   `json:"mode,omitempty"`
	Tiers []RateTier `json:"tiers,omitempty"`
}

// PackagePrice charges Amount per started PackageSize after FreeUnits, both
// in micro-units (Unit).
type PackagePrice struct {
	Amount      int64 `json:"amount,omitempty,string"`
	PackageSize int64 `json:"package_size,omitempty,string"`
	FreeUnits   int64 `json:"free_units,omitempty,string"`
}

// RateTier is one band. UpTo is its inclusive ceiling in micro-units (Unit);
// nil marks the last. UnitAmount is money per unit.
type RateTier struct {
	UpTo       *int64 `json:"up_to,string"`
	UnitAmount int64  `json:"unit_amount,omitempty,string"`
	FlatAmount int64  `json:"flat_amount,omitempty,string"`
}

// Matrix prices one meter dimension's values separately.
type Matrix struct {
	Dimension string                `json:"dimension"`
	Cells     map[string]MatrixCell `json:"cells"`
}

// MatrixCell is one dimension value's per-unit amount and its cap.
type MatrixCell struct {
	UnitAmount    int64 `json:"unit_amount,string"`
	MaximumAmount int64 `json:"maximum_amount,omitempty,string"`
}

// EachAmount calls f with each of the rate card's money fields, in native
// units, which f may change in place.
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
