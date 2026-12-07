// Package shipengine implements a standalone billing.ShippingCalculator adapter
// for ShipEngine's REST v1 rate estimation API (POST /v1/rates/estimate) over
// OpenRails' hardened shiphttp client.
//
// Verified ShipEngine REST v1 endpoint (https://www.shipengine.com/docs/rates/estimate/):
//   - Default Base URL: https://api.shipengine.com
//   - Authentication:   API-Key: <api_key> (sandbox keys carry the TEST_ prefix)
//   - Estimate Rates:   POST /v1/rates/estimate
//     Accepts carrier_ids, origin/destination locality fields, package weight
//     in grams, optional dimensions in centimeters, and optional confirmation
//     ("signature"), and returns an array of carrier rate objects with
//     shipping_amount, insurance_amount, confirmation_amount, other_amount,
//     delivery_days, estimated_delivery_date, guaranteed_service, and
//     validation_status.
package shipengine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/big"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/integrations/shipping/shiphttp"
	"github.com/open-rails/openrails/internal/shared/httpx"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

const (
	// DefaultBaseURL is ShipEngine's REST v1 API host (used for both live and
	// sandbox; sandbox mode is selected by a TEST_-prefixed API key).
	DefaultBaseURL = "https://api.shipengine.com"

	// ProviderName identifies this adapter in shiphttp diagnostics.
	ProviderName = "shipengine"

	// SandboxKeyPrefix is the required prefix for ShipEngine sandbox API keys.
	SandboxKeyPrefix = "TEST_"

	// DefaultWeightGrams is the safe positive fallback package weight (100 g)
	// used when no shippable line declares a positive ShippingSpec.WeightGrams.
	DefaultWeightGrams = 100

	// MaxCarrierIDs caps the number of carrier_ids sent on a single estimate call.
	MaxCarrierIDs = 50

	// MaxCarrierIDBytes caps the byte length of one ShipEngine carrier_id.
	MaxCarrierIDBytes = 64

	// MaxDeliveryDays matches internal/modules/shipping's delivery-day bound.
	MaxDeliveryDays = 365

	maxOptionIDBytes    = 128
	maxCodeBytes        = 64
	maxDisplayNameBytes = 120
	maxCarrierBytes     = 64
	maxServiceBytes     = 120
	maxProviderRefBytes = 256
)

// ValidateAPIKey enforces ShipEngine's environment-to-key alignment without
// ever echoing the secret key in error messages.
func ValidateAPIKey(environment, apiKey string) error {
	if containsControlChar(apiKey) {
		return errors.New("shipengine: api_key contains invalid characters")
	}
	key := strings.TrimSpace(apiKey)
	if key == "" {
		return errors.New("shipengine: api_key is required")
	}
	if strings.ContainsAny(key, " \t\r\n") {
		return errors.New("shipengine: api_key contains invalid characters")
	}
	env := strings.ToLower(strings.TrimSpace(environment))
	switch env {
	case "", "live":
		if strings.HasPrefix(strings.ToUpper(key), SandboxKeyPrefix) {
			return errors.New("shipengine: live environment must not use a sandbox TEST_ api_key")
		}
		return nil
	case "sandbox":
		if !strings.HasPrefix(key, SandboxKeyPrefix) || len(key) <= len(SandboxKeyPrefix) {
			return errors.New("shipengine: sandbox environment requires an api_key with TEST_ prefix")
		}
		return nil
	default:
		return fmt.Errorf("shipengine: unsupported environment %q (must be live or sandbox)", environment)
	}
}

// ParseCarrierIDs parses and validates a comma-separated list of ShipEngine
// carrier IDs (such as "se-123456,se-789012").
func ParseCarrierIDs(raw string) ([]string, error) {
	if containsControlChar(raw) {
		return nil, errors.New("carrier_ids must not contain control characters")
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, errors.New("carrier_ids must contain at least one carrier ID")
	}
	parts := strings.Split(trimmed, ",")
	return NormalizeCarrierIDs(parts)
}

