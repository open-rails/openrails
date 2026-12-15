package catalog

import (
	"fmt"
	"maps"
	"math/bits"
	"slices"
	"strings"
)

// Matrix cell key encoding and matching bounds.
const (
	// MaxMatrixDimensions is the most dimensions a per-unit rate matrix may combine.
	MaxMatrixDimensions = 8
	// MatrixCellSeparator separates encoded dimension values in a matrix cell key.
	MatrixCellSeparator = '|'
	// MatrixWildcard matches any value for one dimension in a matrix cell key.
	MatrixWildcard string = "*"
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
// dynamic, which takes the amount from the event and has no block. Money
// fields are major-unit decimals of the price's currency; quantity fields are
// major-unit decimals of the meter's unit.
type RatePrice struct {
	Model Model `json:"model"`

	PerUnit *PerUnitPrice `json:"per_unit,omitempty"`
	Tiered  *TieredPrice  `json:"tiered,omitempty"`
	Package *PackagePrice `json:"package,omitempty"`
}

// PerUnitPrice costs round(quantity × unit_amount ÷ divide_by), capped at
// maximum_amount per period. A matrix varies unit_amount across one or more
// meter dimensions.
type PerUnitPrice struct {
	UnitAmount    Decimal `json:"unit_amount,omitempty"`
	DivideBy      int64   `json:"divide_by,omitempty"`
	Round         Round   `json:"round,omitempty"`
	MaximumAmount Decimal `json:"maximum_amount,omitempty"`
	Matrix        *Matrix `json:"matrix,omitempty"`
}

// TieredPrice prices usage in ascending bands; the last band is unbounded. A
// metered volume price may take only discounts.
type TieredPrice struct {
	Mode  TierMode   `json:"mode,omitempty"`
	Tiers []RateTier `json:"tiers,omitempty"`
}

// PackagePrice charges Amount per started PackageSize after FreeUnits, both
// in the meter's unit.
type PackagePrice struct {
	Amount      Decimal `json:"amount,omitempty"`
	PackageSize Decimal `json:"package_size,omitempty"`
	FreeUnits   Decimal `json:"free_units,omitempty"`
}

// RateTier is one band. UpTo is its inclusive ceiling in the meter's unit;
// nil marks the last. UnitAmount is money per unit.
type RateTier struct {
	UpTo       *Decimal `json:"up_to"`
	UnitAmount Decimal  `json:"unit_amount,omitempty"`
	FlatAmount Decimal  `json:"flat_amount,omitempty"`
}

// Matrix prices combinations of one or more meter dimensions separately.
type Matrix struct {
	Dimensions []string              `json:"dimensions"`
	Cells      map[string]MatrixCell `json:"cells"`
}

// MatrixCell is one dimension combination's per-unit amount and its cap.
type MatrixCell struct {
	UnitAmount    Decimal `json:"unit_amount"`
	MaximumAmount Decimal `json:"maximum_amount,omitempty"`
}

// EncodeMatrixCellKey joins dimension values with MatrixCellSeparator ('|'),
// escaping '\' as '\\' and '|' as '\|'. For a single dimension whose value
// contains neither character, the key is the value unchanged.
func EncodeMatrixCellKey(values ...string) string {
	var b strings.Builder
	for i, v := range values {
		if i > 0 {
			b.WriteByte(MatrixCellSeparator)
		}
		for j := 0; j < len(v); j++ {
			if v[j] == '\\' || v[j] == MatrixCellSeparator {
				b.WriteByte('\\')
			}
			b.WriteByte(v[j])
		}
	}
	return b.String()
}

// ParseMatrixCellKey splits an encoded matrix cell key into dims non-empty
// dimension values, unescaping '\|' and '\\'.
func ParseMatrixCellKey(key string, dims int) ([]string, error) {
	if dims <= 0 {
		return nil, fmt.Errorf("matrix dimension count must be positive, got %d", dims)
	}
	parts := make([]string, 0, dims)
	var cur strings.Builder
	escaped := false
	for i := 0; i < len(key); i++ {
		ch := key[i]
		if escaped {
			if ch != '\\' && ch != MatrixCellSeparator {
				return nil, fmt.Errorf("matrix cell key %q has invalid escape \\%c", key, ch)
			}
			cur.WriteByte(ch)
			escaped = false
			continue
		}
		switch ch {
		case '\\':
			escaped = true
		case MatrixCellSeparator:
			if cur.Len() == 0 {
				return nil, fmt.Errorf("matrix cell key %q has an empty segment", key)
			}
			parts = append(parts, cur.String())
			cur.Reset()
		default:
			cur.WriteByte(ch)
		}
	}
	if escaped {
		return nil, fmt.Errorf("matrix cell key %q has a trailing escape", key)
	}
	if cur.Len() == 0 {
		return nil, fmt.Errorf("matrix cell key %q has an empty segment", key)
	}
	parts = append(parts, cur.String())
	if len(parts) != dims {
		return nil, fmt.Errorf("matrix cell key %q has %d dimension values, want %d", key, len(parts), dims)
	}
	return parts, nil
}

// matrixFallbackMasks holds, for each dimension count 1..MaxMatrixDimensions,
// all non-full bitmasks ordered by popcount descending and then higher bitmask
// first (earlier exact dimension left-to-right wins: bit n-1-i is dimension i).
var matrixFallbackMasks = func() [MaxMatrixDimensions + 1][]uint8 {
	var table [MaxMatrixDimensions + 1][]uint8
	for n := 1; n <= MaxMatrixDimensions; n++ {
		masks := make([]uint8, 0, (1<<n)-1)
		for pop := n - 1; pop >= 0; pop-- {
			for mask := (1 << n) - 2; mask >= 0; mask-- {
				if bits.OnesCount(uint(mask)) == pop {
					masks = append(masks, uint8(mask))
				}
			}
		}
		table[n] = masks
	}
	return table
}()

// MatchMatrixCell resolves the cell for values: first an O(1) exact lookup,
// then wildcard fallback substituting MatrixWildcard ("*") for omitted
// dimensions, ordered by most exact dimensions matched and breaking ties by
// preferring earlier exact dimensions left-to-right.
func MatchMatrixCell[V any](cells map[string]V, values []string) (cellKey string, cell V, ok bool) {
	var zero V
	n := len(values)
	if len(cells) == 0 || n == 0 || n > MaxMatrixDimensions {
		return "", zero, false
	}
	exact := EncodeMatrixCellKey(values...)
	if c, found := cells[exact]; found {
		return exact, c, true
	}
	var candidate [MaxMatrixDimensions]string
	cand := candidate[:n]
	for _, mask := range matrixFallbackMasks[n] {
		for i := range n {
			if mask&(1<<(n-1-i)) != 0 {
				cand[i] = values[i]
			} else {
				cand[i] = MatrixWildcard
			}
		}
		key := EncodeMatrixCellKey(cand...)
		if c, found := cells[key]; found {
			return key, c, true
		}
	}
	return "", zero, false
}

// EachAmount calls f with each of the rate card's money fields, which f may
// inspect or change in place.
func (r *RatePrice) EachAmount(f func(*Decimal) error) error {
	var fields []*Decimal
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
