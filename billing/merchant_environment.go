package billing

import (
	"fmt"
	"strings"
)

// MerchantEnvironment is a merchant book's money environment: live (real money)
// or test (firewalled test/sandbox/devnet book).
type MerchantEnvironment string

const (
	// MerchantEnvironmentLive is the merchant's real-money production book.
	MerchantEnvironmentLive MerchantEnvironment = "live"
	// MerchantEnvironmentTest is the merchant's firewalled test book.
	MerchantEnvironmentTest MerchantEnvironment = "test"
)

// NormalizeMerchantEnvironment returns live or test, defaulting empty to live.
func NormalizeMerchantEnvironment(raw MerchantEnvironment) (MerchantEnvironment, error) {
	switch strings.ToLower(strings.TrimSpace(string(raw))) {
	case "", string(MerchantEnvironmentLive):
		return MerchantEnvironmentLive, nil
	case string(MerchantEnvironmentTest):
		return MerchantEnvironmentTest, nil
	default:
		return "", fmt.Errorf("invalid merchant environment %q: must be live or test", raw)
	}
}

// ParseMerchantSelector parses a merchant selector in "<slug>" (defaults to
// live), "<slug>:live", or "<slug>:test" form.
func ParseMerchantSelector(raw string) (slug string, env MerchantEnvironment, explicit bool, err error) {
	raw = strings.ToLower(strings.TrimSpace(raw))
	if raw == "" {
		return "", "", false, fmt.Errorf("invalid merchant selector %q: empty", raw)
	}
	left, right, hasColon := strings.Cut(raw, ":")
	if !hasColon {
		return left, MerchantEnvironmentLive, false, nil
	}
	if left == "" || right == "" || strings.Contains(right, ":") {
		return "", "", false, fmt.Errorf("invalid merchant selector %q: expected <slug> or <slug>:<live|test>", raw)
	}
	parsed, err := NormalizeMerchantEnvironment(MerchantEnvironment(right))
	if err != nil {
		return "", "", false, err
	}
	return left, parsed, true, nil
}
