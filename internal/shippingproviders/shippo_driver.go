package shippingproviders

import (
	"context"
	"fmt"
	"strings"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/integrations/shipping/shippo"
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
	return validateOptionalBaseURL(settings, SettingBaseURL, 2048)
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

	baseURL, err := resolveBaseURL(opts, SettingBaseURL, "shippingproviders/shippo")
	if err != nil {
		return nil, err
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
