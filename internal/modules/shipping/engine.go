package shipping

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/currency"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/shared/apperr"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
	"github.com/open-rails/openrails/internal/shippingproviders"
)

const (
	// ExternalQuoteTimeout caps synchronous calls to ShippingCalculator.Quote
	// with headroom for bounded exthttp retries (up to exthttp.ShippingMaxTimeout).
	ExternalQuoteTimeout = 15 * time.Second
	// DefaultQuoteTTLSeconds is the default external shipping quote lifetime (15m).
	DefaultQuoteTTLSeconds = 900
	// MinQuoteTTLSeconds and MaxQuoteTTLSeconds clamp quote lifetimes.
	MinQuoteTTLSeconds = 60
	MaxQuoteTTLSeconds = 86400
)

// LineInput is one priced order line inspected for shipping eligibility.
// Lines with an empty ShippingProfile are digital and incur zero shipping work.
type LineInput struct {
	Position        int
	ProductID       uuid.UUID
	PriceID         billing.PriceID
	ShippingProfile string
	ShippingSpec    *catalog.ShippingSpec
	Description     string
	Quantity        int
	// Amount is the pre-discount line amount in native units.
	Amount int64
	// DiscountAmount is the line-level discount amount in native units.
	DiscountAmount int64
}

// Input is the full context needed to calculate shipping for a preview,
// checkout session, invoice, or physical renewal.
type Input struct {
	MerchantID         uuid.UUID
	CustomerID         *uuid.UUID
	Currency           string
	Destination        *billing.ShippingAddress
	Subtotal           int64
	DiscountAmount     int64
	FreeShippingCoupon bool
	SelectedOptionID   string
	SelectedCode       string
	Lines              []LineInput
	Timezone           string
	Now                time.Time
	// AllowMissingAddress permits a draft view with RequiresShipping=true and
	// zero options when the buyer has not supplied a shipping address yet.
	AllowMissingAddress bool
	// AllowMissingSelection permits returning options without a selected option
	// when settings.DefaultSelection is "none" (e.g. draft checkout preview).
	AllowMissingSelection bool
}

// QuotedOption is one internal shipping method option in native currency units.
type QuotedOption struct {
	OptionID         string                    `json:"option_id"`
	ShippingRateID   *uuid.UUID                `json:"shipping_rate_id,omitempty"`
	Code             string                    `json:"code"`
	DisplayName      string                    `json:"display_name"`
	Description      *string                   `json:"description,omitempty"`
	Carrier          *string                   `json:"carrier,omitempty"`
	Service          *string                   `json:"service,omitempty"`
	Amount           int64                     `json:"amount,string"`
	OriginalAmount   int64                     `json:"original_amount,string"`
	FreeShipping     bool                      `json:"free_shipping,omitempty"`
	DeliveryEstimate *billing.DeliveryEstimate `json:"delivery_estimate,omitempty"`
	ProviderRef      *string                   `json:"provider_ref,omitempty"`
}

// Calculation is the complete result of shipping calculation in native units.
type Calculation struct {
	RequiresShipping bool
	Provider         billing.ShippingProvider
	QuoteID          *string
	ExpiresAt        *time.Time
	Destination      *billing.ShippingAddress
	Options          []QuotedOption
	Selected         *QuotedOption
	ShippingAmount   int64
}

// ErrExternalRecalcNeeded signals that an external shipping calculation's
// inputs changed concurrently between pre-read and row-lock acquisition.
// Callers roll back the transaction and recompute outside Postgres before retrying.
var ErrExternalRecalcNeeded = errors.New("shipping: external shipping inputs changed under lock; recalculate outside transaction")

// Precomputed holds an external shipping quote performed outside any Postgres
// transaction alongside the canonical input fingerprint used to validate it
// after acquiring row locks inside a write transaction.
type Precomputed struct {
	Fingerprint      string
	Calculation      *Calculation
	FallbackToManual bool
}

type precomputedKey struct{}

// WithPrecomputed attaches a precomputed external shipping result to ctx for
// use inside a subsequent write transaction.
func WithPrecomputed(ctx context.Context, p *Precomputed) context.Context {
	if p == nil {
		return ctx
	}
	return context.WithValue(ctx, precomputedKey{}, p)
}

// PrecomputedFromContext retrieves a precomputed external shipping result from ctx.
func PrecomputedFromContext(ctx context.Context) *Precomputed {
	if ctx == nil {
		return nil
	}
	p, _ := ctx.Value(precomputedKey{}).(*Precomputed)
	return p
}

// DefaultSettings returns the zero-overhead default ShippingSettings.
func DefaultSettings() billing.ShippingSettings {
	return billing.ShippingSettings{
		Mode:              billing.ShippingModeNone,
		FallbackOnError:   billing.ShippingFallbackFailClosed,
		FreeShippingBasis: billing.FreeShippingBasisPostDiscount,
		DefaultSelection:  billing.ShippingDefaultCheapest,
		QuoteTTLSeconds:   DefaultQuoteTTLSeconds,
	}
}

// ClampQuoteTTLSeconds clamps ttlSeconds into [MinQuoteTTLSeconds, MaxQuoteTTLSeconds],
// defaulting 0 or negative to DefaultQuoteTTLSeconds.
func ClampQuoteTTLSeconds(ttlSeconds int) int {
	if ttlSeconds <= 0 {
		return DefaultQuoteTTLSeconds
	}
	if ttlSeconds < MinQuoteTTLSeconds {
		return MinQuoteTTLSeconds
	}
	if ttlSeconds > MaxQuoteTTLSeconds {
		return MaxQuoteTTLSeconds
	}
	return ttlSeconds
}

