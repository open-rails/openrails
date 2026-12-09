package taxproviders

import (
	"fmt"
	"strings"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/integrations/tax/anrok"
	"github.com/open-rails/openrails/internal/shared/normalize"
)

func init() {
	RegisterDescriptor(AnrokDriver{}.Descriptor())
}

// AnrokDriver constructs a standalone Anrok billing.TaxCalculator from a
// merchant's Vault-backed tax_providers/<key> document.
type AnrokDriver struct{}

func (AnrokDriver) Descriptor() Descriptor {
	return Descriptor{
		Kind:         string(billing.TaxProviderAnrok),
		DisplayName:  "Anrok",
		Environments: []string{"live", "test"},
		Settings: []SettingKey{
			{Name: SettingDefaultProductID, Kind: ValueString, Required: false},
		},
		Secrets: []SecretKey{
			{Name: SecretAPIKey, Required: true, MerchantWritable: true},
		},
		ValidateSettings: validateAnrokSettings,
	}
}

func validateAnrokSettings(settings map[string]any) error {
	raw, ok := settings[SettingDefaultProductID]
	if !ok || raw == nil {
		return nil
	}
	s, ok := raw.(string)
	if !ok {
		return fmt.Errorf("%s must be a string", SettingDefaultProductID)
	}
	trimmed := strings.TrimSpace(s)
	if len(trimmed) > 128 {
		return fmt.Errorf("%s must be at most 128 bytes", SettingDefaultProductID)
	}
	if normalize.ContainsControlChar(trimmed) {
		return fmt.Errorf("%s must not contain control characters", SettingDefaultProductID)
	}
	return nil
}

func (AnrokDriver) New(creds Credentials) (billing.TaxCalculator, error) {
	defaultProductID, _ := creds.Settings[SettingDefaultProductID].(string)
	return anrok.New(anrok.Config{
		APIKey:                strings.TrimSpace(creds.Secrets[SecretAPIKey]),
		BaseURL:               strings.TrimSpace(creds.EndpointOverride),
		DefaultProductID:      strings.TrimSpace(defaultProductID),
		ProviderKey:           creds.Key,
		Policy:                creds.Policy,
		Transport:             creds.Transport,
		AllowInsecureLoopback: creds.AllowInsecureLoopback,
	})
}
