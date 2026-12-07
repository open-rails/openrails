package customersession

import (
	"crypto/sha256"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
)

func TestSecretFormatAndHash(t *testing.T) {
	secret, hash, err := NewSecret()
	require.NoError(t, err)
	require.True(t, strings.HasPrefix(secret, SecretPrefix))
	require.Len(t, secret, 49)
	require.True(t, IsToken(secret))

	got, ok := Hash(secret)
	require.True(t, ok)
	require.Equal(t, hash, got)
	require.Equal(t, sha256.Sum256([]byte(secret)), got)

	// Two minted secrets are distinct.
	other, otherHash, err := NewSecret()
	require.NoError(t, err)
	require.NotEqual(t, secret, other)
	require.NotEqual(t, hash, otherHash)

	// Malformed tokens are rejected before DB lookup.
	for _, bad := range []string{
		"",
		"csess_",
		"csess_short",
		"pus_" + secret[len(SecretPrefix):],
		secret + "a",
		secret[:len(secret)-1],
		SecretPrefix + strings.Repeat("!", 43), // invalid base64url
		SecretPrefix + strings.Repeat("=", 43), // padding rejected by RawURLEncoding
	} {
		_, ok := Hash(bad)
		require.False(t, ok, "expected Hash(%q) to reject malformed secret", bad)
	}
}

func TestValidateScopes(t *testing.T) {
	got, err := ValidateScopes(nil)
	require.NoError(t, err)
	require.Equal(t, []string{"portal", "checkout"}, got)

	// Explicit empty slice is refused rather than silently elevated to defaults.
	_, err = ValidateScopes([]billing.CustomerSessionScope{})
	require.Error(t, err)

	got, err = ValidateScopes([]billing.CustomerSessionScope{billing.CustomerSessionScopePortal, billing.CustomerSessionScopePortal})
	require.NoError(t, err)
	require.Equal(t, []string{"portal"}, got)

	got, err = ValidateScopes([]billing.CustomerSessionScope{billing.CustomerSessionScopeReadOnly})
	require.NoError(t, err)
	require.Equal(t, []string{"read_only"}, got)

	_, err = ValidateScopes([]billing.CustomerSessionScope{billing.CustomerSessionScopeReadOnly, billing.CustomerSessionScopePortal})
	require.Error(t, err)

	_, err = ValidateScopes([]billing.CustomerSessionScope{"admin"})
	require.Error(t, err)
}

func TestValidateTTL(t *testing.T) {
	ttl, err := ValidateTTL(nil)
	require.NoError(t, err)
	require.Equal(t, billing.DefaultCustomerSessionTTLSeconds, ttl)

	for _, valid := range []int{60, 1800, 3600} {
		v := valid
		got, err := ValidateTTL(&v)
		require.NoError(t, err)
		require.Equal(t, valid, got)
	}
	for _, invalid := range []int{-1, 0, 59, 3601, 86400} {
		v := invalid
		_, err := ValidateTTL(&v)
		require.Error(t, err, "expected TTL %d to fail", invalid)
	}
}

