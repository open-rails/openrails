package tax

import (
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/cardguard"
	"github.com/open-rails/openrails/internal/shared/apperr"
)

var countryCodePattern = regexp.MustCompile(`^[A-Z]{2}$`)

// NormalizeAddress validates and canonicalizes a TaxAddress.
func NormalizeAddress(in *billing.TaxAddress, paramPrefix string) (*billing.TaxAddress, error) {
	if in == nil {
		return nil, nil
	}
	if paramPrefix == "" {
		paramPrefix = "tax_address"
	}
	country := strings.ToUpper(strings.TrimSpace(in.Country))
	if !countryCodePattern.MatchString(country) {
		return nil, apperr.Invalidf("%s.country must be a 2-letter ISO 3166-1 alpha-2 code", paramPrefix).WithParam(paramPrefix + ".country")
	}
	state, err := cleanUpperShortText(in.State, paramPrefix+".state", 32)
	if err != nil {
		return nil, err
	}
	postal, err := cleanUpperShortText(in.PostalCode, paramPrefix+".postal_code", 32)
	if err != nil {
		return nil, err
	}
	city, err := cleanShortText(in.City, paramPrefix+".city", 128)
	if err != nil {
		return nil, err
	}
	line1, err := cleanShortText(in.Line1, paramPrefix+".line1", 256)
	if err != nil {
		return nil, err
	}
	line2, err := cleanShortText(in.Line2, paramPrefix+".line2", 256)
	if err != nil {
		return nil, err
	}
	return &billing.TaxAddress{
		Country:    country,
		State:      state,
		PostalCode: postal,
		City:       city,
		Line1:      line1,
		Line2:      line2,
	}, nil
}

// NormalizeTaxID validates and canonicalizes a customer TaxID.
func NormalizeTaxID(in *billing.TaxID, paramPrefix string) (*billing.TaxID, error) {
	if in == nil {
		return nil, nil
	}
	if paramPrefix == "" {
		paramPrefix = "tax_id"
	}
	kind, err := cleanShortText(in.Type, paramPrefix+".type", 64)
	if err != nil {
		return nil, err
	}
	if kind == "" {
		return nil, apperr.Invalidf("%s.type is required", paramPrefix).WithParam(paramPrefix + ".type")
	}
	val, err := cleanShortText(in.Value, paramPrefix+".value", 128)
	if err != nil {
		return nil, err
	}
	if val == "" {
		return nil, apperr.Invalidf("%s.value is required", paramPrefix).WithParam(paramPrefix + ".value")
	}
	return &billing.TaxID{Type: kind, Value: val}, nil
}

// NormalizeTaxCode validates a product or default tax code (1..64 bytes, trimmed, no PAN).
func NormalizeTaxCode(in *string, param string) (*string, error) {
	if in == nil {
		return nil, nil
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

// NormalizeTaxExempt validates a customer's tax_exempt posture.
func NormalizeTaxExempt(in billing.TaxExempt) (billing.TaxExempt, error) {
	v := billing.TaxExempt(strings.ToLower(strings.TrimSpace(string(in))))
	if v == "" {
		return billing.TaxExemptNone, nil
	}
	if !v.Valid() {
		return "", apperr.Invalidf("tax_exempt must be none, exempt, or reverse").WithParam("tax_exempt")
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
