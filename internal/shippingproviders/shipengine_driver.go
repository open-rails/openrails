package shippingproviders

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"unicode"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/integrations/shipping/shipengine"
	"github.com/open-rails/openrails/internal/integrations/shipping/shiphttp"
	"github.com/open-rails/openrails/internal/shared/httpx"
)

const (
	// KindShipEngine is the registered shipping provider kind for ShipEngine.
	KindShipEngine = "shipengine"
	// SettingShipEngineCarrierIDs is the required comma-separated list of
	// ShipEngine carrier IDs (for example "se-123456,se-789012").
	SettingShipEngineCarrierIDs = "carrier_ids"
	// SettingShipEngineBaseURL optionally overrides the ShipEngine REST v1
	// base URL (https public host in persisted settings; loopback allowed only
	// when AllowInsecureLoopback is explicitly enabled by tests/local dev).
	SettingShipEngineBaseURL = "base_url"
	// SecretShipEngineAPIKey is the write-only ShipEngine API key stored in Vault.
	SecretShipEngineAPIKey = "api_key"
)

func init() {
	RegisterDescriptor(ShipEngineDriver{}.Descriptor())
}

// ShipEngineDriver constructs a standalone shipengine.Client implementing
// billing.ShippingCalculator from a merchant's Vault-backed
// shipping_providers/<key> document.
type ShipEngineDriver struct{}

func (ShipEngineDriver) Descriptor() Descriptor {
	return Descriptor{
		Kind:         KindShipEngine,
		DisplayName:  "ShipEngine",
		Environments: []string{"live", "sandbox"},
		Settings: []SettingKey{
			{Name: SettingShipEngineCarrierIDs, Kind: ValueString, Required: true},
			{Name: SettingShipEngineBaseURL, Kind: ValueString, Required: false},
		},
		Secrets: []SecretKey{
			{Name: SecretShipEngineAPIKey, Required: true, MerchantWritable: true},
		},
		ValidateSettings: validateShipEngineSettings,
		ValidateSecrets:  validateShipEngineSecrets,
	}
}

func validateShipEngineSettings(settings map[string]any) error {
	rawCarriers, ok := settings[SettingShipEngineCarrierIDs].(string)
	if !ok {
		return fmt.Errorf("%s is required", SettingShipEngineCarrierIDs)
	}
	if _, err := shipengine.ParseCarrierIDs(rawCarriers); err != nil {
		return err
	}
	if rawBaseURL, exists := settings[SettingShipEngineBaseURL]; exists && rawBaseURL != nil {
		s, ok := rawBaseURL.(string)
		if !ok {
			return fmt.Errorf("%s must be a string", SettingShipEngineBaseURL)
		}
		for _, r := range s {
			if unicode.IsControl(r) {
				return fmt.Errorf("%s must not contain control characters", SettingShipEngineBaseURL)
			}
		}
		trimmed := strings.TrimSpace(s)
		if trimmed != "" {
			if _, err := shiphttp.ValidateBaseURL(trimmed, httpx.Policy{}, false); err != nil {
				return fmt.Errorf("%s: %w", SettingShipEngineBaseURL, err)
			}
		}
	}
	return nil
}

func validateShipEngineSecrets(environment string, secrets map[string]string) error {
	return shipengine.ValidateAPIKey(environment, secrets[SecretShipEngineAPIKey])
}

func (ShipEngineDriver) New(_ context.Context, opts BuildOptions) (billing.ShippingCalculator, error) {
	rawCarriers, ok := opts.Settings[SettingShipEngineCarrierIDs].(string)
	if !ok {
		return nil, errors.New("shippingproviders/shipengine: carrier_ids setting is required")
	}
	carrierIDs, err := shipengine.ParseCarrierIDs(rawCarriers)
	if err != nil {
		return nil, fmt.Errorf("shippingproviders/shipengine: %w", err)
	}
	baseURL := strings.TrimSpace(opts.EndpointOverride)
	if baseURL == "" {
		if rawBaseURL, exists := opts.Settings[SettingShipEngineBaseURL]; exists && rawBaseURL != nil {
			s, ok := rawBaseURL.(string)
			if !ok {
				return nil, fmt.Errorf("shippingproviders/shipengine: %s must be a string", SettingShipEngineBaseURL)
			}
			for _, r := range s {
				if unicode.IsControl(r) {
					return nil, fmt.Errorf("shippingproviders/shipengine: %s must not contain control characters", SettingShipEngineBaseURL)
				}
			}
			baseURL = strings.TrimSpace(s)
		}
	}
	return shipengine.NewClient(shipengine.Config{
		Environment:           opts.Environment,
		BaseURL:               baseURL,
		APIKey:                opts.Secrets[SecretShipEngineAPIKey],
		CarrierIDs:            carrierIDs,
		Policy:                opts.Policy,
		Transport:             opts.Transport,
		AllowInsecureLoopback: opts.AllowInsecureLoopback,
	})
}
