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
