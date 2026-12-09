package customersessions

import (
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/shared/apperr"
)

// DefaultScopes are granted when CreateCustomerSessionParams.Scopes is empty.
var DefaultScopes = []billing.CustomerSessionScope{
	billing.CustomerSessionScopePortal,
	billing.CustomerSessionScopeCheckout,
}

// ValidateScopes normalizes and validates customer session scopes. Omitted
// (nil) defaults to ["portal", "checkout"]; an explicit empty slice is refused.
// read_only cannot be combined with any other scope.
func ValidateScopes(in []billing.CustomerSessionScope) ([]string, error) {
	if in == nil {
		return []string{string(billing.CustomerSessionScopePortal), string(billing.CustomerSessionScopeCheckout)}, nil
	}
	if len(in) == 0 {
		return nil, apperr.Invalidf("scopes must contain at least one scope").WithParam("scopes")
	}
	out := make([]string, 0, len(in))
	hasReadOnly := false
	for _, s := range in {
		switch s {
		case billing.CustomerSessionScopePortal, billing.CustomerSessionScopeCheckout:
		case billing.CustomerSessionScopeReadOnly:
			hasReadOnly = true
		default:
			return nil, apperr.Invalidf("scopes must contain only portal, checkout, or read_only").WithParam("scopes")
		}
		if !slices.Contains(out, string(s)) {
			out = append(out, string(s))
		}
	}
	if hasReadOnly && len(out) > 1 {
		return nil, apperr.Invalidf("read_only scope cannot be combined with other scopes").WithParam("scopes")
	}
	return out, nil
}

// ValidateTTL resolves and bounds ExpiresInSeconds to [60, 3600], defaulting
// to 1800 seconds.
func ValidateTTL(expiresInSeconds *int) (int, error) {
	if expiresInSeconds == nil {
		return billing.DefaultCustomerSessionTTLSeconds, nil
	}
	ttl := *expiresInSeconds
	if ttl < billing.MinCustomerSessionTTLSeconds || ttl > billing.MaxCustomerSessionTTLSeconds {
		return 0, apperr.Invalidf("expires_in_seconds must be between %d and %d",
			billing.MinCustomerSessionTTLSeconds, billing.MaxCustomerSessionTTLSeconds).WithParam("expires_in_seconds")
	}
	return ttl, nil
}

// AllowsRoute reports whether a customer session holding scopes may access the
// /v1/me/* catalog route identified by method and path. Routes outside /v1/me
// or unmapped routes are never allowed (default-deny).
func AllowsRoute(scopes []string, method, path string) bool {
	if path != "/v1/me" && !strings.HasPrefix(path, "/v1/me/") {
		return false
	}
	for _, scope := range scopes {
		switch billing.CustomerSessionScope(scope) {
		case billing.CustomerSessionScopeReadOnly:
			if (method == http.MethodGet || method == http.MethodHead) && (allowsPortal(path) || allowsCheckout(http.MethodGet, path)) {
				return true
			}
		case billing.CustomerSessionScopePortal:
			if allowsPortal(path) {
				return true
			}
		case billing.CustomerSessionScopeCheckout:
			if allowsCheckout(method, path) {
				return true
			}
		}
	}
	return false
}

func allowsPortal(path string) bool {
	switch path {
	case "/v1/me",
		"/v1/me/config",
		"/v1/me/default-payment-method",
		"/v1/me/credit-transactions",
		"/v1/me/allowances",
		"/v1/me/entitlements",
		"/v1/me/access-tenure",
		"/v1/me/portal-failures",
		"/v1/me/stripe/billing-portal-sessions":
		return true
	}
	for _, prefix := range []string{
		"/v1/me/subscriptions",
		"/v1/me/payment-methods",
		"/v1/me/addresses",
		"/v1/me/discounts",
		"/v1/me/invoices",
		"/v1/me/payments",
		"/v1/me/mandates",
		"/v1/me/low-balance-lines",
		"/v1/me/usage",
	} {
		if path == prefix || strings.HasPrefix(path, prefix+"/") {
			return true
		}
	}
	return false
}

func allowsCheckout(method, path string) bool {
	if path == "/v1/me/config" || path == "/v1/me/portal-failures" {
		return true
	}
	if path == "/v1/me/checkout-sessions" || strings.HasPrefix(path, "/v1/me/checkout-sessions/") {
		return true
	}
	// Checkout-only sessions may list saved payment methods and save/confirm a
	// new one during checkout, never edit (PATCH) or delete (DELETE) existing
	// vaulted payment methods.
	if path == "/v1/me/payment-methods" || strings.HasPrefix(path, "/v1/me/payment-methods/") {
		return method == http.MethodGet || method == http.MethodHead || method == http.MethodPost
	}
	// Checkout-only sessions may list/read saved addresses and create a new one
	// during checkout, never edit, delete, or change the default of existing addresses.
	if path == "/v1/me/addresses" {
		return method == http.MethodGet || method == http.MethodHead || method == http.MethodPost
	}
	if strings.HasPrefix(path, "/v1/me/addresses/") {
		return method == http.MethodGet || method == http.MethodHead
	}
	if path == "/v1/me/discounts" {
		return method == http.MethodGet || method == http.MethodHead
	}
	if path == "/v1/me/discounts/claim" {
		return method == http.MethodPost
	}
	// Specific invoice operations (/v1/me/invoices/{id}*), not the full
	// account invoice list (/v1/me/invoices).
	if strings.HasPrefix(path, "/v1/me/invoices/") {
		return true
	}
	return false
}

// ToWireScopes converts stored scope strings to typed wire scopes.
func ToWireScopes(scopes []string) []billing.CustomerSessionScope {
	out := make([]billing.CustomerSessionScope, len(scopes))
	for i, s := range scopes {
		out[i] = billing.CustomerSessionScope(s)
	}
	return out
}

// FormatCreatedBy returns a bounded non-empty actor label for audit storage.
func FormatCreatedBy(actor string) string {
	actor = strings.TrimSpace(actor)
	if actor == "" {
		return "merchant"
	}
	const maxLen = 256
	if len(actor) <= maxLen {
		return actor
	}
	// Truncate cleanly without exceeding 256 characters.
	r := []rune(actor)
	if len(r) > maxLen {
		return fmt.Sprintf("%s", string(r[:maxLen]))
	}
	return actor
}