// NormalizeCarrierIDs trims, validates, and deduplicates a slice of ShipEngine
// carrier IDs while preserving order.
func NormalizeCarrierIDs(ids []string) ([]string, error) {
	if len(ids) == 0 {
		return nil, errors.New("carrier_ids must contain at least one carrier ID")
	}
	seen := make(map[string]struct{}, len(ids))
	out := make([]string, 0, len(ids))
	for _, raw := range ids {
		if containsControlChar(raw) {
			return nil, errors.New("carrier_ids must not contain control characters")
		}
		id := strings.TrimSpace(raw)
		if id == "" {
			return nil, errors.New("carrier_ids must not contain empty entries")
		}
		if len(id) > MaxCarrierIDBytes {
			return nil, fmt.Errorf("carrier_ids entries must be at most %d bytes", MaxCarrierIDBytes)
		}
		if strings.ContainsAny(id, " \t\r\n") {
			return nil, errors.New("carrier_ids entries must not contain whitespace")
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	if len(out) == 0 {
		return nil, errors.New("carrier_ids must contain at least one carrier ID")
	}
	if len(out) > MaxCarrierIDs {
		return nil, fmt.Errorf("carrier_ids may contain at most %d entries", MaxCarrierIDs)
	}
	return out, nil
}

// Config configures a standalone ShipEngine billing.ShippingCalculator client.
type Config struct {
	// Environment selects "live" (default when empty) or "sandbox".
	Environment string
	// BaseURL optionally overrides DefaultBaseURL (for loopback fakes in tests
	// or custom HTTPS endpoints).
	BaseURL string
	// APIKey is the ShipEngine API key sent via the API-Key request header.
	APIKey string
	// CarrierIDs lists the ShipEngine carrier IDs queried on rate estimates.
	CarrierIDs []string
	// Timeout caps outbound requests; defaults to shiphttp.DefaultTimeout.
	Timeout time.Duration
	// MaxRetries controls bounded retries on 429/5xx/transport failures.
	MaxRetries int
	// RetryBaseDelay overrides shiphttp.DefaultRetryBaseDelay when > 0 (tests).
	RetryBaseDelay time.Duration
	// Policy enforces outbound SSRF safety; zero value is strict public-unicast.
	Policy httpx.Policy
	// Transport optionally overrides the underlying http.RoundTripper.
	Transport http.RoundTripper
	// AllowInsecureLoopback permits http:// loopback BaseURL in tests/local dev.
	AllowInsecureLoopback bool
	// UserAgent overrides the default User-Agent header.
	UserAgent string
}

// Client implements billing.ShippingCalculator against ShipEngine REST v1 over
// a hardened shiphttp.Client. Client is safe for concurrent use.
type Client struct {
	httpClient  *shiphttp.Client
	apiKey      string
	environment string
	carrierIDs  []string
}

var _ billing.ShippingCalculator = (*Client)(nil)

// NewClient constructs a hardened ShipEngine ShippingCalculator client.
func NewClient(cfg Config) (*Client, error) {
	if err := ValidateAPIKey(cfg.Environment, cfg.APIKey); err != nil {
		return nil, err
	}
	carrierIDs, err := NormalizeCarrierIDs(cfg.CarrierIDs)
	if err != nil {
		return nil, fmt.Errorf("shipengine: %w", err)
	}
	baseURL := strings.TrimSpace(cfg.BaseURL)
	if baseURL == "" {
		baseURL = DefaultBaseURL
	}
	ua := strings.TrimSpace(cfg.UserAgent)
	if ua == "" {
		ua = "openrails-shipengine/1"
	}
	httpClient, err := shiphttp.NewClient(shiphttp.Config{
		Provider:              ProviderName,
		BaseURL:               baseURL,
		Timeout:               cfg.Timeout,
		MaxRetries:            cfg.MaxRetries,
		RetryBaseDelay:        cfg.RetryBaseDelay,
		Policy:                cfg.Policy,
		Transport:             cfg.Transport,
		AllowInsecureLoopback: cfg.AllowInsecureLoopback,
		UserAgent:             ua,
	})
	if err != nil {
		return nil, err
	}
	env := strings.ToLower(strings.TrimSpace(cfg.Environment))
	if env == "" {
		env = "live"
	}
	return &Client{
		httpClient:  httpClient,
		apiKey:      strings.TrimSpace(cfg.APIKey),
		environment: env,
		carrierIDs:  carrierIDs,
	}, nil
}

func (c *Client) authHeaders() map[string]string {
	return map[string]string{
		"API-Key": c.apiKey,
	}
}

// doJSON wraps shiphttp.Client.DoJSON, scrubs any exact occurrence of c.apiKey
// from returned *shiphttp.Error fields, and fills canonical fallback codes for
// auth/429/5xx statuses when the upstream error body omits one.
func (c *Client) doJSON(ctx context.Context, req shiphttp.Request, out any) error {
	req.Headers = c.authHeaders()
	err := c.httpClient.DoJSON(ctx, req, out)
	if err == nil {
		return nil
	}
	var se *shiphttp.Error
	if errors.As(err, &se) {
		if c.apiKey != "" {
			if strings.Contains(se.Code, c.apiKey) {
				se.Code = ""
			}
			if strings.Contains(se.Message, c.apiKey) {
				se.Message = ""
			}
		}
		if se.Code == "" && se.StatusCode > 0 {
			switch {
			case se.StatusCode == http.StatusUnauthorized:
				se.Code = "unauthorized"
			case se.StatusCode == http.StatusForbidden:
				se.Code = "forbidden"
			case se.StatusCode == http.StatusTooManyRequests:
				se.Code = "rate_limited"
			case se.StatusCode >= 500:
				se.Code = "upstream_error"
			}
		}
	}
	return err
}

// Quote estimates carrier shipping rates and delivery windows via ShipEngine's
// POST /v1/rates/estimate endpoint.
func (c *Client) Quote(ctx context.Context, req billing.ShippingQuoteRequest) (billing.ShippingQuoteResult, error) {
	if c == nil || c.httpClient == nil {
		return billing.ShippingQuoteResult{}, &shiphttp.Error{
			Provider:  ProviderName,
			Operation: "quote",
			Message:   "client not initialized",
			Retryable: false,
		}
	}
	reqCurrency := moneyutil.NormalizeCurrency(string(req.Currency))
	curInfo, ok := moneyutil.LookupCurrency(reqCurrency)
	if !ok {
		return billing.ShippingQuoteResult{}, &shiphttp.Error{
			Provider:  ProviderName,
			Operation: "quote",
			Code:      "invalid_currency",
			Message:   fmt.Sprintf("unsupported currency %q", req.Currency),
			Retryable: false,
		}
	}
	if req.Origin == nil || strings.TrimSpace(req.Origin.Country) == "" || strings.TrimSpace(req.Origin.PostalCode) == "" {
		return billing.ShippingQuoteResult{}, &shiphttp.Error{
			Provider:  ProviderName,
			Operation: "quote",
			Code:      "missing_origin_address",
			Message:   "origin address with country and postal_code is required",
			Retryable: false,
		}
	}
	fromCountry := strings.ToUpper(strings.TrimSpace(req.Origin.Country))
	if len(fromCountry) != 2 {
		return billing.ShippingQuoteResult{}, &shiphttp.Error{
			Provider:  ProviderName,
			Operation: "quote",
			Code:      "invalid_origin_address",
			Message:   "origin country must be a 2-letter ISO 3166-1 alpha-2 code",
			Retryable: false,
		}
	}
	toCountry := strings.ToUpper(strings.TrimSpace(req.Destination.Country))
	if len(toCountry) != 2 {
		return billing.ShippingQuoteResult{}, &shiphttp.Error{
			Provider:  ProviderName,
			Operation: "quote",
			Code:      "invalid_destination_address",
			Message:   "destination country must be a 2-letter ISO 3166-1 alpha-2 code",
			Retryable: false,
		}
	}

	parcel, err := aggregateParcel(req.Lines)
	if err != nil {
		return billing.ShippingQuoteResult{}, &shiphttp.Error{
			Provider:  ProviderName,
			Operation: "quote",
			Code:      "invalid_package",
			Message:   err.Error(),
			Retryable: false,
		}
	}

	payload := estimateRatesRequest{
		CarrierIDs:        c.carrierIDs,
		FromCountryCode:   fromCountry,
		FromPostalCode:    strings.TrimSpace(req.Origin.PostalCode),
		FromCityLocality:  strings.TrimSpace(req.Origin.City),
		FromStateProvince: strings.TrimSpace(req.Origin.State),
		ToCountryCode:     toCountry,
		ToPostalCode:      strings.TrimSpace(req.Destination.PostalCode),
		ToCityLocality:    strings.TrimSpace(req.Destination.City),
		ToStateProvince:   strings.TrimSpace(req.Destination.State),
		Weight: estimateWeight{
			Value: float64(parcel.weightGrams),
			Unit:  "gram",
		},
	}
	if parcel.hasDimensions {
		payload.Dimensions = &estimateDimensions{
			Unit:   "centimeter",
			Length: float64(parcel.lengthMM) / 10.0,
			Width:  float64(parcel.widthMM) / 10.0,
			Height: float64(parcel.heightMM) / 10.0,
		}
	}
	if parcel.requiresSignature {
		payload.Confirmation = "signature"
	}

	var rawRates []shipEngineRate
	if err := c.doJSON(ctx, shiphttp.Request{
		Operation: "quote",
		Method:    http.MethodPost,
		Path:      "/v1/rates/estimate",
		Body:      payload,
	}, &rawRates); err != nil {
		return billing.ShippingQuoteResult{}, err
	}

	options, err := mapRates(rawRates, reqCurrency, curInfo)
	if err != nil {
		return billing.ShippingQuoteResult{}, err
	}
	return billing.ShippingQuoteResult{
		Options: options,
	}, nil
}

type aggregatedParcel struct {
	weightGrams       int64
	lengthMM          int64
	widthMM           int64
	heightMM          int64
	hasDimensions     bool
	requiresSignature bool
}

func aggregateParcel(lines []billing.ShippingQuoteLine) (aggregatedParcel, error) {
	var out aggregatedParcel
	for _, line := range lines {
		if line.ShippingSpec == nil {
			continue
		}
		spec := line.ShippingSpec
		qty := int64(line.Quantity)
		if qty <= 0 {
			qty = 1
		}
		if spec.WeightGrams != nil && *spec.WeightGrams > 0 {
			w := int64(*spec.WeightGrams)
			if w > (math.MaxInt64-out.weightGrams)/qty {
				return aggregatedParcel{}, errors.New("package weight overflows int64")
			}
			out.weightGrams += w * qty
		}
		if spec.LengthMM != nil && *spec.LengthMM > 0 &&
			spec.WidthMM != nil && *spec.WidthMM > 0 &&
			spec.HeightMM != nil && *spec.HeightMM > 0 {
			out.hasDimensions = true
			l := int64(*spec.LengthMM)
			w := int64(*spec.WidthMM)
			h := int64(*spec.HeightMM)
			if l > out.lengthMM {
				out.lengthMM = l
			}
			if w > out.widthMM {
				out.widthMM = w
			}
			if h > (math.MaxInt64-out.heightMM)/qty {
				return aggregatedParcel{}, errors.New("package dimensions overflow int64")
			}
			out.heightMM += h * qty
		}
		if spec.RequiresSignature {
			out.requiresSignature = true
		}
	}
	if out.weightGrams <= 0 {
		out.weightGrams = DefaultWeightGrams
	}
	return out, nil
}

type estimateRatesRequest struct {
	CarrierIDs        []string            `json:"carrier_ids"`
	FromCountryCode   string              `json:"from_country_code"`
	FromPostalCode    string              `json:"from_postal_code"`
	FromCityLocality  string              `json:"from_city_locality,omitempty"`
	FromStateProvince string              `json:"from_state_province,omitempty"`
	ToCountryCode     string              `json:"to_country_code"`
	ToPostalCode      string              `json:"to_postal_code,omitempty"`
	ToCityLocality    string              `json:"to_city_locality,omitempty"`
	ToStateProvince   string              `json:"to_state_province,omitempty"`
	Weight            estimateWeight      `json:"weight"`
	Dimensions        *estimateDimensions `json:"dimensions,omitempty"`
	Confirmation      string              `json:"confirmation,omitempty"`
}

type estimateWeight struct {
	Value float64 `json:"value"`
	Unit  string  `json:"unit"`
}

type estimateDimensions struct {
	Unit   string  `json:"unit"`
	Length float64 `json:"length"`
	Width  float64 `json:"width"`
	Height float64 `json:"height"`
}

// rawAmount decodes a JSON number, JSON string, or null without floating-point
// precision loss.
type rawAmount string

func (a *rawAmount) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		*a = ""
		return nil
	}
	if trimmed[0] == '"' {
		var s string
		if err := json.Unmarshal(trimmed, &s); err != nil {
			return err
		}
		*a = rawAmount(strings.TrimSpace(s))
		return nil
	}
	var num json.Number
	if err := json.Unmarshal(trimmed, &num); err != nil {
		return err
	}
	*a = rawAmount(strings.TrimSpace(num.String()))
	return nil
}

