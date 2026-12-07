// Package shippo implements a standalone external shipping rate and
// delivery-time adapter for Shippo's REST API (https://api.goshippo.com) over
// OpenRails' hardened shiphttp client.
package shippo

import (
	"cmp"
	"context"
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
)

const (
	// DefaultBaseURL is Shippo's production REST API base URL. Live vs test
	// mode is selected by the Shippo API token prefix (shippo_live_ vs shippo_test_).
	DefaultBaseURL = "https://api.goshippo.com"

	// KeyPrefixLive is the required Shippo API token prefix for live mode.
	KeyPrefixLive = "shippo_live_"
	// KeyPrefixTest is the required Shippo API token prefix for test mode.
	KeyPrefixTest = "shippo_test_"

	// DefaultParcelWeightGrams is used when no shippable line declares a positive
	// weight_grams in its ShippingSpec.
	DefaultParcelWeightGrams int64 = 500
	// DefaultParcelLengthMM, DefaultParcelWidthMM, and DefaultParcelHeightMM are
	// used when shippable lines omit metric package dimensions (25x20x10 cm).
	DefaultParcelLengthMM int64 = 250
	DefaultParcelWidthMM  int64 = 200
	DefaultParcelHeightMM int64 = 100

	// MaxCarrierAccounts caps the number of Shippo carrier account IDs accepted
	// in configuration to keep request payloads bounded.
	MaxCarrierAccounts = 64
	// MaxDeliveryDays bounds carrier transit days so calendar math never emits
	// nonsensical dates or fails downstream validation.
	MaxDeliveryDays = 365

	providerName = "shippo"
	userAgent    = "openrails-shippo/1"
)

// ValidateAPIKey enforces Shippo's strict environment-to-token-prefix guard
// without ever echoing the secret token in error messages.
func ValidateAPIKey(environment, apiKey string) error {
	if hasControlChars(apiKey) {
		return errors.New("shippo: api_key must not contain control characters")
	}
	key := strings.TrimSpace(apiKey)
	if key == "" {
		return errors.New("shippo: api_key is required")
	}
	env := strings.ToLower(strings.TrimSpace(environment))
	switch env {
	case "", "live":
		if !strings.HasPrefix(key, KeyPrefixLive) || len(key) <= len(KeyPrefixLive) {
			return errors.New("shippo: live environment requires an api_key with shippo_live_ prefix")
		}
		return nil
	case "test":
		if !strings.HasPrefix(key, KeyPrefixTest) || len(key) <= len(KeyPrefixTest) {
			return errors.New("shippo: test environment requires an api_key with shippo_test_ prefix")
		}
		return nil
	default:
		return fmt.Errorf("shippo: unsupported environment %q (want live or test)", environment)
	}
}

// ParseCarrierAccounts parses and validates an optional comma-separated list of
// Shippo carrier account object IDs. Empty or whitespace-only input returns nil.
func ParseCarrierAccounts(raw string) ([]string, error) {
	if !utf8.ValidString(raw) {
		return nil, errors.New("carrier_accounts must be valid UTF-8")
	}
	if hasControlChars(raw) {
		return nil, errors.New("carrier_accounts must not contain control characters")
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, nil
	}
	parts := strings.Split(trimmed, ",")
	return ValidateCarrierAccounts(parts)
}