// InputFingerprint produces a deterministic SHA-256 digest of all inputs that
// affect an external shipping quote. It deliberately excludes SelectedOptionID,
// SelectedCode, and Now so switching options on a fresh quote never invalidates
// the precomputed quote.
func InputFingerprint(settings billing.ShippingSettings, in Input) string {
	type fpLine struct {
		Position        int                   `json:"p"`
		ProductID       uuid.UUID             `json:"prod"`
		PriceID         billing.PriceID       `json:"price"`
		ShippingProfile string                `json:"sp"`
		ShippingSpec    *catalog.ShippingSpec `json:"spec,omitempty"`
		Quantity        int                   `json:"q"`
		Amount          int64                 `json:"a"`
		DiscountAmount  int64                 `json:"d"`
	}
	shippable := shippableLines(in.Lines)
	lines := make([]fpLine, len(shippable))
	for i, l := range shippable {
		qty := l.Quantity
		if qty <= 0 {
			qty = 1
		}
		lines[i] = fpLine{
			Position:        l.Position,
			ProductID:       l.ProductID,
			PriceID:         l.PriceID,
			ShippingProfile: strings.TrimSpace(l.ShippingProfile),
			ShippingSpec:    l.ShippingSpec,
			Quantity:        qty,
			Amount:          l.Amount,
			DiscountAmount:  l.DiscountAmount,
		}
	}
	basis := settings.FreeShippingBasis
	if basis == "" {
		basis = billing.FreeShippingBasisPostDiscount
	}
	payload := struct {
		MerchantID             uuid.UUID                 `json:"m"`
		CustomerID             *uuid.UUID                `json:"c,omitempty"`
		Currency               string                    `json:"cur"`
		Origin                 *billing.ShippingAddress  `json:"orig,omitempty"`
		Destination            *billing.ShippingAddress  `json:"dest,omitempty"`
		Subtotal               int64                     `json:"sub"`
		DiscountAmount         int64                     `json:"disc"`
		FreeShippingBasis      billing.FreeShippingBasis `json:"fsb"`
		FreeShippingCoupon     bool                      `json:"fsc"`
		DefaultHandlingDaysMin *int                      `json:"dhmin,omitempty"`
		DefaultHandlingDaysMax *int                      `json:"dhmax,omitempty"`
		Timezone               string                    `json:"tz"`
		Lines                  []fpLine                  `json:"l"`
	}{
		MerchantID:             in.MerchantID,
		CustomerID:             in.CustomerID,
		Currency:               strings.ToUpper(strings.TrimSpace(in.Currency)),
		Origin:                 settings.OriginAddress,
		Destination:            in.Destination,
		Subtotal:               in.Subtotal,
		DiscountAmount:         in.DiscountAmount,
		FreeShippingBasis:      basis,
		FreeShippingCoupon:     in.FreeShippingCoupon,
		DefaultHandlingDaysMin: settings.DefaultHandlingDaysMin,
		DefaultHandlingDaysMax: settings.DefaultHandlingDaysMax,
		Timezone:               strings.TrimSpace(in.Timezone),
		Lines:                  lines,
	}
	raw, _ := json.Marshal(payload)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// PrecomputeExternalShipping evaluates an external ShippingCalculator (or
// ShippingSettings.Webhook when external is nil or returns
// shippingproviders.ErrNoProvider) outside any Postgres transaction. When
// settings.Mode is not "external", no shippable lines exist, or destination is
// nil (with AllowMissingAddress), it returns (nil, nil).
func PrecomputeExternalShipping(ctx context.Context, log *slog.Logger, settings billing.ShippingSettings, external billing.ShippingCalculator, in Input) (*Precomputed, error) {
	shippable := shippableLines(in.Lines)
	if len(shippable) == 0 {
		return nil, nil
	}
	mode := effectiveMode(settings)
	if mode == billing.ShippingModeNone {
		return nil, apperr.New(http.StatusBadRequest, billing.CodeShippingNotConfigured, "Merchant shipping mode is none, but order contains shippable products.")
	}
	if mode != billing.ShippingModeExternal {
		return nil, nil
	}
	if in.Currency == "" || currency.IsUnitCode(in.Currency) {
		return nil, apperr.New(http.StatusBadRequest, billing.CodeMerchantUnitUnsupported, "Shippable products require a registered currency.")
	}
	if in.Destination == nil {
		if in.AllowMissingAddress {
			return nil, nil
		}
		return nil, apperr.New(http.StatusBadRequest, billing.CodeShippingAddressRequired, "A shipping address is required before calculating shipping.").WithParam("shipping_address")
	}

	fp := InputFingerprint(settings, in)
	fallbackManual := settings.FallbackOnError == billing.ShippingFallbackManual

	now := in.Now
	if now.IsZero() {
		now = time.Now().UTC() //openrails:clock default when no clock is supplied
	}
	loc := loadLocation(in.Timezone)

	hasWebhook := settings.Webhook != nil && strings.TrimSpace(settings.Webhook.URL) != ""
	if external == nil && !hasWebhook {
		if fallbackManual {
			if log != nil {
				log.WarnContext(ctx, "external shipping calculator not configured; falling back to manual shipping rates", "merchant_id", in.MerchantID)
			}
			return &Precomputed{Fingerprint: fp, FallbackToManual: true}, nil
		}
		return nil, apperr.New(http.StatusServiceUnavailable, billing.CodeShippingCalculationFailed, "External shipping calculator is not configured.")
	}

	req, err := buildExternalRequest(settings, in, shippable)
	if err != nil {
		return nil, err
	}

	var res billing.ShippingQuoteResult
	var quoteErr error
	useWebhook := external == nil
	if !useWebhook {
		callCtx, cancel := context.WithTimeout(ctx, ExternalQuoteTimeout)
		res, quoteErr = external.Quote(callCtx, req)
		cancel()
		if errors.Is(quoteErr, shippingproviders.ErrNoProvider) {
			useWebhook = true
			quoteErr = nil
		}
	}
	if useWebhook {
		if !hasWebhook {
			if fallbackManual {
				if log != nil {
					log.WarnContext(ctx, "external shipping calculator not configured; falling back to manual shipping rates", "merchant_id", in.MerchantID)
				}
				return &Precomputed{Fingerprint: fp, FallbackToManual: true}, nil
			}
			return nil, apperr.New(http.StatusServiceUnavailable, billing.CodeShippingCalculationFailed, "External shipping calculator is not configured.")
		}
		wh, err := NewWebhookCalculator(*settings.Webhook, WithWebhookClock(func() time.Time { return now }))
		if err != nil {
			if fallbackManual {
				if log != nil {
					log.WarnContext(ctx, "shipping webhook configuration invalid; falling back to manual shipping rates", "error", err, "merchant_id", in.MerchantID)
				}
				return &Precomputed{Fingerprint: fp, FallbackToManual: true}, nil
			}
			return nil, apperr.New(http.StatusServiceUnavailable, billing.CodeShippingCalculationFailed, "External shipping webhook configuration is invalid.")
		}
		timeout := ExternalQuoteTimeout
		if settings.Webhook.TimeoutSeconds > 0 {
			t := settings.Webhook.TimeoutSeconds
			if t < MinWebhookTimeoutSeconds {
				t = MinWebhookTimeoutSeconds
			} else if t > MaxWebhookTimeoutSeconds {
				t = MaxWebhookTimeoutSeconds
			}
			timeout = time.Duration(t) * time.Second
		}
		callCtx, cancel := context.WithTimeout(ctx, timeout)
		res, quoteErr = wh.Quote(callCtx, req)
		cancel()
	}
	if quoteErr != nil {
		if fallbackManual {
			if log != nil {
				log.WarnContext(ctx, "external shipping calculation failed; falling back to manual shipping rates", "error", quoteErr, "merchant_id", in.MerchantID)
			}
			return &Precomputed{Fingerprint: fp, FallbackToManual: true}, nil
		}
		return nil, apperr.New(http.StatusServiceUnavailable, billing.CodeShippingCalculationFailed, "External shipping calculation failed.")
	}

	parsed, err := parseExternalResult(res, settings, in, now, loc)
	if err != nil {
		if fallbackManual {
			if log != nil {
				log.WarnContext(ctx, "external shipping calculation returned invalid result; falling back to manual shipping rates", "error", err, "merchant_id", in.MerchantID)
			}
			return &Precomputed{Fingerprint: fp, FallbackToManual: true}, nil
		}
		return nil, apperr.New(http.StatusServiceUnavailable, billing.CodeShippingCalculationFailed, "External shipping calculation returned an invalid result.")
	}
	return &Precomputed{Fingerprint: fp, Calculation: parsed}, nil
}

// CalculateInTx evaluates shipping inside an open Postgres transaction. For
// shipping.mode="none" and shipping.mode="manual" it runs locally; for
// shipping.mode="external" it NEVER invokes external network I/O and instead
// validates a precomputed quote from ctx (returning ErrExternalRecalcNeeded if
// inputs changed concurrently under lock, or evaluating manual rates if the
// precomputed result fell back to manual).
func CalculateInTx(ctx context.Context, q *gen.Queries, log *slog.Logger, settings billing.ShippingSettings, in Input) (*Calculation, error) {
	shippable := shippableLines(in.Lines)
	if len(shippable) == 0 {
		return &Calculation{
			RequiresShipping: false,
			Provider:         billing.ShippingProviderNone,
		}, nil
	}
	mode := effectiveMode(settings)
	if mode == billing.ShippingModeNone {
		return nil, apperr.New(http.StatusBadRequest, billing.CodeShippingNotConfigured, "Merchant shipping mode is none, but order contains shippable products.")
	}
	if in.Currency == "" || currency.IsUnitCode(in.Currency) {
		return nil, apperr.New(http.StatusBadRequest, billing.CodeMerchantUnitUnsupported, "Shippable products require a registered currency.")
	}
	if in.Destination == nil {
		if in.AllowMissingAddress {
			return &Calculation{
				RequiresShipping: true,
				Provider:         billing.ShippingProvider(mode),
			}, nil
		}
		return nil, apperr.New(http.StatusBadRequest, billing.CodeShippingAddressRequired, "A shipping address is required before calculating shipping.").WithParam("shipping_address")
	}

	switch mode {
	case billing.ShippingModeManual:
		return calculateManualInTx(ctx, q, settings, in, shippable)
	case billing.ShippingModeExternal:
		pre := PrecomputedFromContext(ctx)
		if pre == nil || pre.Fingerprint != InputFingerprint(settings, in) {
			return nil, ErrExternalRecalcNeeded
		}
		if pre.FallbackToManual {
			return calculateManualInTx(ctx, q, settings, in, shippable)
		}
		if pre.Calculation == nil {
			return nil, ErrExternalRecalcNeeded
		}
		cloned := cloneCalculation(pre.Calculation)
		if err := selectOption(settings, in, cloned); err != nil {
			return nil, err
		}
		return cloned, nil
	default:
		return nil, apperr.New(http.StatusBadRequest, billing.CodeShippingNotConfigured, "Unsupported shipping mode.")
	}
}

// Calculate computes shipping outside an open transaction (convenience helper
// for previews and tests). For external mode it invokes PrecomputeExternalShipping
// and then delegates to CalculateInTx.
func Calculate(ctx context.Context, q *gen.Queries, log *slog.Logger, settings billing.ShippingSettings, external billing.ShippingCalculator, in Input) (*Calculation, error) {
	pre, err := PrecomputeExternalShipping(ctx, log, settings, external, in)
	if err != nil {
		return nil, err
	}
	if pre != nil {
		ctx = WithPrecomputed(ctx, pre)
	}
	return CalculateInTx(ctx, q, log, settings, in)
}

func calculateManualInTx(ctx context.Context, q *gen.Queries, settings billing.ShippingSettings, in Input, shippable []LineInput) (*Calculation, error) {
	if q == nil {
		return nil, fmt.Errorf("shipping: database queries required for manual mode")
	}
	candidates, err := q.ListActiveShippingRatesByCurrencyAndCountry(ctx, gen.ListActiveShippingRatesByCurrencyAndCountryParams{
		MerchantID: in.MerchantID,
		Currency:   strings.ToUpper(strings.TrimSpace(in.Currency)),
		Country:    strings.ToUpper(strings.TrimSpace(in.Destination.Country)),
	})
	if err != nil {
		return nil, fmt.Errorf("shipping: list active rates: %w", err)
	}
	now := in.Now
	if now.IsZero() {
		now = time.Now().UTC() //openrails:clock default when no clock is supplied
	}
	loc := loadLocation(in.Timezone)
	options, err := CalculateManualOptions(candidates, settings, in, shippable, now, loc)
	if err != nil {
		return nil, err
	}
	calc := &Calculation{
		RequiresShipping: true,
		Provider:         billing.ShippingProviderManual,
		Destination:      in.Destination,
		Options:          options,
	}
	if err := selectOption(settings, in, calc); err != nil {
		return nil, err
	}
	return calc, nil
}

func selectOption(settings billing.ShippingSettings, in Input, calc *Calculation) error {
	if len(calc.Options) == 0 {
		if in.AllowMissingSelection {
			calc.Selected = nil
			calc.ShippingAmount = 0
			return nil
		}
		return apperr.New(http.StatusUnprocessableEntity, billing.CodeShippingOptionUnavailable, "No shipping options are available for this destination.")
	}

	if selID := strings.TrimSpace(in.SelectedOptionID); selID != "" {
		for i := range calc.Options {
			if calc.Options[i].OptionID == selID {
				opt := calc.Options[i]
				calc.Selected = &opt
				calc.ShippingAmount = opt.Amount
				return nil
			}
		}
		return apperr.New(http.StatusUnprocessableEntity, billing.CodeShippingOptionUnavailable, "The selected shipping option is not available.").WithParam("shipping_option_id")
	}

	if selCode := strings.TrimSpace(in.SelectedCode); selCode != "" {
		bestIdx := -1
		for i := range calc.Options {
			if calc.Options[i].Code == selCode {
				if bestIdx < 0 || calc.Options[i].Amount < calc.Options[bestIdx].Amount {
					bestIdx = i
				}
			}
		}
		if bestIdx >= 0 {
			opt := calc.Options[bestIdx]
			calc.Selected = &opt
			calc.ShippingAmount = opt.Amount
			return nil
		}
	}

	def := settings.DefaultSelection
	if def == "" {
		def = billing.ShippingDefaultCheapest
	}
	switch def {
	case billing.ShippingDefaultCheapest:
		bestIdx := 0
		for i := 1; i < len(calc.Options); i++ {
			if calc.Options[i].Amount < calc.Options[bestIdx].Amount {
				bestIdx = i
			}
		}
		opt := calc.Options[bestIdx]
		calc.Selected = &opt
		calc.ShippingAmount = opt.Amount
		return nil
	case billing.ShippingDefaultFirst:
		opt := calc.Options[0]
		calc.Selected = &opt
		calc.ShippingAmount = opt.Amount
		return nil
	case billing.ShippingDefaultNone:
		if in.AllowMissingSelection {
			calc.Selected = nil
			calc.ShippingAmount = 0
			return nil
		}
		return apperr.New(http.StatusBadRequest, billing.CodeShippingOptionRequired, "A shipping option must be selected.").WithParam("shipping_option_id")
	default:
		return apperr.New(http.StatusBadRequest, billing.CodeShippingOptionRequired, "A shipping option must be selected.").WithParam("shipping_option_id")
	}
}

func buildExternalRequest(settings billing.ShippingSettings, in Input, shippable []LineInput) (billing.ShippingQuoteRequest, error) {
	cur := strings.ToUpper(strings.TrimSpace(in.Currency))
	subtotal := in.Subtotal
	discount := in.DiscountAmount
	if subtotal == 0 && discount == 0 {
		for _, l := range shippable {
			subtotal += l.Amount
			discount += l.DiscountAmount
		}
	}
	subDec, err := moneyutil.FormatMoney(subtotal, cur)
	if err != nil {
		return billing.ShippingQuoteRequest{}, fmt.Errorf("shipping: format subtotal: %w", err)
	}
	discDec, err := moneyutil.FormatMoney(discount, cur)
	if err != nil {
		return billing.ShippingQuoteRequest{}, fmt.Errorf("shipping: format discount: %w", err)
	}
	lines := make([]billing.ShippingQuoteLine, 0, len(shippable))
	for _, l := range shippable {
		amtDec, err := moneyutil.FormatMoney(l.Amount, cur)
		if err != nil {
			return billing.ShippingQuoteRequest{}, fmt.Errorf("shipping: format line amount: %w", err)
		}
		lDiscDec, err := moneyutil.FormatMoney(l.DiscountAmount, cur)
		if err != nil {
			return billing.ShippingQuoteRequest{}, fmt.Errorf("shipping: format line discount: %w", err)
		}
		qty := l.Quantity
		if qty <= 0 {
			qty = 1
		}
		lines = append(lines, billing.ShippingQuoteLine{
			Position:        l.Position,
			ProductID:       billing.ProductID(l.ProductID),
			PriceID:         l.PriceID,
			ShippingProfile: strings.TrimSpace(l.ShippingProfile),
			ShippingSpec:    l.ShippingSpec,
			Description:     l.Description,
			Quantity:        qty,
			Amount:          amtDec,
			DiscountAmount:  lDiscDec,
		})
	}
	var custID *billing.CustomerID
	if in.CustomerID != nil && *in.CustomerID != uuid.Nil {
		id := billing.CustomerID(*in.CustomerID)
		custID = &id
	}
	basis := settings.FreeShippingBasis
	if basis == "" {
		basis = billing.FreeShippingBasisPostDiscount
	}
	return billing.ShippingQuoteRequest{
		MerchantID:        billing.MerchantID(in.MerchantID),
		CustomerID:        custID,
		Currency:          catalog.Currency(cur),
		Origin:            settings.OriginAddress,
		Destination:       *in.Destination,
		Subtotal:          subDec,
		DiscountAmount:    discDec,
		FreeShippingBasis: basis,
		Lines:             lines,
	}, nil
}

func parseExternalResult(res billing.ShippingQuoteResult, settings billing.ShippingSettings, in Input, now time.Time, loc *time.Location) (*Calculation, error) {
	cur := strings.ToUpper(strings.TrimSpace(in.Currency))
	out := &Calculation{
		RequiresShipping: true,
		Provider:         billing.ShippingProviderExternal,
		Destination:      in.Destination,
	}
	if !validTextNoNUL(res.QuoteID) {
		return nil, fmt.Errorf("quote_id must be valid UTF-8 without NUL bytes")
	}
	if qid := strings.TrimSpace(res.QuoteID); qid != "" {
		if len(qid) > 128 {
			return nil, fmt.Errorf("quote_id must be at most 128 bytes")
		}
		out.QuoteID = &qid
	}

	ttlSec := ClampQuoteTTLSeconds(settings.QuoteTTLSeconds)
	maxExpiry := now.Add(time.Duration(ttlSec) * time.Second)
	minExpiry := now.Add(time.Duration(MinQuoteTTLSeconds) * time.Second)
	var expiresAt time.Time
	if res.ExpiresAt == nil {
		expiresAt = maxExpiry
	} else {
		exp := res.ExpiresAt.UTC()
		if !exp.After(now) {
			return nil, fmt.Errorf("shipping quote is already expired")
		}
		if exp.After(maxExpiry) {
			exp = maxExpiry
		} else if exp.Before(minExpiry) {
			exp = minExpiry
		}
		expiresAt = exp
	}
	out.ExpiresAt = &expiresAt

	seenIDs := make(map[string]struct{}, len(res.Options))
	options := make([]QuotedOption, 0, len(res.Options))
	for i, opt := range res.Options {
		if !validTextNoNUL(opt.OptionID) {
			return nil, fmt.Errorf("option %d option_id must be valid UTF-8 without NUL bytes", i)
		}
		optID := strings.TrimSpace(opt.OptionID)
		if optID == "" || len(optID) > 128 {
			return nil, fmt.Errorf("option %d invalid option_id", i)
		}
		if _, dup := seenIDs[optID]; dup {
			return nil, fmt.Errorf("option %d duplicate option_id %q", i, optID)
		}
		seenIDs[optID] = struct{}{}

		if !validTextNoNUL(opt.Code) {
			return nil, fmt.Errorf("option %d code must be valid UTF-8 without NUL bytes", i)
		}
		code := strings.TrimSpace(opt.Code)
		if code == "" || len(code) > 64 {
			return nil, fmt.Errorf("option %d invalid code", i)
		}

		if !validTextNoNUL(opt.DisplayName) {
			return nil, fmt.Errorf("option %d display_name must be valid UTF-8 without NUL bytes", i)
		}
		name := strings.TrimSpace(opt.DisplayName)
		if name == "" || len(name) > 120 {
			return nil, fmt.Errorf("option %d invalid display_name", i)
		}

		desc, err := validateOptionalExternalText(opt.Description, 240, fmt.Sprintf("option %d description", i))
		if err != nil {
			return nil, err
		}
		carrier, err := validateOptionalExternalText(opt.Carrier, 64, fmt.Sprintf("option %d carrier", i))
		if err != nil {
			return nil, err
		}
		service, err := validateOptionalExternalText(opt.Service, 120, fmt.Sprintf("option %d service", i))
		if err != nil {
			return nil, err
		}
		providerRef, err := validateOptionalExternalText(opt.ProviderRef, 256, fmt.Sprintf("option %d provider_ref", i))
		if err != nil {
			return nil, err
		}

		if strings.TrimSpace(string(opt.Amount)) == "" {
			return nil, fmt.Errorf("option %d amount is required", i)
		}
		rawAmt, err := moneyutil.ParseMoney(cur, opt.Amount)
		if err != nil || rawAmt < 0 {
			return nil, fmt.Errorf("option %d invalid amount %q", i, opt.Amount)
		}
		if curInfo, ok := moneyutil.LookupCurrency(cur); ok && curInfo.Kind == "fiat" {
			if _, err := moneyutil.NativeToRailMinorExact(cur, rawAmt); err != nil {
				return nil, fmt.Errorf("option %d amount %q not exact minor unit: %w", i, opt.Amount, err)
			}
		}

		est, err := normalizeExternalDeliveryEstimate(opt.DeliveryEstimate, settings, now, loc, i)
		if err != nil {
			return nil, err
		}

		finalAmt := rawAmt
		freeShipping := false
		if in.FreeShippingCoupon {
			finalAmt = 0
			freeShipping = true
		}

		options = append(options, QuotedOption{
			OptionID:         optID,
			Code:             code,
			DisplayName:      name,
			Description:      desc,
			Carrier:          carrier,
			Service:          service,
			Amount:           finalAmt,
			OriginalAmount:   rawAmt,
			FreeShipping:     freeShipping,
			DeliveryEstimate: est,
			ProviderRef:      providerRef,
		})
	}
	out.Options = options
	return out, nil
}

func normalizeExternalDeliveryEstimate(in *billing.DeliveryEstimate, settings billing.ShippingSettings, now time.Time, loc *time.Location, idx int) (*billing.DeliveryEstimate, error) {
	if in == nil {
		return nil, nil
	}
	if err := ValidateDayRange(in.HandlingDaysMin, in.HandlingDaysMax, fmt.Sprintf("option[%d].handling_days_min", idx), fmt.Sprintf("option[%d].handling_days_max", idx)); err != nil {
		return nil, err
	}
	if err := ValidateDayRange(in.TransitDaysMin, in.TransitDaysMax, fmt.Sprintf("option[%d].transit_days_min", idx), fmt.Sprintf("option[%d].transit_days_max", idx)); err != nil {
		return nil, err
	}
	var estMin, estMax *string
	if in.EstimatedDeliveryMin != nil {
		if !validTextNoNUL(*in.EstimatedDeliveryMin) {
			return nil, fmt.Errorf("option %d estimated_delivery_min invalid UTF-8", idx)
		}
		s := strings.TrimSpace(*in.EstimatedDeliveryMin)
		if s != "" {
			if _, err := time.Parse("2006-01-02", s); err != nil {
				return nil, fmt.Errorf("option %d estimated_delivery_min must be YYYY-MM-DD", idx)
			}
			estMin = &s
		}
	}
	if in.EstimatedDeliveryMax != nil {
		if !validTextNoNUL(*in.EstimatedDeliveryMax) {
			return nil, fmt.Errorf("option %d estimated_delivery_max invalid UTF-8", idx)
		}
		s := strings.TrimSpace(*in.EstimatedDeliveryMax)
		if s != "" {
			if _, err := time.Parse("2006-01-02", s); err != nil {
				return nil, fmt.Errorf("option %d estimated_delivery_max must be YYYY-MM-DD", idx)
			}
			estMax = &s
		}
	}
	if estMin != nil && estMax != nil && *estMin > *estMax {
		return nil, fmt.Errorf("option %d estimated_delivery_min must be <= estimated_delivery_max", idx)
	}

	hMin, hMax := in.HandlingDaysMin, in.HandlingDaysMax
	if hMin == nil && hMax == nil {
		hMin = settings.DefaultHandlingDaysMin
		hMax = settings.DefaultHandlingDaysMax
	}
	out := &billing.DeliveryEstimate{
		HandlingDaysMin:      cloneIntPtr(hMin),
		HandlingDaysMax:      cloneIntPtr(hMax),
		TransitDaysMin:       cloneIntPtr(in.TransitDaysMin),
		TransitDaysMax:       cloneIntPtr(in.TransitDaysMax),
		EstimatedDeliveryMin: estMin,
		EstimatedDeliveryMax: estMax,
		Guaranteed:           in.Guaranteed,
	}
	if out.EstimatedDeliveryMin == nil && out.EstimatedDeliveryMax == nil && (out.TransitDaysMin != nil || out.TransitDaysMax != nil) {
		computed := ComputeDeliveryWindow(now, loc, out.HandlingDaysMin, out.HandlingDaysMax, out.TransitDaysMin, out.TransitDaysMax)
		if computed != nil {
			out.EstimatedDeliveryMin = computed.EstimatedDeliveryMin
			out.EstimatedDeliveryMax = computed.EstimatedDeliveryMax
		}
	}
	return out, nil
}

func validateOptionalExternalText(raw string, maxBytes int, field string) (*string, error) {
	if !validTextNoNUL(raw) {
		return nil, fmt.Errorf("%s must be valid UTF-8 without NUL bytes", field)
	}
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil, nil
	}
	if len(s) > maxBytes {
		return nil, fmt.Errorf("%s exceeds %d bytes", field, maxBytes)
	}
	return &s, nil
}

