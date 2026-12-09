package config

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
)

func TestConfigurationFieldsIncludesTaxProvidersAndVaultRefusal(t *testing.T) {
	doc := billing.MerchantDocument{
		Slug: "acme",
		TaxProviders: billing.TaxProviders{
			"primary": {
				Kind:        billing.TaxProviderHTTP,
				Environment: billing.EnvironmentLive,
				Active:      true,
				Settings:    map[string]any{"endpoint_url": "https://tax.example.com"},
				Secrets:     map[string]string{"api_key": "sk_live_test"},
			},
		},
	}

	fields := ConfigurationFields(doc)
	require.Contains(t, fields, "tax_providers")

	vaultCfg := &billing.Config{
		Vault: billing.VaultConfig{KVMount: "secret"},
	}
	err := RefuseDeclarationBesideVault(vaultCfg, "acme", doc)
	require.Error(t, err)
	require.ErrorIs(t, err, ErrDeclarationBesideVault)
	require.Contains(t, err.Error(), "tax_providers")
}

func TestProviderEndpointsNumeralAPIURLLoopbackAndFakes(t *testing.T) {
	// Valid literal loopback accepted and reported in ProviderEndpointFakes.
	okEP := billing.ProviderEndpoints{NumeralAPIURL: "http://127.0.0.1:18080"}
	require.NoError(t, ValidateProviderEndpoints(okEP))
	require.Equal(t, []string{"Deps.ProviderEndpoints.NumeralAPIURL"}, ProviderEndpointFakes(okEP))

	// Hostname or non-loopback IP refused.
	for _, bad := range []string{
		"https://api.numeralhq.com",
		"http://localhost:18080",
		"http://10.0.0.1:18080",
	} {
		err := ValidateProviderEndpoints(billing.ProviderEndpoints{NumeralAPIURL: bad})
		require.Error(t, err, bad)
		require.ErrorIs(t, err, ErrLoopbackEndpoint)
		require.Contains(t, err.Error(), "NumeralAPIURL")
	}
}

func TestDecodeTaxProviderDocumentAvalaraWithOriginAddress(t *testing.T) {
	fields := map[string]any{
		"kind":         "avalara",
		"environment":  "sandbox",
		"active":       true,
		"company_code": "ACME-US",
		"origin_address": map[string]any{
			"country":     "US",
			"state":       "WA",
			"postal_code": "98101",
			"city":        "Seattle",
			"line1":       "255 S King St",
		},
		"secrets": map[string]any{
			"account_id":  "2000123456",
			"license_key": "lic_sandbox_test",
		},
	}

	decoded, err := DecodeTaxProviderDocument(fields)
	require.NoError(t, err)
	require.Equal(t, "avalara", decoded.Kind)
	require.Equal(t, "sandbox", decoded.Environment)
	require.True(t, decoded.Active)
	require.Equal(t, "ACME-US", decoded.Settings["company_code"])
	origin, ok := decoded.Settings["origin_address"].(map[string]any)
	require.True(t, ok)
	require.Equal(t, "US", origin["country"])
	require.Equal(t, "WA", origin["state"])
	require.Equal(t, "2000123456", decoded.Secrets["account_id"])
	require.Equal(t, "lic_sandbox_test", decoded.Secrets["license_key"])

	// Round-trip through JSON (the Vault KV v2 wire representation) preserves
	// all Avalara settings, origin_address, and secrets.
	raw, err := json.Marshal(decoded.Fields())
	require.NoError(t, err)
	var wireFields map[string]any
	require.NoError(t, json.Unmarshal(raw, &wireFields))
	roundTrip, err := DecodeTaxProviderDocument(wireFields)
	require.NoError(t, err)
	require.Equal(t, decoded, roundTrip)
}