// ValidateCarrierAccounts validates and deduplicates a slice of Shippo carrier
// account object IDs while preserving their declared order.
func ValidateCarrierAccounts(accounts []string) ([]string, error) {
	if len(accounts) == 0 {
		return nil, nil
	}
	out := make([]string, 0, len(accounts))
	seen := make(map[string]struct{}, len(accounts))
	for _, raw := range accounts {
		if !utf8.ValidString(raw) {
			return nil, errors.New("carrier_accounts entries must be valid UTF-8")
		}
		if hasControlChars(raw) {
			return nil, errors.New("carrier_accounts entries must not contain control characters")
		}
		id := strings.TrimSpace(raw)
		if id == "" {
			return nil, errors.New("carrier_accounts must not contain empty entries")
		}
		if len(id) > 128 {
			return nil, errors.New("carrier_accounts entries must be at most 128 bytes")
		}
		if strings.ContainsFunc(id, unicode.IsSpace) {
			return nil, errors.New("carrier_accounts entries must not contain whitespace")
		}
		if _, dup := seen[id]; dup {
			continue
		}
		if len(out) >= MaxCarrierAccounts {
			return nil, fmt.Errorf("carrier_accounts must contain at most %d entries", MaxCarrierAccounts)
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	return out, nil
}

// Config configures a standalone Shippo billing.ShippingCalculator client.
type Config struct {
	// APIKey is the Shippo API token (shippo_live_... or shippo_test_...).
	APIKey string
	// Environment is "live" (default when empty) or "test". Must match APIKey prefix.
	Environment string
	// CarrierAccounts optionally restricts quotes to specific Shippo carrier
	// account object IDs.
	CarrierAccounts []string
	// BaseURL overrides DefaultBaseURL (primarily for loopback fakes in tests/local dev).
	BaseURL string
	// Timeout bounds outbound requests; defaults to shiphttp.DefaultTimeout.
	Timeout time.Duration
	// MaxRetries controls bounded retries on 429/5xx/transport failures.
	// Zero defaults to shiphttp.DefaultMaxRetries; negative disables retries.
	MaxRetries int
	// RetryBaseDelay overrides shiphttp.DefaultRetryBaseDelay when > 0.
	RetryBaseDelay time.Duration
	// Policy enforces outbound SSRF safety; zero value is strict public-unicast.
	Policy httpx.Policy
	// Transport optionally overrides the underlying http.RoundTripper.
	Transport http.RoundTripper
	// AllowInsecureLoopback permits http:// loopback BaseURL in tests/local dev.
	AllowInsecureLoopback bool
	// Now optionally overrides the clock used for business-day delivery date math
	// (defaults to time.Now when nil).
	Now func() time.Time
}

// Client implements billing.ShippingCalculator against Shippo's REST API.
// It is safe for concurrent use.
type Client struct {
	http            *shiphttp.Client
	apiKey          string
	environment     string
	carrierAccounts []string
	now             func() time.Time
}

var _ billing.ShippingCalculator = (*Client)(nil)

// NewClient constructs a hardened Shippo shipping calculator client after
// validating API token prefix/environment alignment and carrier account IDs.
func NewClient(cfg Config) (*Client, error) {
	if err := ValidateAPIKey(cfg.Environment, cfg.APIKey); err != nil {
		return nil, err
	}
	carrierAccounts, err := ValidateCarrierAccounts(cfg.CarrierAccounts)
	if err != nil {
		return nil, fmt.Errorf("shippo: %w", err)
	}
	baseURL := strings.TrimSpace(cfg.BaseURL)
	if baseURL == "" {
		baseURL = DefaultBaseURL
	}
	httpClient, err := shiphttp.NewClient(shiphttp.Config{
		Provider:              providerName,
		BaseURL:               baseURL,
		Timeout:               cfg.Timeout,
		MaxRetries:            cfg.MaxRetries,
		RetryBaseDelay:        cfg.RetryBaseDelay,
		Policy:                cfg.Policy,
		Transport:             cfg.Transport,
		AllowInsecureLoopback: cfg.AllowInsecureLoopback,
		UserAgent:             userAgent,
	})
	if err != nil {
		return nil, err
	}
	env := strings.ToLower(strings.TrimSpace(cfg.Environment))
	if env == "" {
		env = "live"
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	return &Client{
		http:            httpClient,
		apiKey:          strings.TrimSpace(cfg.APIKey),
		environment:     env,
		carrierAccounts: carrierAccounts,
		now:             nowFn,
	}, nil
}

func (c *Client) headers() map[string]string {
	return map[string]string{
		"Authorization": "ShippoToken " + c.apiKey,
	}
}

func (c *Client) doJSON(ctx context.Context, req shiphttp.Request, out any) error {
	req.Headers = c.headers()
	err := c.http.DoJSON(ctx, req, out)
	if err != nil {
		c.scrubError(err)
	}
	return err
}

func (c *Client) scrubError(err error) {
	var se *shiphttp.Error
	if !errors.As(err, &se) || se == nil || c.apiKey == "" {
		return
	}
	if strings.Contains(se.Message, c.apiKey) || containsSecretToken(se.Message) {
		se.Message = ""
	}
	if strings.Contains(se.Code, c.apiKey) || containsSecretToken(se.Code) {
		se.Code = ""
	}
}

func containsSecretToken(s string) bool {
	lower := strings.ToLower(s)
	return strings.Contains(lower, KeyPrefixLive) ||
		strings.Contains(lower, KeyPrefixTest) ||
		strings.Contains(lower, "shippotoken")
}

// Wire types for Shippo REST API (POST /shipments/).

type shipmentRequest struct {
	AddressFrom     addressPayload        `json:"address_from"`
	AddressTo       addressPayload        `json:"address_to"`
	Parcels         []parcelPayload       `json:"parcels"`
	CarrierAccounts []string              `json:"carrier_accounts,omitempty"`
	Extra           *shipmentExtraPayload `json:"extra,omitempty"`
	Async           bool                  `json:"async"`
}

type addressPayload struct {
	Name    string `json:"name,omitempty"`
	Street1 string `json:"street1,omitempty"`
	Street2 string `json:"street2,omitempty"`
	City    string `json:"city,omitempty"`
	State   string `json:"state,omitempty"`
	Zip     string `json:"zip,omitempty"`
	Country string `json:"country"`
	Phone   string `json:"phone,omitempty"`
}

type parcelPayload struct {
	Length       string `json:"length"`
	Width        string `json:"width"`
	Height       string `json:"height"`
	DistanceUnit string `json:"distance_unit"`
	Weight       string `json:"weight"`
	MassUnit     string `json:"mass_unit"`
}

type shipmentExtraPayload struct {
	SignatureConfirmation string `json:"signature_confirmation,omitempty"`
}

type shipmentResponse struct {
	ObjectID string           `json:"object_id"`
	Status   string           `json:"status"`
	Rates    []ratePayload    `json:"rates"`
	Messages []messagePayload `json:"messages"`
}

type ratePayload struct {
	ObjectID       string              `json:"object_id"`
	Provider       string              `json:"provider"`
	ServiceLevel   serviceLevelPayload `json:"servicelevel"`
	Amount         string              `json:"amount"`
	Currency       string              `json:"currency"`
	AmountLocal    string              `json:"amount_local"`
	CurrencyLocal  string              `json:"currency_local"`
	EstimatedDays  *int                `json:"estimated_days"`
	ArrivesBy      string              `json:"arrives_by"`
	DurationTerms  string              `json:"duration_terms"`
	Attributes     []string            `json:"attributes"`
	CarrierAccount string              `json:"carrier_account"`
}

type serviceLevelPayload struct {
	Name  string `json:"name"`
	Token string `json:"token"`
	Terms string `json:"terms"`
}

type messagePayload struct {
	Source string `json:"source"`
	Code   string `json:"code"`
	Text   string `json:"text"`
}

// Quote invokes Shippo's synchronous POST /shipments/ endpoint and translates
// currency-matched carrier rates and transit estimates into a vendor-neutral
// billing.ShippingQuoteResult sorted deterministically.
func (c *Client) Quote(ctx context.Context, req billing.ShippingQuoteRequest) (billing.ShippingQuoteResult, error) {
	if c == nil || c.http == nil {
		return billing.ShippingQuoteResult{}, &shiphttp.Error{
			Provider:  providerName,
			Operation: "quote",
			Message:   "client not initialized",
			Retryable: false,
		}
	}
	reqCurrency := strings.ToUpper(strings.TrimSpace(string(req.Currency)))
	if reqCurrency == "" {
		return billing.ShippingQuoteResult{}, &shiphttp.Error{
			Provider:  providerName,
			Operation: "quote",
			Code:      "missing_currency",
			Message:   "currency is required",
			Retryable: false,
		}
	}
	if req.Origin == nil || strings.TrimSpace(req.Origin.Country) == "" {
		return billing.ShippingQuoteResult{}, &shiphttp.Error{
			Provider:  providerName,
			Operation: "quote",
			Code:      "missing_origin_address",
			Message:   "origin address with country is required",
			Retryable: false,
		}
	}
	if strings.TrimSpace(req.Destination.Country) == "" {
		return billing.ShippingQuoteResult{}, &shiphttp.Error{
			Provider:  providerName,
			Operation: "quote",
			Code:      "missing_destination_address",
			Message:   "destination address with country is required",
			Retryable: false,
		}
	}

	parcel, requiresSignature := buildParcel(req.Lines)
	payload := shipmentRequest{
		AddressFrom:     mapAddress(*req.Origin),
		AddressTo:       mapAddress(req.Destination),
		Parcels:         []parcelPayload{parcel},
		CarrierAccounts: slices.Clone(c.carrierAccounts),
		Async:           false,
	}
	if requiresSignature {
		payload.Extra = &shipmentExtraPayload{SignatureConfirmation: "STANDARD"}
	}

	var resp shipmentResponse
	if err := c.doJSON(ctx, shiphttp.Request{
		Operation: "quote",
		Method:    http.MethodPost,
		Path:      "/shipments/",
		Body:      payload,
	}, &resp); err != nil {
		return billing.ShippingQuoteResult{}, err
	}

	if strings.EqualFold(strings.TrimSpace(resp.Status), "ERROR") && len(resp.Rates) == 0 {
		msg := firstSanitizedMessage(resp.Messages, c.apiKey)
		if msg == "" {
			msg = "shipment rating failed"
		}
		return billing.ShippingQuoteResult{}, &shiphttp.Error{
			Provider:  providerName,
			Operation: "quote",
			Code:      "shipment_error",
			Message:   msg,
			Retryable: false,
		}
	}

	return mapShipmentResponse(resp, reqCurrency, c.now().UTC()), nil
}

func mapAddress(addr billing.ShippingAddress) addressPayload {
	return addressPayload{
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

func buildParcel(lines []billing.ShippingQuoteLine) (parcelPayload, bool) {
	var totalWeightGrams int64
	var maxLengthMM int64
	var maxWidthMM int64
	var totalHeightMM int64
	var requiresSignature bool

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
			totalWeightGrams = addSaturating(totalWeightGrams, mulSaturating(int64(*spec.WeightGrams), qty))
		}
		if spec.LengthMM != nil && *spec.LengthMM > 0 {
			if l := int64(*spec.LengthMM); l > maxLengthMM {
				maxLengthMM = l
			}
		}
		if spec.WidthMM != nil && *spec.WidthMM > 0 {
			if w := int64(*spec.WidthMM); w > maxWidthMM {
				maxWidthMM = w
			}
		}
		if spec.HeightMM != nil && *spec.HeightMM > 0 {
			totalHeightMM = addSaturating(totalHeightMM, mulSaturating(int64(*spec.HeightMM), qty))
		}
		if spec.RequiresSignature {
			requiresSignature = true
		}
	}

	if totalWeightGrams <= 0 {
		totalWeightGrams = DefaultParcelWeightGrams
	}
	if maxLengthMM <= 0 {
		maxLengthMM = DefaultParcelLengthMM
	}
	if maxWidthMM <= 0 {
		maxWidthMM = DefaultParcelWidthMM
	}
	if totalHeightMM <= 0 {
		totalHeightMM = DefaultParcelHeightMM
	}

	return parcelPayload{
		Length:       formatMMToCM(maxLengthMM),
		Width:        formatMMToCM(maxWidthMM),
		Height:       formatMMToCM(totalHeightMM),
		DistanceUnit: "cm",
		Weight:       strconv.FormatInt(totalWeightGrams, 10),
		MassUnit:     "g",
	}, requiresSignature
}

func addSaturating(a, b int64) int64 {
	if b > 0 && a > math.MaxInt64-b {
		return math.MaxInt64
	}
	return a + b
}

func mulSaturating(a, b int64) int64 {
	if a <= 0 || b <= 0 {
		return 0
	}
	if a > math.MaxInt64/b {
		return math.MaxInt64
	}
	return a * b
}

// formatMMToCM converts integer millimeters into an exact decimal centimeter
// string without floating-point rounding drift (e.g. 250 -> "25", 125 -> "12.5").
func formatMMToCM(mm int64) string {
	whole := mm / 10
	frac := mm % 10
	if frac == 0 {
		return strconv.FormatInt(whole, 10)
	}
	return strconv.FormatInt(whole, 10) + "." + strconv.FormatInt(frac, 10)
}

type ratedOption struct {
	option billing.ShippingQuotedOption
	amount *big.Rat
}

func mapShipmentResponse(resp shipmentResponse, reqCurrency string, now time.Time) billing.ShippingQuoteResult {
	quoteID := cleanText(resp.ObjectID, 128)
	rated := make([]ratedOption, 0, len(resp.Rates))
	seenOptionIDs := make(map[string]struct{}, len(resp.Rates))

	for idx, rate := range resp.Rates {
		rawAmount, ok := selectRateAmount(rate, reqCurrency)
		if !ok {
			continue
		}
		normAmount, rat, ok := parseNonNegativeDecimal(rawAmount)
		if !ok {
			continue
		}

		carrier := cleanText(rate.Provider, 64)
		service := cleanText(firstNonEmpty(rate.ServiceLevel.Name, rate.ServiceLevel.Token), 120)
		code := deriveRateCode(rate.ServiceLevel.Token, carrier, service)
		displayName := deriveDisplayName(carrier, service, code)
		description := cleanText(rate.DurationTerms, 240)
		providerRef := cleanText(rate.ObjectID, 256)

		optionID := cleanText(rate.ObjectID, 128)
		if optionID != "" {
			if _, dup := seenOptionIDs[optionID]; dup {
				continue
			}
		} else {
			optionID = uniqueFallbackOptionID(code, idx, seenOptionIDs)
		}
		seenOptionIDs[optionID] = struct{}{}

		var deliveryEst *billing.DeliveryEstimate
		if rate.EstimatedDays != nil && *rate.EstimatedDays > 0 {
			days := *rate.EstimatedDays
			if days > MaxDeliveryDays {
				days = MaxDeliveryDays
			}
			tMin, tMax := days, days
			estDate := addBusinessDays(now, days).Format("2006-01-02")
			dMin, dMax := estDate, estDate
			deliveryEst = &billing.DeliveryEstimate{
				TransitDaysMin:       &tMin,
				TransitDaysMax:       &tMax,
				EstimatedDeliveryMin: &dMin,
				EstimatedDeliveryMax: &dMax,
			}
		}

		rated = append(rated, ratedOption{
			option: billing.ShippingQuotedOption{
				OptionID:         optionID,
				Code:             code,
				DisplayName:      displayName,
				Description:      description,
				Carrier:          carrier,
				Service:          service,
				Amount:           catalog.Decimal(normAmount),
				DeliveryEstimate: deliveryEst,
				ProviderRef:      providerRef,
			},
			amount: rat,
		})
	}

	slices.SortStableFunc(rated, func(a, b ratedOption) int {
		if c := a.amount.Cmp(b.amount); c != 0 {
			return c
		}
		if c := cmp.Compare(transitSortKey(a.option.DeliveryEstimate), transitSortKey(b.option.DeliveryEstimate)); c != 0 {
			return c
		}
		if c := strings.Compare(a.option.Code, b.option.Code); c != 0 {
			return c
		}
		if c := strings.Compare(a.option.DisplayName, b.option.DisplayName); c != 0 {
			return c
		}
		return strings.Compare(a.option.OptionID, b.option.OptionID)
	})

	options := make([]billing.ShippingQuotedOption, len(rated))
	for i, r := range rated {
		options[i] = r.option
	}
	return billing.ShippingQuoteResult{
		QuoteID: quoteID,
		Options: options,
	}
}

func selectRateAmount(rate ratePayload, reqCurrency string) (string, bool) {
	if strings.EqualFold(strings.TrimSpace(rate.Currency), reqCurrency) && strings.TrimSpace(rate.Amount) != "" {
		return rate.Amount, true
	}
	if strings.EqualFold(strings.TrimSpace(rate.CurrencyLocal), reqCurrency) && strings.TrimSpace(rate.AmountLocal) != "" {
		return rate.AmountLocal, true
	}
	return "", false
}

func parseNonNegativeDecimal(raw string) (string, *big.Rat, bool) {
	s := strings.TrimSpace(raw)
	if s == "" || strings.HasPrefix(s, "-") || strings.HasPrefix(s, "+") {
		return "", nil, false
	}
	seenDot := false
	seenDigit := false
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if ch >= '0' && ch <= '9' {
			seenDigit = true
			continue
		}
		if ch == '.' && !seenDot {
			seenDot = true
			continue
		}
		return "", nil, false
	}
	if !seenDigit {
		return "", nil, false
	}
	rat, ok := new(big.Rat).SetString(s)
	if !ok || rat.Sign() < 0 {
		return "", nil, false
	}
	return s, rat, true
}

func deriveRateCode(token, carrier, service string) string {
	if slug := slugify(token, 64); slug != "" {
		return slug
	}
	if carrier != "" && service != "" {
		if slug := slugify(carrier+"_"+service, 64); slug != "" {
			return slug
		}
	}
	if slug := slugify(firstNonEmpty(service, carrier), 64); slug != "" {
		return slug
	}
	return "shippo_rate"
}

func deriveDisplayName(carrier, service, code string) string {
	if carrier != "" && service != "" {
		if strings.HasPrefix(strings.ToLower(service), strings.ToLower(carrier)) {
			return cleanText(service, 120)
		}
		return cleanText(carrier+" "+service, 120)
	}
	return cleanText(firstNonEmpty(service, carrier, code), 120)
}

func uniqueFallbackOptionID(code string, idx int, seen map[string]struct{}) string {
	for n := idx; ; n++ {
		cand := truncateUTF8Bytes(fmt.Sprintf("shippo_%s_%d", code, n), 128)
		if _, exists := seen[cand]; !exists {
			return cand
		}
	}
}

func transitSortKey(est *billing.DeliveryEstimate) int {
	if est == nil || est.TransitDaysMin == nil {
		return math.MaxInt
	}
	return *est.TransitDaysMin
}

// addBusinessDays advances start (in UTC) by n business days (Monday-Friday).
func addBusinessDays(start time.Time, n int) time.Time {
	utc := start.UTC()
	cur := time.Date(utc.Year(), utc.Month(), utc.Day(), 0, 0, 0, 0, time.UTC)
	if n <= 0 {
		for cur.Weekday() == time.Saturday || cur.Weekday() == time.Sunday {
			cur = cur.AddDate(0, 0, 1)
		}
		return cur
	}
	for added := 0; added < n; {
		cur = cur.AddDate(0, 0, 1)
		if cur.Weekday() == time.Saturday || cur.Weekday() == time.Sunday {
			continue
		}
		added++
	}
	return cur
}

func slugify(raw string, maxBytes int) string {
	var b strings.Builder
	prevUnderscore := true
	for _, r := range strings.ToLower(strings.TrimSpace(raw)) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			prevUnderscore = false
		} else if !prevUnderscore {
			b.WriteByte('_')
			prevUnderscore = true
		}
	}
	out := strings.Trim(b.String(), "_")
	if len(out) > maxBytes {
		out = strings.TrimRight(out[:maxBytes], "_")
	}
	return out
}

func firstSanitizedMessage(messages []messagePayload, apiKey string) string {
	for _, m := range messages {
		text := cleanText(m.Text, 256)
		if text == "" {
			continue
		}
		if (apiKey != "" && strings.Contains(text, apiKey)) || containsSecretToken(text) {
			continue
		}
		return text
	}
	return ""
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if trimmed := strings.TrimSpace(v); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

func hasControlChars(s string) bool {
	for _, r := range s {
		if unicode.IsControl(r) {
			return true
		}
	}
	return false
}

func cleanText(raw string, maxBytes int) string {
	cleaned := strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, raw)
	cleaned = strings.TrimSpace(cleaned)
	if !utf8.ValidString(cleaned) {
		cleaned = strings.ToValidUTF8(cleaned, "")
	}
	return truncateUTF8Bytes(cleaned, maxBytes)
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