func validTextNoNUL(s string) bool {
	return utf8.ValidString(s) && !strings.ContainsRune(s, 0)
}

func effectiveMode(settings billing.ShippingSettings) billing.ShippingMode {
	if settings.Mode == "" {
		return billing.ShippingModeNone
	}
	return settings.Mode
}

func shippableLines(lines []LineInput) []LineInput {
	var out []LineInput
	for _, l := range lines {
		if strings.TrimSpace(l.ShippingProfile) != "" {
			out = append(out, l)
		}
	}
	return out
}

func loadLocation(tz string) *time.Location {
	tz = strings.TrimSpace(tz)
	if tz == "" || tz == "UTC" {
		return time.UTC
	}
	loc, err := time.LoadLocation(tz)
	if err != nil {
		return time.UTC
	}
	return loc
}

func cloneCalculation(c *Calculation) *Calculation {
	if c == nil {
		return nil
	}
	cp := *c
	cp.Options = slices.Clone(c.Options)
	if c.Selected != nil {
		sel := *c.Selected
		cp.Selected = &sel
	}
	return &cp
}

// WireShippingRate converts a DB billing.shipping_rates row into wire
// billing.ShippingRate using major-unit decimals for its currency.
func WireShippingRate(r gen.BillingShippingRate) (billing.ShippingRate, error) {
	base, err := moneyutil.FormatMoney(r.BaseAmount, r.Currency)
	if err != nil {
		return billing.ShippingRate{}, fmt.Errorf("shipping rate %s base_amount: %w", r.ID, err)
	}
	extra, err := moneyutil.FormatMoney(r.PerExtraUnitAmount, r.Currency)
	if err != nil {
		return billing.ShippingRate{}, fmt.Errorf("shipping rate %s per_extra_unit_amount: %w", r.ID, err)
	}
	free, err := moneyutil.FormatMoneyPtr(r.FreeThresholdAmount, r.Currency)
	if err != nil {
		return billing.ShippingRate{}, fmt.Errorf("shipping rate %s free_threshold_amount: %w", r.ID, err)
	}
	return billing.ShippingRate{
		ID:                  billing.ShippingRateID(r.ID),
		Code:                r.Code,
		DisplayName:         r.DisplayName,
		Description:         r.Description,
		ShippingProfile:     r.ShippingProfile,
		Currency:            catalog.Currency(r.Currency),
		Country:             r.Country,
		State:               r.State,
		PostalCodePrefix:    r.PostalCodePrefix,
		BaseAmount:          base,
		PerExtraUnitAmount:  extra,
		FreeThresholdAmount: free,
		HandlingDaysMin:     int32PtrToIntPtr(r.HandlingDaysMin),
		HandlingDaysMax:     int32PtrToIntPtr(r.HandlingDaysMax),
		TransitDaysMin:      int32PtrToIntPtr(r.TransitDaysMin),
		TransitDaysMax:      int32PtrToIntPtr(r.TransitDaysMax),
		Active:              r.Active,
		CreatedAt:           r.CreatedAt,
		UpdatedAt:           r.UpdatedAt,
	}, nil
}