type shipEngineAmount struct {
	Currency string    `json:"currency"`
	Amount   rawAmount `json:"amount"`
}

type shipEngineRate struct {
	RateID                string            `json:"rate_id"`
	RateType              string            `json:"rate_type"`
	CarrierID             string            `json:"carrier_id"`
	CarrierCode           string            `json:"carrier_code"`
	CarrierFriendlyName   string            `json:"carrier_friendly_name"`
	ServiceType           string            `json:"service_type"`
	ServiceCode           string            `json:"service_code"`
	ShippingAmount        *shipEngineAmount `json:"shipping_amount"`
	InsuranceAmount       *shipEngineAmount `json:"insurance_amount"`
	ConfirmationAmount    *shipEngineAmount `json:"confirmation_amount"`
	OtherAmount           *shipEngineAmount `json:"other_amount"`
	DeliveryDays          *int              `json:"delivery_days"`
	EstimatedDeliveryDate string            `json:"estimated_delivery_date"`
	GuaranteedService     bool              `json:"guaranteed_service"`
	ValidationStatus      string            `json:"validation_status"`
}

type sortableOption struct {
	totalMinor     int64
	hasTransitDays bool
	transitDays    int
	carrierLower   string
	option         billing.ShippingQuotedOption
}

func mapRates(rawRates []shipEngineRate, reqCurrency string, curInfo moneyutil.Currency) ([]billing.ShippingQuotedOption, error) {
	if len(rawRates) == 0 {
		return []billing.ShippingQuotedOption{}, nil
	}
	sortable := make([]sortableOption, 0, len(rawRates))
	for _, r := range rawRates {
		status := strings.ToLower(strings.TrimSpace(r.ValidationStatus))
		if status == "error" || status == "invalid" {
			continue
		}
		if r.ShippingAmount == nil {
			continue
		}
		shipCur := strings.ToUpper(strings.TrimSpace(r.ShippingAmount.Currency))
		if shipCur == "" || shipCur != reqCurrency {
			continue
		}
		totalMinor, matchedCurrency, err := sumRateMinor(r, reqCurrency, curInfo)
		if err != nil {
			return nil, &shiphttp.Error{
				Provider:  ProviderName,
				Operation: "quote",
				Code:      "invalid_response",
				Message:   err.Error(),
				Retryable: false,
			}
		}
		if !matchedCurrency {
			continue
		}
		native, err := moneyutil.RailMinorToNative(reqCurrency, moneyutil.Cents(totalMinor))
		if err != nil {
			return nil, &shiphttp.Error{
				Provider:  ProviderName,
				Operation: "quote",
				Code:      "invalid_response",
				Message:   "rate amount overflows native currency scale",
				Retryable: false,
			}
		}
		amountDec, err := moneyutil.FormatMoney(native, reqCurrency)
		if err != nil {
			return nil, &shiphttp.Error{
				Provider:  ProviderName,
				Operation: "quote",
				Code:      "invalid_response",
				Message:   "failed to format rate amount",
				Retryable: false,
			}
		}

		rateID := cleanText(r.RateID, maxOptionIDBytes)
		carrierCode := cleanText(r.CarrierCode, maxCarrierBytes)
		carrier := cleanText(r.CarrierFriendlyName, maxCarrierBytes)
		if carrier == "" {
			carrier = carrierCode
		}
		serviceCode := cleanText(r.ServiceCode, maxCodeBytes)
		service := cleanText(r.ServiceType, maxServiceBytes)
		if service == "" {
			service = serviceCode
		}

		code := serviceCode
		if code == "" {
			code = cleanText(r.ServiceType, maxCodeBytes)
		}
		if code == "" {
			code = cleanText(carrierCode, maxCodeBytes)
		}
		if code == "" {
			code = cleanText(rateID, maxCodeBytes)
		}
		if code == "" {
			continue
		}

		displayName := buildDisplayName(carrier, service, code)
		optionID := buildOptionID(rateID, carrierCode, cleanText(r.CarrierID, maxCarrierBytes), code)
		providerRef := buildProviderRef(cleanText(r.RateID, maxProviderRefBytes), cleanText(r.CarrierID, maxCarrierBytes), carrierCode, code)

		est, hasDays, days := buildDeliveryEstimate(r.DeliveryDays, r.EstimatedDeliveryDate, r.GuaranteedService)

		sortable = append(sortable, sortableOption{
			totalMinor:     totalMinor,
			hasTransitDays: hasDays,
			transitDays:    days,
			carrierLower:   strings.ToLower(carrier),
			option: billing.ShippingQuotedOption{
				OptionID:         optionID,
				Code:             code,
				DisplayName:      displayName,
				Carrier:          carrier,
				Service:          service,
				Amount:           amountDec,
				DeliveryEstimate: est,
				ProviderRef:      providerRef,
			},
		})
	}

	slices.SortFunc(sortable, compareSortableOptions)

	seenIDs := make(map[string]int, len(sortable))
	options := make([]billing.ShippingQuotedOption, 0, len(sortable))
	for _, item := range sortable {
		opt := item.option
		opt.OptionID = deduplicateOptionID(opt.OptionID, seenIDs)
		options = append(options, opt)
	}
	return options, nil
}

