package shipping

import (
	"encoding/base64"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/cardguard"
	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/currency"
	"github.com/open-rails/openrails/internal/shared/apperr"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

const (
	// MaxDeliveryDays bounds handling and transit day counts on manual rates and
	// merchant settings so calendar math never overflows or emits absurd dates.
	MaxDeliveryDays = 365
	// DefaultWebhookTimeoutSeconds is the default HTTP timeout for the standalone
	// shipping webhook adapter.
	DefaultWebhookTimeoutSeconds = 5
	// MinWebhookTimeoutSeconds and MaxWebhookTimeoutSeconds bound webhook timeouts.
	MinWebhookTimeoutSeconds = 1
	MaxWebhookTimeoutSeconds = 15

	webhookSecretPrefix   = "whsec_"
	minWebhookSecretBytes = 24
	maxWebhookSecretBytes = 64
)

var (
	countryCodePattern = regexp.MustCompile(`^[A-Z]{2}$`)
	currencyPattern    = regexp.MustCompile(`^[A-Z]{3}$`)
)

// NormalizeShippingProfile validates a product or rate shipping_profile (1..64
// bytes, trimmed, valid UTF-8, no NUL, no PAN). Nil or blank returns nil.
func NormalizeShippingProfile(in *string, param string) (*string, error) {
	if in == nil {
		return nil, nil
	}
	if param == "" {
		param = "shipping_profile"
	}
	v, err := cleanShortText(*in, param, 64)
	if err != nil {
		return nil, err
	}
	if v == "" {
		return nil, nil
	}
	return &v, nil
}

// NormalizeShippingSpec validates an optional catalog.ShippingSpec.
func NormalizeShippingSpec(in *catalog.ShippingSpec, param string) (*catalog.ShippingSpec, error) {
	if in == nil {
		return nil, nil
	}
	if param == "" {
		param = "shipping_spec"
	}
	if err := in.Validate(); err != nil {
		return nil, apperr.Invalidf("%s", err.Error()).WithParam(param)
	}
	out := &catalog.ShippingSpec{
		WeightGrams:       cloneIntPtr(in.WeightGrams),
		LengthMM:          cloneIntPtr(in.LengthMM),
		WidthMM:           cloneIntPtr(in.WidthMM),
		HeightMM:          cloneIntPtr(in.HeightMM),
		RequiresSignature: in.RequiresSignature,
	}
	return out, nil
}

// NormalizeAddress validates and canonicalizes a ShippingAddress.
func NormalizeAddress(in *billing.ShippingAddress, paramPrefix string) (*billing.ShippingAddress, error) {
	if in == nil {
		return nil, nil
	}
	if paramPrefix == "" {
		paramPrefix = "shipping_address"
	}
	country := strings.ToUpper(strings.TrimSpace(in.Country))
	if !countryCodePattern.MatchString(country) {
		return nil, apperr.Invalidf("%s.country must be a 2-letter ISO 3166-1 alpha-2 code", paramPrefix).WithParam(paramPrefix + ".country")
	}
	line1, err := cleanShortText(in.Line1, paramPrefix+".line1", 256)
	if err != nil {
		return nil, err
	}
	if line1 == "" {
		return nil, apperr.Invalidf("%s.line1 is required", paramPrefix).WithParam(paramPrefix + ".line1")
	}
	line2, err := cleanShortText(in.Line2, paramPrefix+".line2", 256)
	if err != nil {
		return nil, err
	}
	city, err := cleanShortText(in.City, paramPrefix+".city", 128)
	if err != nil {
		return nil, err
	}
	if city == "" {
		return nil, apperr.Invalidf("%s.city is required", paramPrefix).WithParam(paramPrefix + ".city")
	}
	state, err := cleanUpperShortText(in.State, paramPrefix+".state", 64)
	if err != nil {
		return nil, err
	}
	postal, err := cleanUpperShortText(in.PostalCode, paramPrefix+".postal_code", 24)
	if err != nil {
		return nil, err
	}
	recipient, err := cleanShortText(in.RecipientName, paramPrefix+".recipient_name", 160)
	if err != nil {
		return nil, err
	}
	phone, err := cleanShortText(in.Phone, paramPrefix+".phone", 32)
	if err != nil {
		return nil, err
	}
	return &billing.ShippingAddress{
		RecipientName: recipient,
		Line1:         line1,
		Line2:         line2,
		City:          city,
		State:         state,
		PostalCode:    postal,
		Country:       country,
		Phone:         phone,
	}, nil
}

// ValidateWebhookConfig validates and canonicalizes a ShippingWebhookConfig.
func ValidateWebhookConfig(in *billing.ShippingWebhookConfig, paramPrefix string) (*billing.ShippingWebhookConfig, error) {
	if in == nil {
		return nil, nil
	}
	if paramPrefix == "" {
		paramPrefix = "shipping.webhook"
	}
	normalizedURL, err := validateShippingWebhookURL(in.URL)
	if err != nil {
		return nil, apperr.Invalidf("%s.url: %s", paramPrefix, err.Error()).WithParam(paramPrefix + ".url")
	}
	secret := strings.TrimSpace(in.SigningSecret)
	if err := validateStandardWebhookSecret(secret); err != nil {
		return nil, apperr.Invalidf("%s.signing_secret: %s", paramPrefix, err.Error()).WithParam(paramPrefix + ".signing_secret")
	}
	timeoutSec := in.TimeoutSeconds
	if timeoutSec == 0 {
		timeoutSec = DefaultWebhookTimeoutSeconds
	}
	if timeoutSec < MinWebhookTimeoutSeconds || timeoutSec > MaxWebhookTimeoutSeconds {
		return nil, apperr.Invalidf("%s.timeout_seconds must be between %d and %d", paramPrefix, MinWebhookTimeoutSeconds, MaxWebhookTimeoutSeconds).WithParam(paramPrefix + ".timeout_seconds")
	}
	return &billing.ShippingWebhookConfig{
		URL:            normalizedURL,
		SigningSecret:  secret,
		TimeoutSeconds: timeoutSec,
	}, nil
}

func validateShippingWebhookURL(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", fmt.Errorf("is required")
	}
	if len(trimmed) > 2048 {
		return "", fmt.Errorf("exceeds maximum length of 2048 bytes")
	}
	u, err := url.Parse(trimmed)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "", fmt.Errorf("must be a valid http(s) URL")
	}
	if u.User != nil {
		return "", fmt.Errorf("must not contain embedded credentials")
	}
	if u.Fragment != "" {
		return "", fmt.Errorf("must not contain a fragment")
	}
	scheme := strings.ToLower(u.Scheme)
	host := strings.ToLower(u.Hostname())
	isLoopback := host == "localhost"
	if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
		isLoopback = true
	}
	switch scheme {
	case "https":
	case "http":
		if !isLoopback {
			return "", fmt.Errorf("must use https (http is allowed only on loopback hosts)")
		}
	default:
		return "", fmt.Errorf("must use https (http is allowed only on loopback hosts)")
	}
	if err := config.EndpointPolicy.ValidateURL(trimmed); err != nil {
		return "", err
	}
	return trimmed, nil
}

