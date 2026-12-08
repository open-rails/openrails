// Package easypost implements a standalone EasyPost REST v2 shipping rate and
// delivery-time adapter for billing.ShippingCalculator over the hardened
// shiphttp client.
package easypost

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"math"
	"math/big"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/integrations/shipping/shiphttp"
	"github.com/open-rails/openrails/internal/shared/httpx"
)

const (
	// DefaultBaseURL is the EasyPost REST v2 API base URL for both live and
	// test modes (mode is selected by the API key prefix: EZAK vs EZTK).
	DefaultBaseURL = "https://api.easypost.com"
	// ProviderName identifies this adapter in shiphttp diagnostics.
	ProviderName = "easypost"
	// KeyPrefixLive is the EasyPost production API key prefix.
	KeyPrefixLive = "EZAK"
	// KeyPrefixTest is the EasyPost test API key prefix.
	KeyPrefixTest = "EZTK"

	// DefaultUnitWeightOz is the fallback weight (1 lb = 16 oz) used for a
	// shippable line that omits WeightGrams.
	DefaultUnitWeightOz = 16.0
	// DefaultLengthInches is the fallback parcel length (in) when omitted.
	DefaultLengthInches = 10.0
	// DefaultWidthInches is the fallback parcel width (in) when omitted.
	DefaultWidthInches = 8.0
	// DefaultHeightInches is the fallback parcel height (in) when omitted.
	DefaultHeightInches = 4.0

	gramsPerOunce      = 28.349523125
	mmPerInch          = 25.4
	minParcelMeasure   = 0.1
	maxCarrierAccounts = 50

	maxQuoteIDBytes     = 128
	maxOptionIDBytes    = 128
	maxCodeBytes        = 64
	maxDisplayNameBytes = 120
	maxCarrierBytes     = 64
	maxServiceBytes     = 120
	maxProviderRefBytes = 256
)

var (
	carrierAccountIDPattern = regexp.MustCompile(`^ca_[A-Za-z0-9_-]{1,125}$`)
	nonSlugRunPattern       = regexp.MustCompile(`[^a-z0-9]+`)
)

// ValidateAPIKey enforces EasyPost's environment-to-key-prefix alignment
// without ever echoing the secret key in error messages.
func ValidateAPIKey(environment, apiKey string) error {
	if containsControlChar(apiKey) || strings.ContainsRune(apiKey, ':') {
		return errors.New("easypost: api_key contains invalid characters")
	}
	key := strings.TrimSpace(apiKey)
	if key == "" {
		return errors.New("easypost: api_key is required")
	}
	env := strings.ToLower(strings.TrimSpace(environment))
	switch env {
	case "", "live":
		if !strings.HasPrefix(key, KeyPrefixLive) || len(key) <= len(KeyPrefixLive) {
			return errors.New("easypost: live environment requires an api_key with EZAK prefix")
		}
		return nil
	case "test":
		if !strings.HasPrefix(key, KeyPrefixTest) || len(key) <= len(KeyPrefixTest) {
			return errors.New("easypost: test environment requires an api_key with EZTK prefix")
		}
		return nil
	default:
		return fmt.Errorf("easypost: unsupported environment %q (must be live or test)", environment)
	}
}

// ParseCarrierAccounts parses and validates a comma-separated list of EasyPost
// carrier account IDs (e.g. "ca_1234,ca_5678"). Empty input returns (nil, nil).
func ParseCarrierAccounts(raw string) ([]string, error) {
	if containsControlChar(raw) {
		return nil, errors.New("carrier_accounts must not contain control characters")
	}
	if !utf8.ValidString(raw) {
		return nil, errors.New("carrier_accounts must be valid UTF-8")
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, nil
	}
	parts := strings.Split(trimmed, ",")
	return ValidateCarrierAccounts(parts)
}