func sumRateMinor(r shipEngineRate, reqCurrency string, curInfo moneyutil.Currency) (int64, bool, error) {
	components := []*shipEngineAmount{
		r.ShippingAmount,
		r.InsuranceAmount,
		r.ConfirmationAmount,
		r.OtherAmount,
	}
	var total int64
	for i, comp := range components {
		if comp == nil {
			continue
		}
		compCur := strings.ToUpper(strings.TrimSpace(comp.Currency))
		if compCur != "" && compCur != reqCurrency {
			return 0, false, nil
		}
		raw := strings.TrimSpace(string(comp.Amount))
		if raw == "" {
			if i == 0 {
				return 0, false, errors.New("shipping_amount is empty")
			}
			continue
		}
		minor, err := parseAmountMinor(reqCurrency, curInfo, raw)
		if err != nil {
			return 0, false, fmt.Errorf("invalid rate amount: %w", err)
		}
		if minor < 0 {
			return 0, false, errors.New("rate amount must not be negative")
		}
		if minor > math.MaxInt64-total {
			return 0, false, errors.New("rate total overflows int64")
		}
		total += minor
	}
	return total, true, nil
}

func parseAmountMinor(currencyCode string, curInfo moneyutil.Currency, raw string) (int64, error) {
	normalized, err := normalizePlainDecimal(raw, curInfo.MinorDecimals)
	if err != nil {
		return 0, err
	}
	minor, err := moneyutil.DecimalToRailMinor(currencyCode, normalized)
	if err != nil {
		return 0, err
	}
	return int64(minor), nil
}

