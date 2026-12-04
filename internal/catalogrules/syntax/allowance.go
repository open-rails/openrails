package syntax

import (
	"fmt"
	"regexp"

	"github.com/open-rails/openrails/internal/currency"
)

// balanceAllowance is catalog.BalanceAllowance, the reserved allowance key.
const balanceAllowance = "balance"

// ratedSpendMeter mirrors catalog.RatedSpendMeter.
const ratedSpendMeter = "rated-spend"

var (
	allowanceKeyPattern  = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,63}$`)
	allowanceUnitPattern = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)
)

// ValidateAllowanceKey refuses a key that is not a lowercase identifier of at
// most 64 bytes, and the reserved key balance.
func ValidateAllowanceKey(key string) error {
	if key == balanceAllowance {
		return fmt.Errorf("allowance key %q is reserved for the prepaid balance and credit line", key)
	}
	if !allowanceKeyPattern.MatchString(key) {
		return fmt.Errorf("allowance key %q must match %s", key, allowanceKeyPattern)
	}
	return nil
}

// AllowanceUnitCurrency reports whether an allowance's unit is a currency code, as
// the registry writes it.
func AllowanceUnitCurrency(unit string) bool {
	units, ok := currency.Lookup(unit)
	return ok && units.Code == unit
}

// ValidateAllowanceUnit refuses a unit that is neither a named unit (lowercase)
// nor a registered currency code.
func ValidateAllowanceUnit(unit string) error {
	if allowanceUnitPattern.MatchString(unit) || AllowanceUnitCurrency(unit) {
		return nil
	}
	return fmt.Errorf("allowance unit %q must be a lowercase name matching %s or a currency code", unit, allowanceUnitPattern)
}

// ValidateAllowanceMeasurement checks the meter and unit of a complete allowance.
func ValidateAllowanceMeasurement(meter, unit string) error {
	if meter == "" {
		return fmt.Errorf("an allowance requires a meter")
	}
	if err := ValidateApplicationKey(meter, "meter"); err != nil {
		return err
	}
	switch {
	case AllowanceUnitCurrency(unit) && meter != ratedSpendMeter:
		return fmt.Errorf("a currency allowance requires the rated-spend meter")
	case !AllowanceUnitCurrency(unit) && meter == ratedSpendMeter:
		return fmt.Errorf("the rated-spend meter requires a currency unit")
	}
	return nil
}