// ValidateCarrierAccounts validates and deduplicates EasyPost carrier account
// IDs while preserving their declared order.
func ValidateCarrierAccounts(ids []string) ([]string, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	if len(ids) > maxCarrierAccounts {
		return nil, fmt.Errorf("carrier_accounts must contain at most %d entries", maxCarrierAccounts)
	}
	seen := make(map[string]struct{}, len(ids))
	out := make([]string, 0, len(ids))
	for _, raw := range ids {
		if containsControlChar(raw) {
			return nil, errors.New("carrier_accounts must not contain control characters")
		}
		if !utf8.ValidString(raw) {
			return nil, errors.New("carrier_accounts must be valid UTF-8")
		}
		id := strings.TrimSpace(raw)
		if id == "" {
			return nil, errors.New("carrier_accounts must not contain empty entries")
		}
		if !carrierAccountIDPattern.MatchString(id) {
			return nil, errors.New(`carrier_accounts entries must be EasyPost carrier account IDs starting with "ca_"`)
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	return out, nil
}

// Config configures a standalone EasyPost REST v2 ShippingCalculator.
type Config struct {
	// Environment selects "live" (EZAK key) or "test" (EZTK key).
	// Defaults to "live" when empty.
	Environment string
	// APIKey is the EasyPost secret API key used for HTTP Basic Auth.
	APIKey string
	// BaseURL optionally overrides DefaultBaseURL (https://api.easypost.com).
	BaseURL string
	// CarrierAccounts optionally restricts quotes to specific EasyPost carrier
	// account IDs (e.g. "ca_...").
	CarrierAccounts []string
	// OriginAddress optionally supplies a fallback ship-from address when a
	// ShippingQuoteRequest omits Origin.
	OriginAddress *billing.ShippingAddress
	// Timeout caps outbound EasyPost HTTP requests (defaults to shiphttp.DefaultTimeout).
	Timeout time.Duration
	// MaxRetries overrides shiphttp.DefaultMaxRetries when non-zero (negative disables retries).
	MaxRetries int
	// RetryBaseDelay overrides shiphttp.DefaultRetryBaseDelay when > 0 (primarily for tests).
	RetryBaseDelay time.Duration
	// Policy enforces outbound SSRF rules (defaults to strict public unicast).
	Policy httpx.Policy
	// Transport optionally overrides the underlying http.RoundTripper.
	Transport http.RoundTripper
	// AllowInsecureLoopback permits http:// loopback BaseURL overrides in tests.
	AllowInsecureLoopback bool
}

// Client implements billing.ShippingCalculator against EasyPost REST v2.
// It is safe for concurrent use.
type Client struct {
	httpClient      *shiphttp.Client
	environment     string
	carrierAccounts []string
	originAddress   *billing.ShippingAddress
	authHeader      string
	secrets         []string
}

var _ billing.ShippingCalculator = (*Client)(nil)

// New constructs a hardened EasyPost REST v2 ShippingCalculator.
func New(cfg Config) (*Client, error) {
	if err := ValidateAPIKey(cfg.Environment, cfg.APIKey); err != nil {
		return nil, err
	}
	carrierAccounts, err := ValidateCarrierAccounts(cfg.CarrierAccounts)
	if err != nil {
		return nil, fmt.Errorf("easypost: %w", err)
	}
	baseURL := strings.TrimSpace(cfg.BaseURL)
	if baseURL == "" {
		baseURL = DefaultBaseURL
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
		UserAgent:             "openrails-easypost/1",
	})
	if err != nil {
		return nil, err
	}

	env := strings.ToLower(strings.TrimSpace(cfg.Environment))
	if env == "" {
		env = "live"
	}
	var originCopy *billing.ShippingAddress
	if cfg.OriginAddress != nil && strings.TrimSpace(cfg.OriginAddress.Country) != "" {
		cp := *cfg.OriginAddress
		originCopy = &cp
	}

	apiKey := strings.TrimSpace(cfg.APIKey)
	basicToken := base64.StdEncoding.EncodeToString([]byte(apiKey + ":"))
	return &Client{
		httpClient:      httpClient,
		environment:     env,
		carrierAccounts: carrierAccounts,
		originAddress:   originCopy,
		authHeader:      "Basic " + basicToken,
		secrets:         []string{basicToken, apiKey},
	}, nil
}

func (c *Client) headers() map[string]string {
	return map[string]string{
		"Authorization": c.authHeader,
	}
}

// doJSON wraps shiphttp.Client.DoJSON and scrubs any occurrence of this
// client's API key or Basic Auth token from returned *shiphttp.Error fields.
func (c *Client) doJSON(ctx context.Context, req shiphttp.Request, out any) error {
	err := c.httpClient.DoJSON(ctx, req, out)
	if err == nil {
		return nil
	}
	var se *shiphttp.Error
	if errors.As(err, &se) {
		for _, sec := range c.secrets {
			if sec == "" {
				continue
			}
			lowerSec := strings.ToLower(sec)
			if strings.Contains(strings.ToLower(se.Code), lowerSec) {
				se.Code = ""
			}
			if strings.Contains(strings.ToLower(se.Message), lowerSec) {
				se.Message = ""
			}
		}
	}
	return err
}

// Quote fetches real-time shipping rates and delivery estimates from EasyPost
// via POST /v2/shipments.
func (c *Client) Quote(ctx context.Context, req billing.ShippingQuoteRequest) (billing.ShippingQuoteResult, error) {
	if c == nil || c.httpClient == nil {
		return billing.ShippingQuoteResult{}, &shiphttp.Error{
			Provider:  ProviderName,
			Operation: "quote",
			Code:      "client_not_initialized",
			Message:   "client not initialized",
			Retryable: false,
		}
	}

	origin := req.Origin
	if origin == nil {
		origin = c.originAddress
	}
	if origin == nil || strings.TrimSpace(origin.Country) == "" {
		return billing.ShippingQuoteResult{}, &shiphttp.Error{
			Provider:  ProviderName,
			Operation: "quote",
			Code:      "origin_address_required",
			Message:   "origin address with country is required",
			Retryable: false,
		}
	}
	if strings.TrimSpace(req.Destination.Country) == "" {
		return billing.ShippingQuoteResult{}, &shiphttp.Error{
			Provider:  ProviderName,
			Operation: "quote",
			Code:      "destination_address_required",
			Message:   "destination address with country is required",
			Retryable: false,
		}
	}

	parcel, requiresSig := buildParcel(req.Lines)
	shipment := epShipmentRequest{
		FromAddress: mapAddress(*origin),
		ToAddress:   mapAddress(req.Destination),
		Parcel:      parcel,
	}
	if len(c.carrierAccounts) > 0 {
		accounts := make([]epCarrierAccountRef, len(c.carrierAccounts))
		for i, id := range c.carrierAccounts {
			accounts[i] = epCarrierAccountRef{ID: id}
		}
		shipment.CarrierAccounts = accounts
	}

	cur := strings.ToUpper(strings.TrimSpace(string(req.Currency)))
	if cur != "" || requiresSig {
		opts := &epShipmentOptions{Currency: cur}
		if requiresSig {
			opts.DeliveryConfirmation = "SIGNATURE"
		}
		shipment.Options = opts
	}

	var resp epShipmentResponse
	if err := c.doJSON(ctx, shiphttp.Request{
		Operation: "quote",
		Method:    http.MethodPost,
		Path:      "/v2/shipments",
		Body:      epCreateShipmentRequest{Shipment: shipment},
		Headers:   c.headers(),
	}, &resp); err != nil {
		return billing.ShippingQuoteResult{}, err
	}

	return parseShipmentResponse(req, resp)
}

func mapAddress(addr billing.ShippingAddress) epAddress {
	return epAddress{
		Name:    strings.TrimSpace(addr.RecipientName),
		Street1: strings.TrimSpace(addr.Line1),
		Street2: strings.TrimSpace(addr.Line2),
		City:    strings.TrimSpace(addr.City),
		State:   strings.TrimSpace(addr.State),
		Zip:     strings.TrimSpace(addr.PostalCode),
		Country: strings.ToUpper(strings.TrimSpace(addr.Country)),
		Phone:   strings.TrimSpace(addr.Phone),
	}
}

func buildParcel(lines []billing.ShippingQuoteLine) (epParcel, bool) {
	if len(lines) == 0 {
		return epParcel{
			Length: DefaultLengthInches,
			Width:  DefaultWidthInches,
			Height: DefaultHeightInches,
			Weight: DefaultUnitWeightOz,
		}, false
	}

	var totalWeightOz float64
	var maxL, maxW, totalH float64
	requiresSig := false

	for _, line := range lines {
		qty := line.Quantity
		if qty <= 0 {
			qty = 1
		}
		fqty := float64(qty)

		unitWeightOz := DefaultUnitWeightOz
		unitL := DefaultLengthInches
		unitW := DefaultWidthInches
		unitH := DefaultHeightInches

		if spec := line.ShippingSpec; spec != nil {
			if spec.WeightGrams != nil && *spec.WeightGrams > 0 {
				unitWeightOz = float64(*spec.WeightGrams) / gramsPerOunce
			}
			if spec.LengthMM != nil && *spec.LengthMM > 0 {
				unitL = float64(*spec.LengthMM) / mmPerInch
			}
			if spec.WidthMM != nil && *spec.WidthMM > 0 {
				unitW = float64(*spec.WidthMM) / mmPerInch
			}
			if spec.HeightMM != nil && *spec.HeightMM > 0 {
				unitH = float64(*spec.HeightMM) / mmPerInch
			}
			if spec.RequiresSignature {
				requiresSig = true
			}
		}

		totalWeightOz += unitWeightOz * fqty
		if unitL > maxL {
			maxL = unitL
		}
		if unitW > maxW {
			maxW = unitW
		}
		totalH += unitH * fqty
	}

	return epParcel{
		Length: roundMeasure(maxL),
		Width:  roundMeasure(maxW),
		Height: roundMeasure(totalH),
		Weight: roundMeasure(totalWeightOz),
	}, requiresSig
}

func roundMeasure(v float64) float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) || v < minParcelMeasure {
		return minParcelMeasure
	}
	rounded := math.Round(v*100) / 100
	if rounded < minParcelMeasure {
		return minParcelMeasure
	}
	return rounded
}

