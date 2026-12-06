// Package entitlementrules provides pure validation rules for entitlement
// checks without database, engine, or authentication dependencies.
package entitlementrules

import (
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/catalogrules/syntax"
	"github.com/open-rails/openrails/internal/shared/apperr"
)

// ValidKey reports whether key is a non-empty valid UTF-8 entitlement key
// within MaxEntitlementKeyBytes and free of NUL bytes.
func ValidKey(key string) bool {
	return key != "" && len(key) <= syntax.MaxEntitlementKeyBytes && utf8.ValidString(key) && !strings.ContainsRune(key, 0)
}

// ValidatePrefix requires a byte prefix whose last byte is printable ASCII,
// so the byte after it bounds the prefix's range.
func ValidatePrefix(prefix string) error {
	if !ValidKey(prefix) {
		return apperr.Invalidf("a prefix is 1 to %d bytes of UTF-8 without NUL", syntax.MaxEntitlementKeyBytes).WithParam("prefix")
	}
	if last := prefix[len(prefix)-1]; last < 0x21 || last > 0x7E {
		return apperr.Invalidf("a prefix must end in a printable ASCII byte").WithParam("prefix")
	}
	return nil
}

// ValidateCheck refuses an entitlement check before it reads anything.
func ValidateCheck(params billing.CheckEntitlementsParams) error {
	if params.CustomerID.IsZero() {
		return apperr.Invalidf("valid customer_id required").WithParam("customer_id")
	}
	if len(params.Entitlements) == 0 && len(params.Prefixes) == 0 {
		return apperr.Invalidf("entitlements or prefixes is required").WithParam("entitlements")
	}
	if len(params.Entitlements) > billing.MaxEntitlementChecks {
		return apperr.Invalidf("at most %d entitlements per check", billing.MaxEntitlementChecks).WithParam("entitlements")
	}
	for _, key := range params.Entitlements {
		if strings.TrimSpace(key) == "" || !ValidKey(key) {
			return apperr.Invalidf("invalid entitlement key").WithParam("entitlements")
		}
	}
	if len(params.Prefixes) > billing.MaxEntitlementPrefixes {
		return apperr.Invalidf("at most %d prefixes per check", billing.MaxEntitlementPrefixes).WithParam("prefixes")
	}
	for i, prefix := range params.Prefixes {
		if err := ValidatePrefix(prefix); err != nil {
			return apperr.Invalidf("%s", err.Error()).WithParam("prefixes")
		}
		if slices.Contains(params.Prefixes[:i], prefix) {
			return apperr.Invalidf("duplicate prefix").WithParam("prefixes")
		}
	}
	if params.PrefixLimit < 0 || params.PrefixLimit > billing.MaxHeldEntitlements {
		return apperr.Invalidf("prefix_limit must be between 0 and %d", billing.MaxHeldEntitlements).WithParam("prefix_limit")
	}
	return nil
}
