package catalogrules

import (
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"

	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/catalogrules/syntax"
	"github.com/open-rails/openrails/internal/ratecard"
)

// Meter is a meter's definition: what it counts and how it aggregates.
type Meter struct {
	Key           string
	EventType     string
	ValueProperty string
	Aggregation   catalog.Aggregation
	Unit          string
	// Dimensions name the event property each dimension reads.
	Dimensions map[string]string
}

var (
	invalidKeyChars   = regexp.MustCompile(`[^a-z0-9_-]+`)
	validAggregations = map[catalog.Aggregation]struct{}{
		catalog.AggregationSum:         {},
		catalog.AggregationCount:       {},
		catalog.AggregationMax:         {},
		catalog.AggregationMin:         {},
		catalog.AggregationUniqueCount: {},
		catalog.AggregationLatest:      {},
	}
	validRoundModes = map[catalog.Round]struct{}{
		"": {}, catalog.RoundHalfUp: {}, catalog.RoundUp: {}, catalog.RoundDown: {},
	}
)

// NormalizeKey returns the canonical merchant-scoped key used by catalog
// resources.
func NormalizeKey(value string) string {
	value = strings.ToLower(strings.TrimSpace(value))
	value = invalidKeyChars.ReplaceAllString(value, "-")
	return strings.Trim(value, "-_")
}

// ValidateMeter validates the exact key and normalizes a meter's definition.
func ValidateMeter(where string, meter *Meter) error {
	if meter == nil {
		return fmt.Errorf("%s: meter is required", where)
	}
	if meter.Key == catalog.RatedSpendMeter {
		return fmt.Errorf("%s: %q is a built-in meter", where, meter.Key)
	}
	if err := syntax.ValidateApplicationKey(meter.Key, "meter"); err != nil {
		return fmt.Errorf("%s: %w", where, err)
	}
	meter.EventType = strings.TrimSpace(meter.EventType)
	meter.ValueProperty = strings.TrimSpace(meter.ValueProperty)
	meter.Aggregation = catalog.Aggregation(strings.ToLower(strings.TrimSpace(string(meter.Aggregation))))
	meter.Unit = strings.TrimSpace(meter.Unit)
	if meter.Aggregation == "" {
		return fmt.Errorf("%s: aggregation is required", where)
	}
	if _, ok := validAggregations[meter.Aggregation]; !ok {
		return fmt.Errorf("%s: aggregation must be one of sum/count/max/min/unique_count/latest", where)
	}
	switch {
	case meter.Aggregation == catalog.AggregationCount && meter.ValueProperty != "":
		return fmt.Errorf("%s: aggregation count must not set value_property", where)
	case meter.Aggregation != catalog.AggregationCount && meter.ValueProperty == "":
		meter.ValueProperty = DefaultValueProperty
	}
	if meter.ValueProperty != "" {
		if err := ValidateProperty(meter.ValueProperty); err != nil {
			return fmt.Errorf("%s: value_property %w", where, err)
		}
	}
	dimensions := make(map[string]string, len(meter.Dimensions))
	for rawDimension, rawProperty := range meter.Dimensions {
		dimension := strings.TrimSpace(rawDimension)
		property := strings.TrimSpace(rawProperty)
		if dimension == "" || property == "" {
			return fmt.Errorf("%s: dimension names and properties must be non-empty", where)
		}
		if _, exists := dimensions[dimension]; exists {
			return fmt.Errorf("%s: duplicate dimension %q", where, dimension)
		}
		if err := ValidateProperty(property); err != nil {
			return fmt.Errorf("%s: dimension %q: %w", where, dimension, err)
		}
		dimensions[dimension] = property
	}
	meter.Dimensions = dimensions
	return nil
}

// BillingSupported reports whether the rater supports a meter's aggregation.
func BillingSupported(aggregation catalog.Aggregation) bool {
	switch catalog.Aggregation(strings.ToLower(strings.TrimSpace(string(aggregation)))) {
	case catalog.AggregationSum, catalog.AggregationCount:
		return true
	default:
		return false
	}
}