func normalizePlainDecimal(raw string, minorDecimals int) (string, error) {
	s := strings.TrimSpace(raw)
	s = strings.TrimPrefix(s, "+")
	if s == "" {
		return "", errors.New("empty decimal")
	}
	if !strings.ContainsAny(s, "eE") {
		return s, nil
	}
	rat, ok := new(big.Rat).SetString(s)
	if !ok {
		return "", fmt.Errorf("malformed decimal %q", raw)
	}
	scale := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(minorDecimals)), nil)
	scaled := new(big.Rat).Mul(rat, new(big.Rat).SetInt(scale))
	if !scaled.IsInt() {
		return "", fmt.Errorf("decimal %q exceeds currency precision", raw)
	}
	intVal := scaled.Num()
	if !intVal.IsInt64() {
		return "", fmt.Errorf("decimal %q overflows int64", raw)
	}
	return string(catalog.FormatDecimal(intVal.Int64(), minorDecimals)), nil
}

func buildDisplayName(carrier, service, code string) string {
	var raw string
	switch {
	case service != "" && carrier != "":
		if strings.HasPrefix(strings.ToLower(service), strings.ToLower(carrier)) {
			raw = service
		} else {
			raw = carrier + " " + service
		}
	case service != "":
		raw = service
	case carrier != "":
		raw = carrier
	default:
		raw = code
	}
	return truncateUTF8Bytes(raw, maxDisplayNameBytes)
}

