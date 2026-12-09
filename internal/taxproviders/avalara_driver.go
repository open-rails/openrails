package taxproviders

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/integrations/tax/avalara"
	"github.com/open-rails/openrails/internal/shared/normalize"
)

const (
	// SettingCompanyCode is the merchant's Avalara AvaTax company code.
	SettingCompanyCode = "company_code"
	// SettingOriginAddress is the optional shipFrom address object on an
	// Avalara AvaTax provider document.
	SettingOriginAddress = "origin_address"
	// SecretAccountID is the write-only Avalara Account ID stored in Vault.
	SecretAccountID = "account_id"
	// SecretLicenseKey is the write-only Avalara License Key stored in Vault.
	SecretLicenseKey = "license_key"
)

var avalaraCountryPattern = regexp.MustCompile(`^[A-Z]{2}$`)

func init() {
	RegisterDescriptor(AvalaraDriver{}.Descriptor())
}

// AvalaraDriver is the built-in Avalara AvaTax REST v2 external tax provider
// driver backed by the standalone internal/integrations/tax/avalara adapter.
type AvalaraDriver struct{}

func (AvalaraDriver) Descriptor() Descriptor {
	return Descriptor{
		Kind:         string(billing.TaxProviderAvalara),
		DisplayName:  "Avalara AvaTax",
		Environments: []string{"live", "sandbox"},
		Settings: []SettingKey{
			{Name: SettingCompanyCode, Kind: ValueString, Required: true},
			{Name: SettingOriginAddress, Kind: ValueObject, Required: false},
		},
		Secrets: []SecretKey{
			{Name: SecretAccountID, Required: true, MerchantWritable: true},
			{Name: SecretLicenseKey, Required: true, MerchantWritable: true},
		},
		ValidateSettings: validateAvalaraSettings,
	}
}

func validateAvalaraSettings(settings map[string]any) error {
	rawCode, _ := settings[SettingCompanyCode].(string)
	if normalize.ContainsControlChar(rawCode) {
		return fmt.Errorf("%s must not contain control characters", SettingCompanyCode)
	}
	code := strings.TrimSpace(rawCode)
	if code == "" {
		return fmt.Errorf("%s is required", SettingCompanyCode)
	}
	if code == "." || code == ".." {
		return fmt.Errorf("%s must not be %q", SettingCompanyCode, code)
	}
	if len(code) > 50 {
		return fmt.Errorf("%s must be at most 50 characters", SettingCompanyCode)
	}
	if rawOrigin, ok := settings[SettingOriginAddress]; ok && rawOrigin != nil {
		if _, err := parseOriginAddress(rawOrigin); err != nil {
			return err
		}
	}
	return nil
}

func parseOriginAddress(raw any) (*billing.TaxAddress, error) {
	if raw == nil {
		return nil, nil
	}
	m, ok := raw.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("%s must be an object", SettingOriginAddress)
	}
	if len(m) == 0 {
		return nil, nil
	}
	var addr billing.TaxAddress
	hasAny := false
	for k, v := range m {
		var maxBytes int
		switch k {
		case "country":
			maxBytes = 2
		case "state", "postal_code":
			maxBytes = 32
		case "city":
			maxBytes = 128
		case "line1", "line2":
			maxBytes = 256
		default:
			return nil, fmt.Errorf("%s does not accept field %q", SettingOriginAddress, k)
		}
		if v == nil {
			continue
		}
		s, ok := v.(string)
		if !ok {
			return nil, fmt.Errorf("%s.%s must be a string", SettingOriginAddress, k)
		}
		if !utf8.ValidString(s) {
			return nil, fmt.Errorf("%s.%s must be valid UTF-8", SettingOriginAddress, k)
		}
		if normalize.ContainsControlChar(s) {
			return nil, fmt.Errorf("%s.%s must not contain control characters", SettingOriginAddress, k)
		}
		s = strings.TrimSpace(s)
		if k != "country" && len(s) > maxBytes {
			return nil, fmt.Errorf("%s.%s must be at most %d bytes", SettingOriginAddress, k, maxBytes)
		}
		switch k {
		case "country":
			addr.Country = strings.ToUpper(s)
		case "state":
			addr.State = s
		case "postal_code":
			addr.PostalCode = s
		case "city":
			addr.City = s
		case "line1":
			addr.Line1 = s
		case "line2":
			addr.Line2 = s
		}
		if s != "" {
			hasAny = true
		}
	}
	if !hasAny {
		return nil, nil
	}
	if !avalaraCountryPattern.MatchString(addr.Country) {
		return nil, fmt.Errorf("%s.country must be a 2-letter ISO 3166-1 alpha-2 code", SettingOriginAddress)
	}
	return &addr, nil
}

func (AvalaraDriver) New(creds Credentials) (billing.TaxCalculator, error) {
	companyCode, _ := creds.Settings[SettingCompanyCode].(string)
	companyCode = strings.TrimSpace(companyCode)
	if companyCode == "" {
		return nil, errors.New("taxproviders/avalara: company_code setting is required")
	}
	var origin *billing.TaxAddress
	if rawOrigin, ok := creds.Settings[SettingOriginAddress]; ok && rawOrigin != nil {
		parsed, err := parseOriginAddress(rawOrigin)
		if err != nil {
			return nil, err
		}
		origin = parsed
	}
	accountID := strings.TrimSpace(creds.Secrets[SecretAccountID])
	if accountID == "" {
		return nil, errors.New("taxproviders/avalara: account_id secret is required")
	}
	licenseKey := strings.TrimSpace(creds.Secrets[SecretLicenseKey])
	if licenseKey == "" {
		return nil, errors.New("taxproviders/avalara: license_key secret is required")
	}
	return avalara.New(avalara.Config{
		Environment:           creds.Environment,
		BaseURL:               creds.EndpointOverride,
		AccountID:             accountID,
		LicenseKey:            licenseKey,
		CompanyCode:           companyCode,
		OriginAddress:         origin,
		ProviderKey:           creds.Key,
		Policy:                creds.Policy,
		Transport:             creds.Transport,
		AllowInsecureLoopback: creds.AllowInsecureLoopback,
	})
}