// ValidateRatePrice normalizes and validates one charge-model price.
func ValidateRatePrice(where string, price *ratecard.RatePrice) error {
	if price == nil {
		return fmt.Errorf("%s: price is required", where)
	}
	price.Model = catalog.Model(strings.ToLower(strings.TrimSpace(string(price.Model))))

	blocks := 0
	if price.PerUnit != nil {
		blocks++
	}
	if price.Tiered != nil {
		blocks++
	}
	if price.Package != nil {
		blocks++
	}
	if price.Model == catalog.ModelDynamic {
		if blocks != 0 {
			return fmt.Errorf("%s: model dynamic has no price block", where)
		}
		return nil
	}
	if blocks != 1 {
		return fmt.Errorf("%s: price model requires exactly one matching sub-block", where)
	}

	switch price.Model {
	case catalog.ModelPerUnit:
		if price.PerUnit == nil {
			return fmt.Errorf("%s: model per_unit requires per_unit block", where)
		}
		price.PerUnit.Round = catalog.Round(strings.ToLower(strings.TrimSpace(string(price.PerUnit.Round))))
		if _, ok := validRoundModes[price.PerUnit.Round]; !ok {
			return fmt.Errorf("%s: round must be up, down or half_up, got %q", where, price.PerUnit.Round)
		}
		if price.PerUnit.MaximumAmount < 0 {
			return fmt.Errorf("%s: maximum_amount must be >= 0", where)
		}
		if price.PerUnit.Matrix == nil && price.PerUnit.UnitAmount < 0 {
			return fmt.Errorf("%s: per_unit unit_amount must be >= 0", where)
		}
		if price.PerUnit.DivideBy < 0 || price.PerUnit.DivideBy > maxDivideBy {
			return fmt.Errorf("%s: divide_by must be from 0 to %d", where, maxDivideBy)
		}
		if price.PerUnit.Matrix != nil {
			if err := validateMatrix(where, price.PerUnit.Matrix); err != nil {
				return err
			}
		}
	case catalog.ModelTiered:
		if price.Tiered == nil {
			return fmt.Errorf("%s: model tiered requires tiered block", where)
		}
		price.Tiered.Mode = catalog.TierMode(strings.ToLower(strings.TrimSpace(string(price.Tiered.Mode))))
		if price.Tiered.Mode != catalog.TierModeVolume && price.Tiered.Mode != catalog.TierModeGraduated {
			return fmt.Errorf(
				"%s: tiered mode must be %q or %q, got %q",
				where,
				catalog.TierModeVolume,
				catalog.TierModeGraduated,
				price.Tiered.Mode,
			)
		}
		if err := validateTiers(where, price.Tiered.Tiers); err != nil {
			return err
		}
	case catalog.ModelPackage:
		if price.Package == nil {
			return fmt.Errorf("%s: model package requires package block", where)
		}
		if price.Package.PackageSize <= 0 {
			return fmt.Errorf("%s: package_size must be > 0", where)
		}
		if price.Package.Amount <= 0 {
			return fmt.Errorf("%s: package amount must be > 0", where)
		}
		if price.Package.FreeUnits < 0 {
			return fmt.Errorf("%s: free_units must be >= 0", where)
		}
	default:
		return fmt.Errorf("%s: model must be one of per_unit/tiered/package/dynamic, got %q", where, price.Model)
	}
	return nil
}

// ValidateUsagePrice validates a meter's price: no flat fee, and volume
// tiers only as discounts. A period's usage is priced from its total, so a
// volume band reached later reprices the period: a unit amount that rose
// with quantity, or a flat amount, would cost one unit more than any band's
// unit amount.
func ValidateUsagePrice(where string, price *ratecard.RatePrice) error {
	if err := ValidateRatePrice(where, price); err != nil {
		return err
	}
	if price.Model == catalog.ModelTiered {
		for i, t := range price.Tiered.Tiers {
			if t.FlatAmount != 0 {
				return fmt.Errorf("%s: a metered tiered price has no flat amounts", where)
			}
			if price.Tiered.Mode == catalog.TierModeVolume && i > 0 && t.UnitAmount > price.Tiered.Tiers[i-1].UnitAmount {
				return fmt.Errorf("%s: a metered volume price's unit amounts never rise with quantity, and it has no flat amounts", where)
			}
		}
	}
	return nil
}

// ValidateMeterPrice verifies that a meter can supply a price's quantity.
func ValidateMeterPrice(where string, aggregation catalog.Aggregation, price ratecard.RatePrice) error {
	if !BillingSupported(aggregation) {
		return fmt.Errorf("%s: aggregation %q is not supported for billing", where, aggregation)
	}
	if price.Model == catalog.ModelDynamic && aggregation != catalog.AggregationSum {
		return fmt.Errorf("%s: dynamic pricing requires a sum meter", where)
	}
	return nil
}