func buildOptionID(rateID, carrierCode, carrierID, code string) string {
	if rateID != "" {
		return truncateUTF8Bytes(rateID, maxOptionIDBytes)
	}
	prefix := carrierCode
	if prefix == "" {
		prefix = carrierID
	}
	if prefix == "" {
		return truncateUTF8Bytes("shipengine:"+code, maxOptionIDBytes)
	}
	return truncateUTF8Bytes("shipengine:"+prefix+":"+code, maxOptionIDBytes)
}

func buildProviderRef(rateID, carrierID, carrierCode, code string) string {
	if rateID != "" {
		return truncateUTF8Bytes(rateID, maxProviderRefBytes)
	}
	prefix := carrierID
	if prefix == "" {
		prefix = carrierCode
	}
	if prefix == "" {
		return truncateUTF8Bytes(code, maxProviderRefBytes)
	}
	return truncateUTF8Bytes(prefix+":"+code, maxProviderRefBytes)
}

func deduplicateOptionID(base string, seen map[string]int) string {
	n := seen[base]
	if n == 0 {
		seen[base] = 1
		return base
	}
	for {
		n++
		suffix := ":" + strconv.Itoa(n)
		cand := truncateUTF8Bytes(base, maxOptionIDBytes-len(suffix)) + suffix
		if seen[cand] == 0 {
			seen[base] = n
			seen[cand] = 1
			return cand
		}
	}
}

