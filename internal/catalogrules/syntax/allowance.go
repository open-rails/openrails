package syntax

import (
	"fmt"
	"regexp"
)

// balanceAllowance is catalog.BalanceAllowance, the reserved allowance key.
const balanceAllowance = "balance"

var allowanceKeyPattern = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,63}$`)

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