func validateStandardWebhookSecret(secret string) error {
	body, ok := strings.CutPrefix(secret, webhookSecretPrefix)
	if !ok || body == "" {
		return fmt.Errorf("must start with %s followed by base64 of %d-%d bytes", webhookSecretPrefix, minWebhookSecretBytes, maxWebhookSecretBytes)
	}
	decoded, err := base64.StdEncoding.DecodeString(body)
	if err != nil || len(decoded) < minWebhookSecretBytes || len(decoded) > maxWebhookSecretBytes {
		return fmt.Errorf("must be %s followed by base64 of %d-%d bytes", webhookSecretPrefix, minWebhookSecretBytes, maxWebhookSecretBytes)
	}
	return nil
}

// NormalizedShippingRateInput holds validated fields for CreateShippingRate.
type NormalizedShippingRateInput struct {
	Code                string
	DisplayName         string
	Description         *string
	ShippingProfile     *string
	Currency            string
	Country             string
	State               *string
	PostalCodePrefix    *string
	BaseAmount          int64
	PerExtraUnitAmount  int64
	FreeThresholdAmount *int64
	HandlingDaysMin     *int
	HandlingDaysMax     *int
	TransitDaysMin      *int
	TransitDaysMax      *int
	Active              bool
}

// ValidateCreateShippingRate validates and normalizes CreateShippingRateParams.
func ValidateCreateShippingRate(in billing.CreateShippingRateParams) (NormalizedShippingRateInput, error) {
	code, err := cleanShortText(in.Code, "code", 64)
	if err != nil {
		return NormalizedShippingRateInput{}, err
	}
	if code == "" {
		return NormalizedShippingRateInput{}, apperr.Invalidf("code is required").WithParam("code")
	}
	name, err := cleanShortText(in.DisplayName, "display_name", 120)
	if err != nil {
		return NormalizedShippingRateInput{}, err
	}
	if name == "" {
		return NormalizedShippingRateInput{}, apperr.Invalidf("display_name is required").WithParam("display_name")
	}
	var description *string
	if in.Description != nil {
		d, err := cleanShortText(*in.Description, "description", 240)
		if err != nil {
			return NormalizedShippingRateInput{}, err
		}
		if d != "" {
			description = &d
		}
	}
	profile, err := NormalizeShippingProfile(in.ShippingProfile, "shipping_profile")
	if err != nil {
		return NormalizedShippingRateInput{}, err
	}
	cur := moneyutil.NormalizeCurrency(string(in.Currency))
	if currency.IsUnitCode(cur) {
		return NormalizedShippingRateInput{}, apperr.New(http.StatusBadRequest, billing.CodeMerchantUnitUnsupported, "shipping rates require a registered ISO currency, not a merchant unit").WithParam("currency")
	}
	if !currencyPattern.MatchString(cur) {
		return NormalizedShippingRateInput{}, apperr.Invalidf("currency must be a 3-letter ISO currency code").WithParam("currency")
	}
	if err := moneyutil.ValidateCurrency(cur); err != nil {
		return NormalizedShippingRateInput{}, apperr.New(http.StatusBadRequest, billing.CodeCurrencyUnsupported, err.Error()).WithParam("currency")
	}

	country := strings.ToUpper(strings.TrimSpace(in.Country))
	if country != "*" && !countryCodePattern.MatchString(country) {
		return NormalizedShippingRateInput{}, apperr.Invalidf("country must be '*' or a 2-letter ISO 3166-1 alpha-2 code").WithParam("country")
	}
	var state *string
	if in.State != nil {
		st, err := cleanUpperShortText(*in.State, "state", 64)
		if err != nil {
			return NormalizedShippingRateInput{}, err
		}
		if st != "" {
			if country == "*" {
				return NormalizedShippingRateInput{}, apperr.Invalidf("state cannot be set when country is '*'").WithParam("state")
			}
			state = &st
		}
	}
	var postalPrefix *string
	if in.PostalCodePrefix != nil {
		pp, err := cleanUpperShortText(*in.PostalCodePrefix, "postal_code_prefix", 24)
		if err != nil {
			return NormalizedShippingRateInput{}, err
		}
		if pp != "" {
			if country == "*" {
				return NormalizedShippingRateInput{}, apperr.Invalidf("postal_code_prefix cannot be set when country is '*'").WithParam("postal_code_prefix")
			}
			postalPrefix = &pp
		}
	}

	if strings.TrimSpace(string(in.BaseAmount)) == "" {
		return NormalizedShippingRateInput{}, apperr.Invalidf("base_amount is required").WithParam("base_amount")
	}
	baseAmount, err := parseShippingAmount(cur, in.BaseAmount, "base_amount")
	if err != nil {
		return NormalizedShippingRateInput{}, err
	}
	var perExtra int64
	if strings.TrimSpace(string(in.PerExtraUnitAmount)) != "" {
		perExtra, err = parseShippingAmount(cur, in.PerExtraUnitAmount, "per_extra_unit_amount")
		if err != nil {
			return NormalizedShippingRateInput{}, err
		}
	}
	var freeThreshold *int64
	if in.FreeThresholdAmount != nil && strings.TrimSpace(string(*in.FreeThresholdAmount)) != "" {
		v, err := parseShippingAmount(cur, *in.FreeThresholdAmount, "free_threshold_amount")
		if err != nil {
			return NormalizedShippingRateInput{}, err
		}
		freeThreshold = &v
	}

	if err := ValidateDayRange(in.HandlingDaysMin, in.HandlingDaysMax, "handling_days_min", "handling_days_max"); err != nil {
		return NormalizedShippingRateInput{}, err
	}
	if err := ValidateDayRange(in.TransitDaysMin, in.TransitDaysMax, "transit_days_min", "transit_days_max"); err != nil {
		return NormalizedShippingRateInput{}, err
	}

	active := true
	if in.Active != nil {
		active = *in.Active
	}
	return NormalizedShippingRateInput{
		Code:                code,
		DisplayName:         name,
		Description:         description,
		ShippingProfile:     profile,
		Currency:            cur,
		Country:             country,
		State:               state,
		PostalCodePrefix:    postalPrefix,
		BaseAmount:          baseAmount,
		PerExtraUnitAmount:  perExtra,
		FreeThresholdAmount: freeThreshold,
		HandlingDaysMin:     cloneIntPtr(in.HandlingDaysMin),
		HandlingDaysMax:     cloneIntPtr(in.HandlingDaysMax),
		TransitDaysMin:      cloneIntPtr(in.TransitDaysMin),
		TransitDaysMax:      cloneIntPtr(in.TransitDaysMax),
		Active:              active,
	}, nil
}

