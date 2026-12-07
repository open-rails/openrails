package config

import (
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
	// Valid literal loopback accepted and reported in Fakes().
	okEP := ProviderEndpoints{NumeralAPIURL: "http://127.0.0.1:18080"}
	require.NoError(t, okEP.Validate())
	require.Equal(t, []string{"Deps.ProviderEndpoints.NumeralAPIURL"}, okEP.Fakes())

	// Hostname or non-loopback IP refused.
	for _, bad := range []string{
		"https://api.numeralhq.com",
		"http://localhost:18080",
		"http://10.0.0.1:18080",
	} {
		err := ProviderEndpoints{NumeralAPIURL: bad}.Validate()
		require.Error(t, err, bad)
		require.ErrorIs(t, err, ErrLoopbackEndpoint)
		require.Contains(t, err.Error(), "NumeralAPIURL")
	}
}
