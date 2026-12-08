package config

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/shippingproviders"
)

func TestConfigurationFieldsIncludesShippingProvidersAndVaultRefusal(t *testing.T) {
	shippingproviders.RegisterDescriptor(shippingproviders.Descriptor{
		Kind:         "stub_cfg_shipping_test",
		DisplayName:  "Stub Shipping",
		Environments: []string{"live", "test"},
		Settings:     []shippingproviders.SettingKey{{Name: "carrier_filter", Kind: shippingproviders.ValueString}},
		Secrets:      []shippingproviders.SecretKey{{Name: "api_key", Required: true, MerchantWritable: true}},
	})

	doc := billing.MerchantDocument{
		Slug: "acme",
		ShippingProviders: billing.ShippingProviders{
			"primary": {
				Kind:        billing.ShippingProviderKind("stub_cfg_shipping_test"),
				Environment: billing.EnvironmentLive,
				Active:      true,
				Settings:    map[string]any{"carrier_filter": "USPS"},
				Secrets:     map[string]string{"api_key": "sk_live_test"},
			},
		},
	}

	fields := ConfigurationFields(doc)
	require.Contains(t, fields, "shipping_providers")

	vaultCfg := &billing.Config{
		Vault: billing.VaultConfig{KVMount: "secret"},
	}
	err := RefuseDeclarationBesideVault(vaultCfg, "acme", doc)
	require.Error(t, err)
	require.ErrorIs(t, err, ErrDeclarationBesideVault)
	require.Contains(t, err.Error(), "shipping_providers")

	decoded, err := DecodeShippingProviderDocument(map[string]any{
		"kind":           "stub_cfg_shipping_test",
		"environment":    "test",
		"active":         true,
		"carrier_filter": "USPS",
		"secrets":        map[string]any{"api_key": "sk_test_1"},
	})
	require.NoError(t, err)
	require.Equal(t, "stub_cfg_shipping_test", decoded.Kind)
	require.Equal(t, "test", decoded.Environment)
	require.True(t, decoded.Active)
	require.Equal(t, "USPS", decoded.Settings["carrier_filter"])
	require.Equal(t, "sk_test_1", decoded.Secrets["api_key"])

	_, err = DecodeShippingProviderDocument(map[string]any{
		"kind":       "stub_cfg_shipping_test",
		"bogus_knob": "nope",
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "bogus_knob")
}