// WireQuotedOptions converts internal QuotedOption slices to wire
// []billing.ShippingQuotedOption (always non-nil).
func WireQuotedOptions(money *moneyutil.Wire, cur string, opts []QuotedOption) []billing.ShippingQuotedOption {
	if len(opts) == 0 {
		return []billing.ShippingQuotedOption{}
	}
	out := make([]billing.ShippingQuotedOption, 0, len(opts))
	for _, o := range opts {
		var desc, carrier, service, pref string
		if o.Description != nil {
			desc = *o.Description
		}
		if o.Carrier != nil {
			carrier = *o.Carrier
		}
		if o.Service != nil {
			service = *o.Service
		}
		if o.ProviderRef != nil {
			pref = *o.ProviderRef
		}
		out = append(out, billing.ShippingQuotedOption{
			OptionID:         o.OptionID,
			Code:             o.Code,
			DisplayName:      o.DisplayName,
			Description:      desc,
			Carrier:          carrier,
			Service:          service,
			Amount:           money.Amount(o.Amount, cur),
			DeliveryEstimate: o.DeliveryEstimate,
			ProviderRef:      pref,
		})
	}
	return out
}

// WireSnapshot builds a wire billing.ShippingSnapshot from a Calculation's
// selected option, or returns nil when no option is selected.
func WireSnapshot(money *moneyutil.Wire, cur string, calc *Calculation) *billing.ShippingSnapshot {
	if calc == nil || calc.Selected == nil {
		return nil
	}
	snap := StoredSnapshotFromCalculation(calc)
	return WireStoredSnapshot(money, cur, snap)
}