// ValidateDayRange validates optional non-negative day bounds (0..MaxDeliveryDays)
// and verifies min <= max when both are set.
func ValidateDayRange(minPtr, maxPtr *int, minParam, maxParam string) error {
	if minPtr != nil && (*minPtr < 0 || *minPtr > MaxDeliveryDays) {
		return apperr.Invalidf("%s must be between 0 and %d", minParam, MaxDeliveryDays).WithParam(minParam)
	}
	if maxPtr != nil && (*maxPtr < 0 || *maxPtr > MaxDeliveryDays) {
		return apperr.Invalidf("%s must be between 0 and %d", maxParam, MaxDeliveryDays).WithParam(maxParam)
	}
	if minPtr != nil && maxPtr != nil && *minPtr > *maxPtr {
		return apperr.Invalidf("%s must be less than or equal to %s", minParam, maxParam).WithParam(minParam)
	}
	return nil
}

// NormalizedShippingRateUpdate holds validated fields for UpdateShippingRate.
type NormalizedShippingRateUpdate struct {
	DisplayName    *string
	Description    *string
	SetDescription bool
	Active         *bool
}

// ValidateUpdateShippingRate validates UpdateShippingRateParams (only
// display_name, description, and active are mutable).
func ValidateUpdateShippingRate(in billing.UpdateShippingRateParams) (NormalizedShippingRateUpdate, error) {
	if in.DisplayName == nil && !in.Description.Set && in.Active == nil {
		return NormalizedShippingRateUpdate{}, apperr.Invalidf("at least one of display_name, description, or active must be provided")
	}
	var out NormalizedShippingRateUpdate
	if in.DisplayName != nil {
		name, err := cleanShortText(*in.DisplayName, "display_name", 120)
		if err != nil {
			return NormalizedShippingRateUpdate{}, err
		}
		if name == "" {
			return NormalizedShippingRateUpdate{}, apperr.Invalidf("display_name must not be blank").WithParam("display_name")
		}
		out.DisplayName = &name
	}
	if in.Description.Set {
		out.SetDescription = true
		if !in.Description.Null {
			d, err := cleanShortText(in.Description.Value, "description", 240)
			if err != nil {
				return NormalizedShippingRateUpdate{}, err
			}
			if d != "" {
				out.Description = &d
			}
		}
	}
	out.Active = in.Active
	return out, nil
}