type scoredOption struct {
	opt   billing.ShippingQuotedOption
	price *big.Rat
}

func parseShipmentResponse(req billing.ShippingQuoteRequest, resp epShipmentResponse) (billing.ShippingQuoteResult, error) {
	targetCur := strings.ToUpper(strings.TrimSpace(string(req.Currency)))
	seenIDs := make(map[string]struct{}, len(resp.Rates))
	scored := make([]scoredOption, 0, len(resp.Rates))

	for _, r := range resp.Rates {
		rateCur := strings.ToUpper(strings.TrimSpace(r.Currency))
		if targetCur != "" && rateCur != targetCur {
			continue
		}
		rateID := sanitizeField(r.ID, maxOptionIDBytes)
		if rateID == "" {
			continue
		}
		if _, dup := seenIDs[rateID]; dup {
			continue
		}
		seenIDs[rateID] = struct{}{}

		amount, priceRat, err := normalizeRateDecimal(r.Rate)
		if err != nil {
			return billing.ShippingQuoteResult{}, &shiphttp.Error{
				Provider:  ProviderName,
				Operation: "quote",
				Code:      "invalid_rate_amount",
				Message:   "upstream rate contains invalid amount",
				Retryable: false,
			}
		}

		carrier := sanitizeField(r.Carrier, maxCarrierBytes)
		service := sanitizeField(r.Service, maxServiceBytes)
		code := buildRateCode(carrier, service)
		displayName := buildDisplayName(carrier, service, code)
		providerRef := sanitizeField(r.ID, maxProviderRefBytes)

		scored = append(scored, scoredOption{
			opt: billing.ShippingQuotedOption{
				OptionID:         rateID,
				Code:             code,
				DisplayName:      displayName,
				Carrier:          carrier,
				Service:          service,
				Amount:           amount,
				DeliveryEstimate: mapDeliveryEstimate(r),
				ProviderRef:      providerRef,
			},
			price: priceRat,
		})
	}

	slices.SortFunc(scored, func(a, b scoredOption) int {
		if c := a.price.Cmp(b.price); c != 0 {
			return c
		}
		return strings.Compare(a.opt.OptionID, b.opt.OptionID)
	})

	options := make([]billing.ShippingQuotedOption, len(scored))
	for i, s := range scored {
		options[i] = s.opt
	}
	return billing.ShippingQuoteResult{
		QuoteID: sanitizeField(resp.ID, maxQuoteIDBytes),
		Options: options,
	}, nil
}