// CachedOptionsMatchFreeShipping reports whether cached shipping options are
// consistent with the current free_shipping discount state. When
// wantFreeShipping is true, every cached option must already reflect zero-cost
// free shipping; when false, any cached option carrying a waived amount is
// invalidated so rates are recalculated without the revoked coupon.
func CachedOptionsMatchFreeShipping(opts []QuotedOption, wantFreeShipping bool) bool {
	if len(opts) == 0 {
		return false
	}
	if wantFreeShipping {
		for _, o := range opts {
			if !o.FreeShipping || o.Amount != 0 {
				return false
			}
		}
		return true
	}
	for _, o := range opts {
		if o.FreeShipping && o.Amount == 0 && o.OriginalAmount > 0 {
			return false
		}
	}
	return true
}

// StoredSnapshot is the native-unit JSONB representation persisted in
// checkout_sessions.shipping_option and invoices.shipping_option.
type StoredSnapshot struct {
	Provider billing.ShippingProvider `json:"provider"`
	QuoteID  *string                  `json:"quote_id,omitempty"`
	QuotedOption
}

// StoredSnapshotFromCalculation builds a StoredSnapshot from a Calculation's
// selected option, or returns nil when no option is selected.
func StoredSnapshotFromCalculation(calc *Calculation) *StoredSnapshot {
	if calc == nil || calc.Selected == nil {
		return nil
	}
	return &StoredSnapshot{
		Provider:     calc.Provider,
		QuoteID:      calc.QuoteID,
		QuotedOption: *calc.Selected,
	}
}