func parseShippingAmount(cur string, d catalog.Decimal, param string) (int64, error) {
	v, err := moneyutil.ParseMoney(cur, d)
	if err != nil || v < 0 {
		return 0, apperr.Invalidf("%s must be a non-negative amount in %s", param, cur).WithParam(param)
	}
	if curInfo, ok := moneyutil.LookupCurrency(cur); ok && curInfo.Kind == "fiat" {
		if _, err := moneyutil.NativeToRailMinorExact(cur, v); err != nil {
			return 0, apperr.Invalidf("%s must be an exact minor unit of %s", param, cur).WithParam(param)
		}
	}
	return v, nil
}

func cleanUpperShortText(raw, param string, maxBytes int) (string, error) {
	v, err := cleanShortText(raw, param, maxBytes)
	if err != nil {
		return "", err
	}
	up := strings.ToUpper(v)
	if len(up) > maxBytes {
		return "", apperr.Invalidf("%s must be at most %d bytes", param, maxBytes).WithParam(param)
	}
	return up, nil
}

func cleanShortText(raw, param string, maxBytes int) (string, error) {
	if !utf8.ValidString(raw) || strings.ContainsRune(raw, 0) {
		return "", apperr.Invalidf("%s must be valid UTF-8 without NUL bytes", param).WithParam(param)
	}
	trimmed := strings.TrimSpace(raw)
	if len(trimmed) > maxBytes {
		return "", apperr.Invalidf("%s must be at most %d bytes", param, maxBytes).WithParam(param)
	}
	if trimmed != "" && cardguard.ContainsPAN(trimmed) {
		return "", apperr.New(http.StatusBadRequest, billing.CodeInvalidParam, fmt.Sprintf("%s must not contain a card number", param)).WithParam(param)
	}
	return trimmed, nil
}
