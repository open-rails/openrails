package shippingproviders

import (
	"context"
	"fmt"
	"strings"
	"unicode"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/integrations/shipping/shiphttp"
	"github.com/open-rails/openrails/internal/integrations/shipping/shippo"
	"github.com/open-rails/openrails/internal/shared/httpx"
)

const (
	// KindShippo is the registered shipping provider kind for Shippo.
	KindShippo = "shippo"
	// SettingCarrierAccounts optionally restricts Shippo rate quotes to a
	// comma-separated list of Shippo carrier account object IDs.
	SettingCarrierAccounts = "carrier_accounts"
	// SettingBaseURL optionally overrides Shippo's API base URL (must be a
	// public HTTPS URL in persisted settings; loopback overrides are wired via
	// RouterOptions.Endpoints in non-live test environments).
	SettingBaseURL = "base_url"
	// SecretAPIKey is the write-only Shippo API token stored in Vault.
	SecretAPIKey = "api_key"
)

func init() {
	RegisterDescriptor(ShippoDriver{}.Descriptor())
}

// ShippoDriver adapts the standalone internal/integrations/shipping/shippo
// client onto the per-merchant shippingproviders.Driver interface.
type ShippoDriver struct{}

func (ShippoDriver) Descriptor() Descriptor {
	return Descriptor{
		Kind:         KindShippo,
		DisplayName:  "Shippo",
		Environments: []string{"live", "test"},
		Settings: []SettingKey{
			{Name: SettingCarrierAccounts, Kind: ValueString, Required: false},
			{Name: SettingBaseURL, Kind: ValueString, Required: false},
		},
		Secrets: []SecretKey{
			{Name: SecretAPIKey, Required: true, MerchantWritable: true},
		},
		ValidateSettings: validateShippoSettings,
		ValidateSecrets:  validateShippoSecrets,
	}
}

func validateShippoSettings(settings map[string]any) error {
	if settings == nil {
		return nil
	}
	if raw, ok := settings[SettingCarrierAccounts]; ok && raw != nil {
		s, ok := raw.(string)
		if !ok {
			return fmt.Errorf("%s must be a string", SettingCarrierAccounts)
		}
		if _, err := shippo.ParseCarrierAccounts(s); err != nil {
			return fmt.Errorf("%s: %w", SettingCarrierAccounts, err)
		}
	}
	if raw, ok := settings[SettingBaseURL]; ok && raw != nil {
		s, ok := raw.(string)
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
			if len(trimmed) > 2048 {
				return fmt.Errorf("%s must be at most 2048 bytes", SettingBaseURL)
			}
			// Require HTTPS and a public host in persisted settings (plain http://
			// loopback is never accepted in persisted Vault/document settings).
			if _, err := shiphttp.ValidateBaseURL(trimmed, httpx.Policy{}, false); err != nil {
				return fmt.Errorf("%s: %w", SettingBaseURL, err)
			}
		}
	}
	return nil
}

func validateShippoSecrets(environment string, secrets map[string]string) error {
	return shippo.ValidateAPIKey(environment, secrets[SecretAPIKey])
}

func (ShippoDriver) New(_ context.Context, opts BuildOptions) (billing.ShippingCalculator, error) {
	var carrierAccounts []string
	if raw, ok := opts.Settings[SettingCarrierAccounts]; ok && raw != nil {
		s, ok := raw.(string)
		if !ok {
			return nil, fmt.Errorf("shippingproviders/shippo: %s must be a string", SettingCarrierAccounts)
		}
		parsed, err := shippo.ParseCarrierAccounts(s)
		if err != nil {
			return nil, fmt.Errorf("shippingproviders/shippo: %s: %w", SettingCarrierAccounts, err)
		}
		carrierAccounts = parsed
	}

	baseURL := strings.TrimSpace(opts.EndpointOverride)
	if baseURL == "" {
		if raw, ok := opts.Settings[SettingBaseURL]; ok && raw != nil {
			s, ok := raw.(string)
			if !ok {
				return nil, fmt.Errorf("shippingproviders/shippo: %s must be a string", SettingBaseURL)
			}
			baseURL = strings.TrimSpace(s)
		}
	}

	return shippo.NewClient(shippo.Config{
		APIKey:                strings.TrimSpace(opts.Secrets[SecretAPIKey]),
		Environment:           opts.Environment,
		CarrierAccounts:       carrierAccounts,
		BaseURL:               baseURL,
		Policy:                opts.Policy,
		Transport:             opts.Transport,
		AllowInsecureLoopback: opts.AllowInsecureLoopback,
	})
}