func normalizeRateDecimal(raw string) (catalog.Decimal, *big.Rat, error) {
	s := strings.TrimSpace(raw)
	if s == "" || strings.HasPrefix(s, "-") || strings.HasPrefix(s, "+") {
		return "", nil, fmt.Errorf("invalid rate decimal %q", raw)
	}
	if !catalog.Decimal(s).Valid() {
		return "", nil, fmt.Errorf("invalid rate decimal %q", raw)
	}
	whole, frac, hasDot := strings.Cut(s, ".")
	whole = strings.TrimLeft(whole, "0")
	if whole == "" {
		whole = "0"
	}
	canonical := whole
	if hasDot {
		frac = strings.TrimRight(frac, "0")
		if frac != "" {
			canonical = whole + "." + frac
		}
	}
	rat, ok := new(big.Rat).SetString(canonical)
	if !ok || rat.Sign() < 0 {
		return "", nil, fmt.Errorf("invalid rate decimal %q", raw)
	}
	return catalog.Decimal(canonical), rat, nil
}

func buildRateCode(carrier, service string) string {
	cSlug := slugify(carrier)
	sSlug := slugify(service)

	var combined string
	switch {
	case cSlug != "" && sSlug != "":
		if sSlug == cSlug || strings.HasPrefix(sSlug, cSlug+"_") {
			combined = sSlug
		} else {
			combined = cSlug + "_" + sSlug
		}
	case sSlug != "":
		combined = sSlug
	case cSlug != "":
		combined = cSlug
	default:
		combined = "standard"
	}

	combined = truncateUTF8Bytes(combined, maxCodeBytes)
	combined = strings.TrimRight(combined, "_")
	if combined == "" {
		return "standard"
	}
	return combined
}

