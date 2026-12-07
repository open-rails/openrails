package shippingproviders

import (
	"context"
	"fmt"
	"strings"
	"unicode"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/integrations/shipping/easypost"
	"github.com/open-rails/openrails/internal/integrations/shipping/shiphttp"
	"github.com/open-rails/openrails/internal/shared/httpx"
)

func init() {
	RegisterDescriptor(EasyPostDriver{}.Descriptor())
}

// EasyPostDriver is the built-in EasyPost REST v2 external shipping provider
// driver backed by the standalone internal/integrations/shipping/easypost adapter.
type EasyPostDriver struct{}

func (EasyPostDriver) Descriptor() Descriptor {
	return Descriptor{
		Kind:         string(billing.ShippingProviderEasyPost),
		DisplayName:  "EasyPost",
		Environments: []string{"live", "test"},
		Settings: []SettingKey{
			{Name: SettingCarrierAccounts, Kind: ValueString, Required: false},
			{Name: SettingBaseURL, Kind: ValueString, Required: false},
		},
		Secrets: []SecretKey{
			{Name: SecretAPIKey, Required: true, MerchantWritable: true},
		},
		ValidateSettings: validateEasyPostSettings,
		ValidateSecrets:  validateEasyPostSecrets,
	}
}

func validateEasyPostSettings(settings map[string]any) error {
	if settings == nil {
		return nil
	}
	if rawAccounts, ok := settings[SettingCarrierAccounts]; ok && rawAccounts != nil {
		s, ok := rawAccounts.(string)
		if !ok {
			return fmt.Errorf("%s must be a string", SettingCarrierAccounts)
		}
		if _, err := easypost.ParseCarrierAccounts(s); err != nil {
			return err
		}
	}
	if rawURL, ok := settings[SettingBaseURL]; ok && rawURL != nil {
		s, ok := rawURL.(string)
		if !ok {
			return fmt.Errorf("%s must be a string", SettingBaseURL)
		}
		for _, r := range s {
			if unicode.IsControl(r) {
				return fmt.Errorf("%s must not contain control characters", SettingBaseURL)
			}
		}
		trimmed := strings.TrimSpace(s)
		if trimmed != "" {
			// Persisted settings require HTTPS and a public host under httpx.Policy;
			// loopback HTTP overrides are only supplied via ProviderEndpoints/RouterOptions.
			if _, err := shiphttp.ValidateBaseURL(trimmed, httpx.Policy{}, false); err != nil {
				return fmt.Errorf("%s: %w", SettingBaseURL, err)
			}
		}
	}
	return nil
}

func validateEasyPostSecrets(environment string, secrets map[string]string) error {
	return easypost.ValidateAPIKey(environment, secrets[SecretAPIKey])
}

func (EasyPostDriver) New(_ context.Context, opts BuildOptions) (billing.ShippingCalculator, error) {
	var carrierAccounts []string
	if rawAccounts, ok := opts.Settings[SettingCarrierAccounts]; ok && rawAccounts != nil {
		s, ok := rawAccounts.(string)
		if !ok {
			return nil, fmt.Errorf("shippingproviders/easypost: %s must be a string", SettingCarrierAccounts)
		}
		parsed, err := easypost.ParseCarrierAccounts(s)
		if err != nil {
			return nil, fmt.Errorf("shippingproviders/easypost: %w", err)
		}
		carrierAccounts = parsed
	}

	baseURL := strings.TrimSpace(opts.EndpointOverride)
	if baseURL == "" {
		if rawURL, ok := opts.Settings[SettingBaseURL]; ok && rawURL != nil {
			s, ok := rawURL.(string)
			if !ok {
				return nil, fmt.Errorf("shippingproviders/easypost: %s must be a string", SettingBaseURL)
			}
			baseURL = strings.TrimSpace(s)
		}
	}

	return easypost.New(easypost.Config{
		Environment:           opts.Environment,
		APIKey:                opts.Secrets[SecretAPIKey],
		BaseURL:               baseURL,
		CarrierAccounts:       carrierAccounts,
		Policy:                opts.Policy,
		Transport:             opts.Transport,
		AllowInsecureLoopback: opts.AllowInsecureLoopback,
	})
}