// ValidateFilter normalizes a meter filter and rejects ambiguous or empty
// dimensions and values.
func ValidateFilter(where string, filter *map[string][]string) error {
	if filter == nil {
		return fmt.Errorf("%s: filter is required", where)
	}
	normalized := make(map[string][]string, len(*filter))
	for rawKey, rawValues := range *filter {
		key := strings.TrimSpace(rawKey)
		if key == "" {
			return fmt.Errorf("%s: filter keys must be non-empty", where)
		}
		if _, exists := normalized[key]; exists {
			return fmt.Errorf("%s: duplicate filter key %q", where, key)
		}
		values := make([]string, 0, len(rawValues))
		seen := make(map[string]struct{}, len(rawValues))
		for _, rawValue := range rawValues {
			value := strings.TrimSpace(rawValue)
			if value == "" {
				return fmt.Errorf("%s: filter values must be non-empty", where)
			}
			if _, exists := seen[value]; exists {
				continue
			}
			seen[value] = struct{}{}
			values = append(values, value)
		}
		if len(values) == 0 {
			return fmt.Errorf("%s: filter %q must contain at least one value", where, key)
		}
		normalized[key] = values
	}
	*filter = normalized
	return nil
}

// ValidateDimensions verifies that filter and matrix dimensions are among
// the meter's declared dimensions.
func ValidateDimensions(
	where string,
	dimensions map[string]string,
	filter map[string][]string,
	price *ratecard.RatePrice,
) error {
	if price != nil && price.PerUnit != nil && price.PerUnit.Matrix != nil {
		for _, dimension := range price.PerUnit.Matrix.Dimensions {
			if _, ok := dimensions[dimension]; !ok {
				return fmt.Errorf("%s matrix dimension %q is not one of the meter's dimensions", where, dimension)
			}
		}
	}
	for key := range filter {
		if _, ok := dimensions[key]; !ok {
			return fmt.Errorf("%s filter key %q is not one of the meter's dimensions", where, key)
		}
	}
	return nil
}

// maxDivideBy is the most units a per-unit price divides by: its micro-units
// fit an int64.
const maxDivideBy = int64(^uint64(0)>>1) / catalog.Unit

func validateTiers(where string, tiers []ratecard.RateTier) error {
	if len(tiers) == 0 {
		return fmt.Errorf("%s: tiered price requires tiers", where)
	}
	var previous int64
	for i := range tiers {
		tier := &tiers[i]
		if tier.UnitAmount < 0 || tier.FlatAmount < 0 {
			return fmt.Errorf("%s: tier #%d amounts must be >= 0", where, i+1)
		}
		last := i == len(tiers)-1
		switch {
		case tier.UpTo == nil && !last:
			return fmt.Errorf("%s: only the last tier may be unbounded (up_to omitted)", where)
		case tier.UpTo != nil && last:
			return fmt.Errorf("%s: the last tier must be unbounded (omit up_to)", where)
		case tier.UpTo != nil:
			if *tier.UpTo <= previous {
				return fmt.Errorf(
					"%s: tier up_to values must strictly ascend (got %s after %s)",
					where,
					catalog.FormatQuantity(*tier.UpTo),
					catalog.FormatQuantity(previous),
				)
			}
			previous = *tier.UpTo
		}
	}
	return nil
}

func validateMatrix(where string, matrix *ratecard.Matrix) error {
	if len(matrix.Dimensions) == 0 {
		return fmt.Errorf("%s: matrix requires at least one dimension", where)
	}
	if len(matrix.Dimensions) > catalog.MaxMatrixDimensions {
		return fmt.Errorf("%s: matrix supports at most %d dimensions, got %d", where, catalog.MaxMatrixDimensions, len(matrix.Dimensions))
	}
	seen := make(map[string]struct{}, len(matrix.Dimensions))
	for i, raw := range matrix.Dimensions {
		dim := strings.TrimSpace(raw)
		if dim == "" {
			return fmt.Errorf("%s: matrix dimension names must be non-empty", where)
		}
		if _, dup := seen[dim]; dup {
			return fmt.Errorf("%s: duplicate matrix dimension %q", where, dim)
		}
		seen[dim] = struct{}{}
		matrix.Dimensions[i] = dim
	}
	if len(matrix.Cells) == 0 {
		return fmt.Errorf("%s: matrix requires at least one cell", where)
	}
	for _, key := range slices.Sorted(maps.Keys(matrix.Cells)) {
		parts, err := catalog.ParseMatrixCellKey(key, len(matrix.Dimensions))
		if err != nil {
			return fmt.Errorf("%s: %w", where, err)
		}
		if canonical := catalog.EncodeMatrixCellKey(parts...); canonical != key {
			return fmt.Errorf("%s: matrix cell key %q is not canonical (expected %q)", where, key, canonical)
		}
		cell := matrix.Cells[key]
		if cell.UnitAmount < 0 || cell.MaximumAmount < 0 {
			return fmt.Errorf("%s: matrix cell %q amounts must be >= 0", where, key)
		}
	}
	return nil
}