func slugify(s string) string {
	lower := strings.ToLower(strings.TrimSpace(s))
	if lower == "" {
		return ""
	}
	slug := nonSlugRunPattern.ReplaceAllString(lower, "_")
	return strings.Trim(slug, "_")
}

func buildDisplayName(carrier, service, fallbackCode string) string {
	c := strings.TrimSpace(carrier)
	s := strings.TrimSpace(service)
	var name string
	switch {
	case c != "" && s != "":
		if strings.EqualFold(c, s) || strings.HasPrefix(strings.ToLower(s), strings.ToLower(c)+" ") {
			name = s
		} else {
			name = c + " " + s
		}
	case s != "":
		name = s
	case c != "":
		name = c
	default:
		name = fallbackCode
	}
	return truncateUTF8Bytes(strings.TrimSpace(name), maxDisplayNameBytes)
}

func mapDeliveryEstimate(r epRate) *billing.DeliveryEstimate {
	var transitMin, transitMax *int
	d1, ok1 := nonNegativeDay(r.DeliveryDays)
	d2, ok2 := nonNegativeDay(r.EstDeliveryDays)
	switch {
	case ok1 && ok2:
		lo, hi := min(d1, d2), max(d1, d2)
		transitMin = &lo
		transitMax = &hi
	case ok1:
		v1, v2 := d1, d1
		transitMin = &v1
		transitMax = &v2
	case ok2:
		v1, v2 := d2, d2
		transitMin = &v1
		transitMax = &v2
	}

	var estMin, estMax *string
	if r.DeliveryDate != nil {
		if dateStr, ok := parseDeliveryDate(*r.DeliveryDate); ok {
			dMin, dMax := dateStr, dateStr
			estMin = &dMin
			estMax = &dMax
		}
	}

	if transitMin == nil && transitMax == nil && estMin == nil && estMax == nil && !r.DeliveryDateGuaranteed {
		return nil
	}
	return &billing.DeliveryEstimate{
		TransitDaysMin:       transitMin,
		TransitDaysMax:       transitMax,
		EstimatedDeliveryMin: estMin,
		EstimatedDeliveryMax: estMax,
		Guaranteed:           r.DeliveryDateGuaranteed,
	}
}