// WireStoredSnapshot converts a stored JSONB shipping_option snapshot to the
// wire billing.ShippingSnapshot struct.
func WireStoredSnapshot(money *moneyutil.Wire, cur string, s *StoredSnapshot) *billing.ShippingSnapshot {
	if s == nil {
		return nil
	}
	var rateID *billing.ShippingRateID
	if s.ShippingRateID != nil {
		id := billing.ShippingRateID(*s.ShippingRateID)
		rateID = &id
	}
	var orig *catalog.Decimal
	if s.OriginalAmount != s.Amount {
		d := money.Amount(s.OriginalAmount, cur)
		orig = &d
	}
	return &billing.ShippingSnapshot{
		Provider:         s.Provider,
		QuoteID:          s.QuoteID,
		ShippingRateID:   rateID,
		OptionID:         s.OptionID,
		Code:             s.Code,
		DisplayName:      s.DisplayName,
		Description:      s.Description,
		Carrier:          s.Carrier,
		Service:          s.Service,
		Amount:           money.Amount(s.Amount, cur),
		OriginalAmount:   orig,
		FreeShipping:     s.FreeShipping,
		DeliveryEstimate: s.DeliveryEstimate,
		ProviderRef:      s.ProviderRef,
	}
}

// SelectFromCachedOptions chooses a shipping option from previously quoted
// cached options without invoking any external carrier or DB query.
func SelectFromCachedOptions(settings billing.ShippingSettings, cached []QuotedOption, selectedOptionID, selectedCode string, allowMissing bool) (*QuotedOption, error) {
	calc := &Calculation{
		RequiresShipping: true,
		Options:          slices.Clone(cached),
	}
	if err := selectOption(settings, Input{
		SelectedOptionID:      selectedOptionID,
		SelectedCode:          selectedCode,
		AllowMissingSelection: allowMissing,
	}, calc); err != nil {
		return nil, err
	}
	return calc.Selected, nil
}

