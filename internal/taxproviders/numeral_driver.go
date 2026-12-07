package taxproviders

import (
	"context"
	"fmt"
	"strings"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/integrations/tax/numeral"
)

const (
	// SettingIPResolution optionally configures Numeral IP-based location
	// resolution ("off" | "lenient" | "strict").
	SettingIPResolution = "ip_resolution"
)

func init() {
	RegisterDescriptor(NumeralDriver{}.Descriptor())
}

// NumeralDriver adapts the standalone internal/integrations/tax/numeral client
// onto the per-merchant taxproviders.Driver interface.
type NumeralDriver struct{}

func (NumeralDriver) Descriptor() Descriptor {
	return Descriptor{
		Kind:         string(billing.TaxProviderNumeral),
		DisplayName:  "Numeral",
		Environments: []string{"live", "sandbox"},
		Settings: []SettingKey{
			{Name: SettingIPResolution, Kind: ValueString, Required: false},
		},
		Secrets: []SecretKey{
			{Name: SecretAPIKey, Required: true, MerchantWritable: true},
		},
		ValidateSettings: validateNumeralSettings,
		ValidateSecrets:  validateNumeralSecrets,
	}
}

func validateNumeralSettings(settings map[string]any) error {
	if settings == nil {
		return nil
	}
	raw, ok := settings[SettingIPResolution]
	if !ok || raw == nil {
		return nil
	}
	s, ok := raw.(string)
	if !ok {
		return fmt.Errorf("%s must be a string", SettingIPResolution)
	}
	if _, err := numeral.ValidateIPResolution(s); err != nil {
		return err
	}
	return nil
}

func validateNumeralSecrets(environment string, secrets map[string]string) error {
	return numeral.ValidateAPIKey(environment, secrets[SecretAPIKey])
}

func (NumeralDriver) New(creds Credentials) (billing.TaxCalculator, error) {
	ipResRaw, _ := creds.Settings[SettingIPResolution].(string)
	ipRes, err := numeral.ValidateIPResolution(ipResRaw)
	if err != nil {
		return nil, fmt.Errorf("taxproviders/numeral: %w", err)
	}
	client, err := numeral.NewClient(numeral.Config{
		APIKey:                strings.TrimSpace(creds.Secrets[SecretAPIKey]),
		Environment:           creds.Environment,
		IPResolution:          ipRes,
		BaseURL:               creds.EndpointOverride,
		Policy:                creds.Policy,
		Transport:             creds.Transport,
		AllowInsecureLoopback: creds.AllowInsecureLoopback,
	})
	if err != nil {
		return nil, err
	}
	return &numeralCalculator{
		providerKey: creds.Key,
		client:      client,
	}, nil
}

type numeralCalculator struct {
	providerKey string
	client      *numeral.Client
}

func (c *numeralCalculator) Calculate(ctx context.Context, req billing.TaxCalculationRequest) (billing.TaxCalculationResult, error) {
	res, err := c.client.Calculate(ctx, req)
	if err != nil {
		return billing.TaxCalculationResult{}, err
	}
	if c.providerKey != "" {
		res.ProviderKey = c.providerKey
	}
	return res, nil
}

func (c *numeralCalculator) Commit(ctx context.Context, req billing.TaxCommitRequest) (billing.TaxCommitResult, error) {
	return c.client.Commit(ctx, req)
}

func (c *numeralCalculator) Reverse(ctx context.Context, req billing.TaxReversalRequest) (billing.TaxReversalResult, error) {
	return c.client.Reverse(ctx, req)
}