func nonNegativeDay(p *int) (int, bool) {
	if p == nil || *p < 0 {
		return 0, false
	}
	return *p, true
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

func containsControlChar(s string) bool {
	for _, r := range s {
		if unicode.IsControl(r) {
			return true
		}
	}
	return false
}

func sanitizeField(s string, maxBytes int) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, s)
	s = strings.TrimSpace(s)
	if !utf8.ValidString(s) {
		s = strings.ToValidUTF8(s, "")
	}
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

// EasyPost REST v2 wire types.

type epCreateShipmentRequest struct {
	Shipment epShipmentRequest `json:"shipment"`
}

type epShipmentRequest struct {
	FromAddress     epAddress             `json:"from_address"`
	ToAddress       epAddress             `json:"to_address"`
	Parcel          epParcel              `json:"parcel"`
	CarrierAccounts []epCarrierAccountRef `json:"carrier_accounts,omitempty"`
	Options         *epShipmentOptions    `json:"options,omitempty"`
}

type epAddress struct {
	Name    string `json:"name,omitempty"`
	Street1 string `json:"street1,omitempty"`
	Street2 string `json:"street2,omitempty"`
	City    string `json:"city,omitempty"`
	State   string `json:"state,omitempty"`
	Zip     string `json:"zip,omitempty"`
	Country string `json:"country"`
	Phone   string `json:"phone,omitempty"`
}

type epParcel struct {
	Length float64 `json:"length,omitempty"`
	Width  float64 `json:"width,omitempty"`
	Height float64 `json:"height,omitempty"`
	Weight float64 `json:"weight"`
}

type epCarrierAccountRef struct {
	ID string `json:"id"`
}

type epShipmentOptions struct {
	Currency             string `json:"currency,omitempty"`
	DeliveryConfirmation string `json:"delivery_confirmation,omitempty"`
}

type epShipmentResponse struct {
	ID    string   `json:"id"`
	Mode  string   `json:"mode,omitempty"`
	Rates []epRate `json:"rates"`
}

type epRate struct {
	ID                     string  `json:"id"`
	Carrier                string  `json:"carrier"`
	Service                string  `json:"service"`
	Rate                   string  `json:"rate"`
	Currency               string  `json:"currency"`
	DeliveryDays           *int    `json:"delivery_days"`
	EstDeliveryDays        *int    `json:"est_delivery_days"`
	DeliveryDate           *string `json:"delivery_date"`
	DeliveryDateGuaranteed bool    `json:"delivery_date_guaranteed"`
	CarrierAccountID       string  `json:"carrier_account_id,omitempty"`
}