func TestAllowsRouteScopeMatrix(t *testing.T) {
	cases := []struct {
		name   string
		scopes []string
		method string
		path   string
		want   bool
	}{
		// Non-/v1/me routes are NEVER allowed regardless of scope.
		{"admin route rejected for portal", []string{"portal", "checkout"}, http.MethodGet, "/v1/customers", false},
		{"admin route rejected for read_only", []string{"read_only"}, http.MethodGet, "/v1/invoices", false},
		{"public pricing rejected for csess scope", []string{"portal"}, http.MethodGet, "/v1/merchants/acme/pricing", false},

		// read_only allows GET/HEAD under mapped /v1/me/* routes and rejects writes and unmapped routes.
		{"read_only allows GET /v1/me", []string{"read_only"}, http.MethodGet, "/v1/me", true},
		{"read_only allows HEAD /v1/me/invoices", []string{"read_only"}, http.MethodHead, "/v1/me/invoices", true},
		{"read_only allows GET /v1/me/checkout-sessions/{id}", []string{"read_only"}, http.MethodGet, "/v1/me/checkout-sessions/{id}", true},
		{"read_only denies unmapped /v1/me/unknown", []string{"read_only"}, http.MethodGet, "/v1/me/unknown", false},
		{"read_only rejects POST /v1/me/subscriptions/{id}/cancel", []string{"read_only"}, http.MethodPost, "/v1/me/subscriptions/{id}/cancel", false},
		{"read_only rejects PUT /v1/me/default-payment-method", []string{"read_only"}, http.MethodPut, "/v1/me/default-payment-method", false},
		{"read_only rejects PATCH /v1/me/payment-methods/{id}", []string{"read_only"}, http.MethodPatch, "/v1/me/payment-methods/{id}", false},
		{"read_only rejects DELETE /v1/me/payment-methods/{id}", []string{"read_only"}, http.MethodDelete, "/v1/me/payment-methods/{id}", false},
		{"read_only allows GET /v1/me/addresses", []string{"read_only"}, http.MethodGet, "/v1/me/addresses", true},
		{"read_only allows GET /v1/me/addresses/{id}", []string{"read_only"}, http.MethodGet, "/v1/me/addresses/{id}", true},
		{"read_only rejects POST /v1/me/addresses", []string{"read_only"}, http.MethodPost, "/v1/me/addresses", false},
		{"read_only rejects PATCH /v1/me/addresses/{id}", []string{"read_only"}, http.MethodPatch, "/v1/me/addresses/{id}", false},
		{"read_only rejects DELETE /v1/me/addresses/{id}", []string{"read_only"}, http.MethodDelete, "/v1/me/addresses/{id}", false},
		{"read_only rejects POST /v1/me/addresses/{id}/default", []string{"read_only"}, http.MethodPost, "/v1/me/addresses/{id}/default", false},

		// portal scope allows account/portal routes and rejects checkout-sessions.
		{"portal allows GET /v1/me", []string{"portal"}, http.MethodGet, "/v1/me", true},
		{"portal allows GET /v1/me/config", []string{"portal"}, http.MethodGet, "/v1/me/config", true},
		{"portal allows POST /v1/me/subscriptions/{id}/cancel", []string{"portal"}, http.MethodPost, "/v1/me/subscriptions/{id}/cancel", true},
		{"portal allows PUT /v1/me/default-payment-method", []string{"portal"}, http.MethodPut, "/v1/me/default-payment-method", true},
		{"portal allows GET /v1/me/invoices", []string{"portal"}, http.MethodGet, "/v1/me/invoices", true},
		{"portal allows GET /v1/me/credit-transactions", []string{"portal"}, http.MethodGet, "/v1/me/credit-transactions", true},
		{"portal allows PUT /v1/me/low-balance-lines/{currency}", []string{"portal"}, http.MethodPut, "/v1/me/low-balance-lines/{currency}", true},
		{"portal allows GET /v1/me/usage", []string{"portal"}, http.MethodGet, "/v1/me/usage", true},
		{"portal allows GET /v1/me/allowances", []string{"portal"}, http.MethodGet, "/v1/me/allowances", true},
		{"portal allows GET /v1/me/entitlements", []string{"portal"}, http.MethodGet, "/v1/me/entitlements", true},
		{"portal allows GET /v1/me/access-tenure", []string{"portal"}, http.MethodGet, "/v1/me/access-tenure", true},
		{"portal allows POST /v1/me/stripe/billing-portal-sessions", []string{"portal"}, http.MethodPost, "/v1/me/stripe/billing-portal-sessions", true},
		{"portal allows PATCH /v1/me/payment-methods/{id}", []string{"portal"}, http.MethodPatch, "/v1/me/payment-methods/{id}", true},
		{"portal allows DELETE /v1/me/payment-methods/{id}", []string{"portal"}, http.MethodDelete, "/v1/me/payment-methods/{id}", true},
		{"portal allows GET /v1/me/addresses", []string{"portal"}, http.MethodGet, "/v1/me/addresses", true},
		{"portal allows POST /v1/me/addresses", []string{"portal"}, http.MethodPost, "/v1/me/addresses", true},
		{"portal allows GET /v1/me/addresses/{id}", []string{"portal"}, http.MethodGet, "/v1/me/addresses/{id}", true},
		{"portal allows PATCH /v1/me/addresses/{id}", []string{"portal"}, http.MethodPatch, "/v1/me/addresses/{id}", true},
		{"portal allows DELETE /v1/me/addresses/{id}", []string{"portal"}, http.MethodDelete, "/v1/me/addresses/{id}", true},
		{"portal allows POST /v1/me/addresses/{id}/default", []string{"portal"}, http.MethodPost, "/v1/me/addresses/{id}/default", true},
		{"portal rejects POST /v1/me/checkout-sessions", []string{"portal"}, http.MethodPost, "/v1/me/checkout-sessions", false},
		{"portal rejects GET /v1/me/checkout-sessions/draft", []string{"portal"}, http.MethodGet, "/v1/me/checkout-sessions/draft", false},

		// checkout scope allows checkout, GET/POST payment-methods, and specific invoice, rejecting portal-only and destructive card mutations.
		{"checkout allows GET /v1/me/config", []string{"checkout"}, http.MethodGet, "/v1/me/config", true},
		{"checkout allows POST /v1/me/checkout-sessions", []string{"checkout"}, http.MethodPost, "/v1/me/checkout-sessions", true},
		{"checkout allows POST /v1/me/checkout-sessions/{id}/pay", []string{"checkout"}, http.MethodPost, "/v1/me/checkout-sessions/{id}/pay", true},
		{"checkout allows GET /v1/me/invoices/{id}", []string{"checkout"}, http.MethodGet, "/v1/me/invoices/{id}", true},
		{"checkout allows POST /v1/me/invoices/{id}/pay", []string{"checkout"}, http.MethodPost, "/v1/me/invoices/{id}/pay", true},
		{"checkout allows GET /v1/me/payment-methods", []string{"checkout"}, http.MethodGet, "/v1/me/payment-methods", true},
		{"checkout allows POST /v1/me/payment-methods", []string{"checkout"}, http.MethodPost, "/v1/me/payment-methods", true},
		{"checkout allows POST /v1/me/payment-methods/{id}/confirm", []string{"checkout"}, http.MethodPost, "/v1/me/payment-methods/{id}/confirm", true},
		{"checkout rejects PATCH /v1/me/payment-methods/{id}", []string{"checkout"}, http.MethodPatch, "/v1/me/payment-methods/{id}", false},
		{"checkout rejects DELETE /v1/me/payment-methods/{id}", []string{"checkout"}, http.MethodDelete, "/v1/me/payment-methods/{id}", false},
		{"checkout rejects GET /v1/me", []string{"checkout"}, http.MethodGet, "/v1/me", false},
		{"checkout rejects GET /v1/me/invoices", []string{"checkout"}, http.MethodGet, "/v1/me/invoices", false},
		{"checkout rejects GET /v1/me/subscriptions", []string{"checkout"}, http.MethodGet, "/v1/me/subscriptions", false},
		{"checkout rejects POST /v1/me/subscriptions/{id}/cancel", []string{"checkout"}, http.MethodPost, "/v1/me/subscriptions/{id}/cancel", false},
		{"checkout rejects GET /v1/me/entitlements", []string{"checkout"}, http.MethodGet, "/v1/me/entitlements", false},
		{"checkout rejects PUT /v1/me/default-payment-method", []string{"checkout"}, http.MethodPut, "/v1/me/default-payment-method", false},
		{"checkout allows GET /v1/me/addresses", []string{"checkout"}, http.MethodGet, "/v1/me/addresses", true},
		{"checkout allows GET /v1/me/addresses/{id}", []string{"checkout"}, http.MethodGet, "/v1/me/addresses/{id}", true},
		{"checkout allows POST /v1/me/addresses", []string{"checkout"}, http.MethodPost, "/v1/me/addresses", true},
		{"checkout rejects PATCH /v1/me/addresses/{id}", []string{"checkout"}, http.MethodPatch, "/v1/me/addresses/{id}", false},
		{"checkout rejects DELETE /v1/me/addresses/{id}", []string{"checkout"}, http.MethodDelete, "/v1/me/addresses/{id}", false},
		{"checkout rejects POST /v1/me/addresses/{id}/default", []string{"checkout"}, http.MethodPost, "/v1/me/addresses/{id}/default", false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, AllowsRoute(tc.scopes, tc.method, tc.path))
		})
	}
}
