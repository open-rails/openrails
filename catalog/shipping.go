package catalog

import "fmt"

// MaxShippingMeasure bounds ShippingSpec metric dimensions (millimeters) and
// mass (grams) to prevent nonsensical or overflowing values.
const MaxShippingMeasure = 100_000_000

// ShippingSpec describes optional physical package attributes for a shippable
// product. All numeric fields use non-negative integer metric units (grams and
// millimeters) when set.
type ShippingSpec struct {
	WeightGrams       *int `json:"weight_grams,omitempty" yaml:"weight_grams,omitempty"`
	LengthMM          *int `json:"length_mm,omitempty" yaml:"length_mm,omitempty"`
	WidthMM           *int `json:"width_mm,omitempty" yaml:"width_mm,omitempty"`
	HeightMM          *int `json:"height_mm,omitempty" yaml:"height_mm,omitempty"`
	RequiresSignature bool `json:"requires_signature,omitempty" yaml:"requires_signature,omitempty"`
}

// Validate checks that every set physical measurement is within bounds.
func (s ShippingSpec) Validate() error {
	for _, field := range []struct {
		name string
		val  *int
	}{
		{"weight_grams", s.WeightGrams},
		{"length_mm", s.LengthMM},
		{"width_mm", s.WidthMM},
		{"height_mm", s.HeightMM},
	} {
		if field.val != nil && (*field.val < 0 || *field.val > MaxShippingMeasure) {
			return fmt.Errorf("shipping_spec.%s must be between 0 and %d", field.name, MaxShippingMeasure)
		}
	}
	return nil
}