func buildDeliveryEstimate(deliveryDays *int, estimatedDeliveryDate string, guaranteed bool) (*billing.DeliveryEstimate, bool, int) {
	var transitMin, transitMax *int
	var hasDays bool
	var daysVal int
	if deliveryDays != nil && *deliveryDays >= 0 && *deliveryDays <= MaxDeliveryDays {
		d1 := *deliveryDays
		d2 := *deliveryDays
		transitMin = &d1
		transitMax = &d2
		hasDays = true
		daysVal = d1
	}

	var estMin, estMax *string
	if parsedDate, ok := parseDeliveryDate(estimatedDeliveryDate); ok {
		d1 := parsedDate
		d2 := parsedDate
		estMin = &d1
		estMax = &d2
	}

	if transitMin == nil && estMin == nil && !guaranteed {
		return nil, false, 0
	}
	return &billing.DeliveryEstimate{
		TransitDaysMin:       transitMin,
		TransitDaysMax:       transitMax,
		EstimatedDeliveryMin: estMin,
		EstimatedDeliveryMax: estMax,
		Guaranteed:           guaranteed,
	}, hasDays, daysVal
}

func parseDeliveryDate(raw string) (string, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", false
	}
	for _, layout := range []string{
		time.RFC3339Nano,
		time.RFC3339,
		"2006-01-02T15:04:05",
		"2006-01-02",
	} {
		if ts, err := time.Parse(layout, s); err == nil {
			return ts.Format("2006-01-02"), true
		}
	}
	return "", false
}

func compareSortableOptions(a, b sortableOption) int {
	if a.totalMinor != b.totalMinor {
		if a.totalMinor < b.totalMinor {
			return -1
		}
		return 1
	}
	if a.hasTransitDays != b.hasTransitDays {
		if a.hasTransitDays {
			return -1
		}
		return 1
	}
	if a.hasTransitDays && a.transitDays != b.transitDays {
		if a.transitDays < b.transitDays {
			return -1
		}
		return 1
	}
	if c := strings.Compare(a.carrierLower, b.carrierLower); c != 0 {
		return c
	}
	if c := strings.Compare(a.option.Carrier, b.option.Carrier); c != 0 {
		return c
	}
	if c := strings.Compare(a.option.Code, b.option.Code); c != 0 {
		return c
	}
	if c := strings.Compare(a.option.Service, b.option.Service); c != 0 {
		return c
	}
	return strings.Compare(a.option.OptionID, b.option.OptionID)
}

func containsControlChar(s string) bool {
	for _, r := range s {
		if unicode.IsControl(r) {
			return true
		}
	}
	return false
}

func cleanText(s string, maxBytes int) string {
	if !utf8.ValidString(s) {
		s = strings.ToValidUTF8(s, "")
	}
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, s)
	s = strings.TrimSpace(s)
	return truncateUTF8Bytes(s, maxBytes)
}

func truncateUTF8Bytes(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	n := 0
	for i := range s {
		if i > maxBytes {
			break
		}
		n = i
	}
	for n > 0 && !utf8.ValidString(s[:n]) {
		n--
	}
	return s[:n]
}
