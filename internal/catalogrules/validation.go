package catalogrules

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/catalogrules/syntax"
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

// ValidateRatePrice normalizes and validates one charge-model price at the
// price currency's decimal scale.
func ValidateRatePrice(where string, price *catalog.RatePrice, scale int) error {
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
		if price.PerUnit.MaximumAmount != "" {
			maxAmt, err := price.PerUnit.MaximumAmount.ParseInt64(scale)
			if err != nil {
				return fmt.Errorf("%s: maximum_amount: %w", where, err)
			}
			if maxAmt < 0 {
				return fmt.Errorf("%s: maximum_amount must be >= 0", where)
			}
			price.PerUnit.MaximumAmount = catalog.FormatDecimal(maxAmt, scale)
		}
		if price.PerUnit.Matrix == nil {
			if price.PerUnit.UnitAmount != "" {
				unitAmt, err := price.PerUnit.UnitAmount.ParseInt64(scale)
				if err != nil {
					return fmt.Errorf("%s: per_unit unit_amount: %w", where, err)
				}
				if unitAmt < 0 {
					return fmt.Errorf("%s: per_unit unit_amount must be >= 0", where)
				}
				price.PerUnit.UnitAmount = catalog.FormatDecimal(unitAmt, scale)
			}
		}
		if price.PerUnit.DivideBy < 0 || price.PerUnit.DivideBy > maxDivideBy {
			return fmt.Errorf("%s: divide_by must be from 0 to %d", where, maxDivideBy)
		}
		if price.PerUnit.Matrix != nil {
			if err := validateMatrix(where, price.PerUnit.Matrix, scale); err != nil {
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
		if err := validateTiers(where, price.Tiered.Tiers, scale); err != nil {
			return err
		}
	case catalog.ModelPackage:
		if price.Package == nil {
			return fmt.Errorf("%s: model package requires package block", where)
		}
		pkgSize, err := parseOptQty(price.Package.PackageSize)
		if err != nil {
			return fmt.Errorf("%s: package_size: %w", where, err)
		}
		if pkgSize <= 0 {
			return fmt.Errorf("%s: package_size must be > 0", where)
		}
		price.Package.PackageSize = catalog.FormatQuantity(pkgSize)
		pkgAmt, err := parseOptMoney(price.Package.Amount, scale)
		if err != nil {
			return fmt.Errorf("%s: package amount: %w", where, err)
		}
		if pkgAmt <= 0 {
			return fmt.Errorf("%s: package amount must be > 0", where)
		}
		price.Package.Amount = catalog.FormatDecimal(pkgAmt, scale)
		if price.Package.FreeUnits != "" {
			freeUnits, err := price.Package.FreeUnits.ParseQuantity()
			if err != nil {
				return fmt.Errorf("%s: free_units: %w", where, err)
			}
			if freeUnits < 0 {
				return fmt.Errorf("%s: free_units must be >= 0", where)
			}
			price.Package.FreeUnits = catalog.FormatQuantity(freeUnits)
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
func ValidateUsagePrice(where string, price *catalog.RatePrice, scale int) error {
	if err := ValidateRatePrice(where, price, scale); err != nil {
		return err
	}
	if price.Model == catalog.ModelTiered && price.Tiered.Mode == catalog.TierModeVolume {
		var prevUnit int64
		for i, t := range price.Tiered.Tiers {
			flatAmt, _ := parseOptMoney(t.FlatAmount, scale)
			unitAmt, _ := parseOptMoney(t.UnitAmount, scale)
			if flatAmt != 0 || i > 0 && unitAmt > prevUnit {
				return fmt.Errorf("%s: a metered volume price's unit amounts never rise with quantity, and it has no flat amounts", where)
			}
			prevUnit = unitAmt
		}
	}
	return nil
}

// ValidateMeterPrice verifies that a meter can supply a price's quantity.
func ValidateMeterPrice(where string, aggregation catalog.Aggregation, price catalog.RatePrice) error {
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
	price *catalog.RatePrice,
) error {
	if price != nil && price.PerUnit != nil && price.PerUnit.Matrix != nil {
		dimension := price.PerUnit.Matrix.Dimension
		if _, ok := dimensions[dimension]; !ok {
			return fmt.Errorf("%s matrix dimension %q is not one of the meter's dimensions", where, dimension)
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

func validateTiers(where string, tiers []catalog.RateTier, scale int) error {
	if len(tiers) == 0 {
		return fmt.Errorf("%s: tiered price requires tiers", where)
	}
	var previous int64
	for i := range tiers {
		tier := &tiers[i]
		if tier.UnitAmount != "" {
			u, err := tier.UnitAmount.ParseInt64(scale)
			if err != nil {
				return fmt.Errorf("%s: tier #%d unit_amount: %w", where, i+1, err)
			}
			if u < 0 {
				return fmt.Errorf("%s: tier #%d amounts must be >= 0", where, i+1)
			}
			tier.UnitAmount = catalog.FormatDecimal(u, scale)
		}
		if tier.FlatAmount != "" {
			f, err := tier.FlatAmount.ParseInt64(scale)
			if err != nil {
				return fmt.Errorf("%s: tier #%d flat_amount: %w", where, i+1, err)
			}
			if f < 0 {
				return fmt.Errorf("%s: tier #%d amounts must be >= 0", where, i+1)
			}
			tier.FlatAmount = catalog.FormatDecimal(f, scale)
		}
		last := i == len(tiers)-1
		switch {
		case tier.UpTo == nil && !last:
			return fmt.Errorf("%s: only the last tier may be unbounded (up_to omitted)", where)
		case tier.UpTo != nil && last:
			return fmt.Errorf("%s: the last tier must be unbounded (omit up_to)", where)
		case tier.UpTo != nil:
			upTo, err := tier.UpTo.ParseQuantity()
			if err != nil {
				return fmt.Errorf("%s: tier #%d up_to: %w", where, i+1, err)
			}
			if upTo <= previous {
				return fmt.Errorf(
					"%s: tier up_to values must strictly ascend (got %s after %s)",
					where,
					catalog.FormatQuantity(upTo),
					catalog.FormatQuantity(previous),
				)
			}
			canon := catalog.FormatQuantity(upTo)
			tier.UpTo = &canon
			previous = upTo
		}
	}
	return nil
}

func validateMatrix(where string, matrix *catalog.Matrix, scale int) error {
	matrix.Dimension = strings.TrimSpace(matrix.Dimension)
	if matrix.Dimension == "" {
		return fmt.Errorf("%s: matrix requires a dimension", where)
	}
	if len(matrix.Cells) == 0 {
		return fmt.Errorf("%s: matrix requires at least one cell", where)
	}
	for key, cell := range matrix.Cells {
		unitAmt, err := parseOptMoney(cell.UnitAmount, scale)
		if err != nil {
			return fmt.Errorf("%s: matrix cell %q unit_amount: %w", where, key, err)
		}
		if unitAmt < 0 {
			return fmt.Errorf("%s: matrix cell %q amounts must be >= 0", where, key)
		}
		cell.UnitAmount = catalog.FormatDecimal(unitAmt, scale)
		if cell.MaximumAmount != "" {
			maxAmt, err := cell.MaximumAmount.ParseInt64(scale)
			if err != nil {
				return fmt.Errorf("%s: matrix cell %q maximum_amount: %w", where, key, err)
			}
			if maxAmt < 0 {
				return fmt.Errorf("%s: matrix cell %q amounts must be >= 0", where, key)
			}
			cell.MaximumAmount = catalog.FormatDecimal(maxAmt, scale)
		}
		matrix.Cells[key] = cell
	}
	return nil
}
