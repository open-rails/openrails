package syntax

import (
	"fmt"
	"regexp"
	"strings"
)

const (
	// balanceAllowance is catalog.BalanceAllowance, the reserved allowance key.
	balanceAllowance = "balance"
	// LimitAllowancePrefix leads a merchant limit's allowance key: limit:<key>.
	LimitAllowancePrefix = "limit:"
)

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

// HoldAllowanceKind classifies a usage hold's allowance key.
type HoldAllowanceKind uint8

const (
	HoldAllowanceStandard HoldAllowanceKind = iota
	HoldAllowanceBalance
	HoldAllowanceLimit
)

// ParseHoldAllowance validates and classifies a usage hold's allowance key:
// "balance", a valid allowance key, or "limit:" followed by a valid allowance
// key (refusing "limit:balance", "limit:", and malformed suffixes).
func ParseHoldAllowance(key string) (HoldAllowanceKind, string, error) {
	if key == balanceAllowance {
		return HoldAllowanceBalance, key, nil
	}
	if suffix, ok := strings.CutPrefix(key, LimitAllowancePrefix); ok {
		if err := ValidateAllowanceKey(suffix); err != nil {
			return 0, "", fmt.Errorf("limit hold %q: %w", key, err)
		}
		return HoldAllowanceLimit, suffix, nil
	}
	if err := ValidateAllowanceKey(key); err != nil {
		return 0, "", err
	}
	return HoldAllowanceStandard, key, nil
}