// ParseStoredAddress unmarshals a nullable JSONB shipping_address or
// billing_address column.
func ParseStoredAddress(raw []byte) *billing.ShippingAddress {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	var addr billing.ShippingAddress
	if err := json.Unmarshal(raw, &addr); err != nil || strings.TrimSpace(addr.Country) == "" {
		return nil
	}
	return &addr
}

// ParseStoredOptions unmarshals a nullable JSONB shipping_options column.
func ParseStoredOptions(raw []byte) []QuotedOption {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	var opts []QuotedOption
	if err := json.Unmarshal(raw, &opts); err != nil {
		return nil
	}
	return opts
}

// ParseStoredSnapshot unmarshals a nullable JSONB shipping_option column.
func ParseStoredSnapshot(raw []byte) *StoredSnapshot {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	var snap StoredSnapshot
	if err := json.Unmarshal(raw, &snap); err != nil || strings.TrimSpace(snap.OptionID) == "" {
		return nil
	}
	return &snap
}

// MarshalOptionalJSON marshals v to JSON bytes or returns nil when v is nil or
// an empty slice/typed-nil pointer.
func MarshalOptionalJSON(v any) ([]byte, error) {
	if v == nil {
		return nil, nil
	}
	switch x := v.(type) {
	case *billing.ShippingAddress:
		if x == nil {
			return nil, nil
		}
	case *StoredSnapshot:
		if x == nil {
			return nil, nil
		}
	case []QuotedOption:
		if len(x) == 0 {
			return nil, nil
		}
	}
	return json.Marshal(v)
}

