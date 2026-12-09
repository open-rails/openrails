package taxproviders

import (
	"errors"
	"fmt"
	"strings"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/integrations/tax/sphere"
	"github.com/open-rails/openrails/internal/shared/normalize"
)

const (
	// SettingDefaultProductID is the optional fallback Sphere product_id used
	// when a taxable line supplies neither TaxCode nor ProductKey.
	SettingDefaultProductID = "default_product_id"
)

func init() {
	RegisterDescriptor(SphereDriver{}.Descriptor())
}

// SphereDriver constructs a standalone sphere.Client implementing
// billing.TaxCalculator from a merchant's Vault-backed tax_providers/<key>
// document.
type SphereDriver struct{}

func (SphereDriver) Descriptor() Descriptor {
	return Descriptor{
		Kind:         string(billing.TaxProviderSphere),
		DisplayName:  "Sphere",
		Environments: []string{"live", "test"},
		Settings: []SettingKey{
			{Name: SettingDefaultProductID, Kind: ValueString, Required: false},
		},
		Secrets: []SecretKey{
			{Name: SecretAPIKey, Required: true, MerchantWritable: true},
		},
		ValidateSettings: validateSphereSettings,
	}
}

func validateSphereSettings(settings map[string]any) error {
	raw, ok := settings[SettingDefaultProductID]
	if !ok || raw == nil {
		return nil
	}
	s, ok := raw.(string)
	if !ok {
		return fmt.Errorf("%s must be a string", SettingDefaultProductID)
	}
	trimmed := strings.TrimSpace(s)
	if len(trimmed) > 255 {
		return fmt.Errorf("%s must be at most 255 characters", SettingDefaultProductID)
	}
	if normalize.ContainsControlChar(trimmed) {
		return fmt.Errorf("%s must not contain control characters", SettingDefaultProductID)
	}
	return nil
}

func (SphereDriver) New(creds Credentials) (billing.TaxCalculator, error) {
	apiKey := strings.TrimSpace(creds.Secrets[SecretAPIKey])
	if apiKey == "" {
		return nil, errors.New("taxproviders/sphere: api_key secret is required")
	}
	var defaultProductID string
	if raw, ok := creds.Settings[SettingDefaultProductID]; ok && raw != nil {
		s, ok := raw.(string)
		if !ok {
			return nil, fmt.Errorf("taxproviders/sphere: %s must be a string", SettingDefaultProductID)
		}
		defaultProductID = strings.TrimSpace(s)
	}
	return sphere.NewClient(sphere.Config{
		BaseURL:               creds.EndpointOverride,
		APIKey:                apiKey,
		DefaultProductID:      defaultProductID,
		ProviderKey:           creds.Key,
		Policy:                creds.Policy,
		Transport:             creds.Transport,
		AllowInsecureLoopback: creds.AllowInsecureLoopback,
	})
}