// AddressFromCustomerAddress builds a ShippingAddress from a saved
// billing.customer_addresses row.
func AddressFromCustomerAddress(row gen.BillingCustomerAddress) (*billing.ShippingAddress, error) {
	var postal billing.PostalAddress
	if err := json.Unmarshal(row.Address, &postal); err != nil {
		return nil, fmt.Errorf("shipping: decode customer address %s: %w", row.ID, err)
	}
	var phone string
	if row.Phone != nil {
		phone = *row.Phone
	}
	return &billing.ShippingAddress{
		RecipientName: row.RecipientName,
		Line1:         postal.Line1,
		Line2:         postal.Line2,
		City:          postal.City,
		State:         postal.State,
		PostalCode:    postal.PostalCode,
		Country:       postal.Country,
		Phone:         phone,
	}, nil
}

// LoadDefaultCustomerAddress looks up the customer's default_address_id from
// billing.customer_addresses and returns it as a normalized ShippingAddress, or
// (nil, nil) if the customer has no default address or the saved address lacks
// a required shipping field (such as city).
func LoadDefaultCustomerAddress(ctx context.Context, q *gen.Queries, merchantID, customerID uuid.UUID) (*billing.ShippingAddress, error) {
	if q == nil || customerID == uuid.Nil {
		return nil, nil
	}
	defID, err := q.GetCustomerDefaultAddressID(ctx, gen.GetCustomerDefaultAddressIDParams{
		MerchantID: merchantID,
		CustomerID: customerID,
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	if defID == nil || *defID == uuid.Nil {
		return nil, nil
	}
	row, err := q.GetCustomerAddress(ctx, gen.GetCustomerAddressParams{
		MerchantID: merchantID,
		CustomerID: customerID,
		ID:         *defID,
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	addr, err := AddressFromCustomerAddress(row)
	if err != nil {
		return nil, err
	}
	norm, err := NormalizeAddress(addr, "shipping_address")
	if err != nil {
		// Saved postal address may omit city; treat as incomplete rather than
		// failing checkout creation.
		return nil, nil
	}
	return norm, nil
}

// ResolveCustomerAddress loads a specific saved customer address by ID and
// normalizes it as a ShippingAddress (returning 404 resource_not_found if not
// found for this customer).
func ResolveCustomerAddress(ctx context.Context, q *gen.Queries, merchantID, customerID, addressID uuid.UUID) (*billing.ShippingAddress, error) {
	if q == nil || customerID == uuid.Nil || addressID == uuid.Nil {
		return nil, apperr.New(http.StatusNotFound, billing.CodeResourceNotFound, "Customer address not found.").WithParam("shipping_address_id")
	}
	row, err := q.GetCustomerAddress(ctx, gen.GetCustomerAddressParams{
		MerchantID: merchantID,
		CustomerID: customerID,
		ID:         addressID,
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, apperr.New(http.StatusNotFound, billing.CodeResourceNotFound, "Customer address not found.").WithParam("shipping_address_id")
		}
		return nil, err
	}
	addr, err := AddressFromCustomerAddress(row)
	if err != nil {
		return nil, err
	}
	return NormalizeAddress(addr, "shipping_address_id")
}
