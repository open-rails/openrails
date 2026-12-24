package tax

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/currency"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/presence"
	"github.com/open-rails/openrails/internal/shared/apperr"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

// ExternalCalculateTimeout caps synchronous calls to TaxCalculator.Calculate,
// matching exthttp.DefaultTimeout so the outer deadline does not prematurely
// cut off provider requests.
const ExternalCalculateTimeout = 10 * time.Second

// LineInput is one post-discount taxable line passed into Calculate.
type LineInput struct {
	Position    int
	ProductID   uuid.UUID
	ProductKey  string
	PriceID     billing.PriceID
	TaxCode     string
	Description string
	Quantity    int
	// TaxableAmount is line.Amount - line.DiscountAmount (discount-before-tax).
	TaxableAmount int64
}

// Input is the full context needed to calculate tax for a checkout, invoice, or renewal.
type Input struct {
	MerchantID    uuid.UUID
	CustomerID    uuid.UUID
	Currency      string
	CalculatedAt  time.Time
	CustomerIP    string
	CustomerName  string
	CustomerEmail string
	// SettlementCurrency overrides the settlement currency reported to external
	// calculators when it differs from Currency (for example a USD-denominated
	// Solana subscription settled in USDC).
	SettlementCurrency string
	// BehaviorOverride optionally overrides settings.DefaultBehavior (for
	// example when a capped fixed-ceiling pull falls back to TaxBehaviorInclusive).
	BehaviorOverride billing.TaxBehavior
	// RequireInclusiveOnly rejects non-zero exclusive tax from the external
	// calculator (used only when an on-chain pull ceiling prevents adding
	// exclusive tax on top of the authorized amount).
	RequireInclusiveOnly bool
	// Valuator resolves non-fiat settlement currencies (e.g. SOL) to USD at sale
	// time for external tax calculation.
	Valuator      AssetValuator
	Address       *billing.TaxAddress
	CustomerTaxID *billing.TaxID
	TaxExempt     billing.TaxExempt
	Lines         []LineInput
	// ShippingAmount is the selected shipping charge in native currency units.
	ShippingAmount int64
	// ShippingTaxable is retained in InputFingerprint for shipping taxability tracking.
	ShippingTaxable bool
	// ShippingTaxCode is the optional vendor-neutral tax category code passed to
	// external TaxCalculators for ShippingAmount (from MerchantSettings.Shipping.TaxCode).
	ShippingTaxCode string
	// AllowMissingAddress permits a zero-tax draft view when settings.RequireAddress
	// is true and the customer has not yet supplied a tax address. Checkout
	// freeze and explicit previews always keep this false.
	AllowMissingAddress bool
}

// CalculatedTaxLine is one internal tax breakdown line in native units.
type CalculatedTaxLine struct {
	Position         int                      `json:"position"`
	LinePosition     *int                     `json:"line_position,omitempty"`
	DisplayName      string                   `json:"display_name"`
	Jurisdiction     *string                  `json:"jurisdiction,omitempty"`
	TaxType          billing.TaxType          `json:"tax_type"`
	RatePPM          int                      `json:"rate_ppm"`
	Inclusive        bool                     `json:"inclusive"`
	TaxableAmount    int64                    `json:"taxable_amount,string"`
	TaxAmount        int64                    `json:"tax_amount,string"`
	TaxabilityReason billing.TaxabilityReason `json:"taxability_reason"`
	ProviderRef      *string                  `json:"provider_ref,omitempty"`
}

// Calculation is the complete result of a tax calculation in native units.
type Calculation struct {
	Provider           billing.TaxProvider
	ProviderKey        *string
	Behavior           *billing.TaxBehavior
	Valuation          *billing.TaxValuation
	CalculationID      *string
	Address            *billing.TaxAddress
	CustomerTaxID      *billing.TaxID
	TaxExempt          billing.TaxExempt
	TaxAmount          int64
	TaxInclusiveAmount int64
	LineTaxAmounts     map[int]int64
	LineInclusiveTax   map[int]int64
	Lines              []CalculatedTaxLine
}

// ErrExternalRecalcNeeded signals that an external tax calculation's inputs
// changed concurrently between pre-read and row-lock acquisition. Callers
// roll back the transaction and recompute outside Postgres before retrying.
var ErrExternalRecalcNeeded = errors.New("tax: external tax inputs changed under lock; recalculate outside transaction")

// Precomputed holds an external tax calculation performed outside any Postgres
// transaction alongside the canonical input fingerprint used to validate it
// after acquiring row locks inside a write transaction.
type Precomputed struct {
	Fingerprint string
	Calculation *Calculation
}

type precomputedKey struct{}

// WithPrecomputed attaches a precomputed external tax result to ctx for use
// inside a subsequent write transaction. Results attached before it stay: a
// transaction that calculates several (one per renewal a usage close
// consolidates) finds each by its input fingerprint.
func WithPrecomputed(ctx context.Context, p *Precomputed) context.Context {
	if p == nil {
		return ctx
	}
	held, _ := ctx.Value(precomputedKey{}).([]*Precomputed)
	return context.WithValue(ctx, precomputedKey{}, append(held[:len(held):len(held)], p))
}

// precomputed is the result attached to ctx for inputs with fingerprint.
func precomputed(ctx context.Context, fingerprint string) *Calculation {
	held, _ := ctx.Value(precomputedKey{}).([]*Precomputed)
	for i := len(held) - 1; i >= 0; i-- {
		if held[i].Calculation != nil && held[i].Fingerprint == fingerprint {
			return held[i].Calculation
		}
	}
	return nil
}

// CustomerIPFromContext returns the verified client IP attached to ctx by the
// route gate, or "" when absent.
func CustomerIPFromContext(ctx context.Context) string {
	if addr, ok := presence.Address(ctx); ok && addr.IsValid() {
		return addr.String()
	}
	return ""
}

// LoadCustomerContact reads a customer's kept display name and email from
// billing.customer_contacts for external tax requests (best-effort: absent
// contacts return empty strings).
func LoadCustomerContact(ctx context.Context, q *gen.Queries, merchantID, customerID uuid.UUID) (name, email string) {
	if q == nil || merchantID == uuid.Nil || customerID == uuid.Nil {
		return "", ""
	}
	rows, err := q.ListCustomerContacts(ctx, gen.ListCustomerContactsParams{
		MerchantID:  merchantID,
		CustomerIds: []uuid.UUID{customerID},
	})
	if err != nil || len(rows) == 0 {
		return "", ""
	}
	c := rows[0]
	if c.DisplayName != nil {
		name = strings.TrimSpace(*c.DisplayName)
	}
	if name == "" && c.UserName != nil {
		name = strings.TrimSpace(*c.UserName)
	}
	if c.Email != nil {
		email = strings.TrimSpace(*c.Email)
	}
	return name, email
}

// InputFingerprint produces a deterministic SHA-256 digest of all inputs that
// affect an external tax calculation.
func InputFingerprint(in Input) string {
	type fpLine struct {
		Position      int             `json:"p"`
		ProductID     uuid.UUID       `json:"prod"`
		ProductKey    string          `json:"pk,omitempty"`
		PriceID       billing.PriceID `json:"price"`
		TaxCode       string          `json:"tc"`
		Quantity      int             `json:"q"`
		TaxableAmount int64           `json:"a"`
	}
	lines := make([]fpLine, len(in.Lines))
	for i, l := range in.Lines {
		lines[i] = fpLine{
			Position:      l.Position,
			ProductID:     l.ProductID,
			ProductKey:    strings.TrimSpace(l.ProductKey),
			PriceID:       l.PriceID,
			TaxCode:       l.TaxCode,
			Quantity:      l.Quantity,
			TaxableAmount: l.TaxableAmount,
		}
	}
	payload := struct {
		MerchantID         uuid.UUID           `json:"m"`
		CustomerID         uuid.UUID           `json:"c"`
		Currency           string              `json:"cur"`
		SettlementCurrency string              `json:"scur,omitempty"`
		BehaviorOverride   billing.TaxBehavior `json:"beh,omitempty"`
		CustomerIP         string              `json:"ip,omitempty"`
		CustomerName       string              `json:"cn,omitempty"`
		CustomerEmail      string              `json:"ce,omitempty"`
		Address            *billing.TaxAddress `json:"addr"`
		CustomerTaxID      *billing.TaxID      `json:"tid"`
		TaxExempt          billing.TaxExempt   `json:"ex"`
		ShippingAmount     int64               `json:"sa,omitempty"`
		ShippingTaxable    bool                `json:"st,omitempty"`
		ShippingTaxCode    string              `json:"stc,omitempty"`
		Lines              []fpLine            `json:"l"`
	}{
		MerchantID:         in.MerchantID,
		CustomerID:         in.CustomerID,
		Currency:           strings.ToUpper(strings.TrimSpace(in.Currency)),
		SettlementCurrency: strings.ToUpper(strings.TrimSpace(in.SettlementCurrency)),
		BehaviorOverride:   in.BehaviorOverride,
		CustomerIP:         strings.TrimSpace(in.CustomerIP),
		CustomerName:       strings.TrimSpace(in.CustomerName),
		CustomerEmail:      strings.TrimSpace(in.CustomerEmail),
		Address:            in.Address,
		CustomerTaxID:      in.CustomerTaxID,
		TaxExempt:          in.TaxExempt,
		ShippingAmount:     in.ShippingAmount,
		ShippingTaxable:    in.ShippingTaxable,
		ShippingTaxCode:    strings.TrimSpace(in.ShippingTaxCode),
		Lines:              lines,
	}
	raw, _ := json.Marshal(payload)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func checkRetiredTaxMode(mode billing.TaxMode) error {
	if strings.EqualFold(strings.TrimSpace(string(mode)), "manual") {
		return apperr.Invalidf("tax.mode %q was retired; configure %q or %q with an external tax provider", mode, billing.TaxModeNone, billing.TaxModeExternal).WithParam("tax.mode")
	}
	return nil
}

// CalculateInTx evaluates tax inside an open Postgres transaction. For
// tax.mode="none" it returns immediately with zero queries; for
// tax.mode="external" it NEVER invokes external network I/O and instead
// validates a precomputed calculation from ctx (returning
// ErrExternalRecalcNeeded if inputs changed concurrently under lock).
func CalculateInTx(ctx context.Context, q *gen.Queries, log *slog.Logger, settings billing.TaxSettings, in Input) (*Calculation, error) {
	mode := settings.Mode
	if mode == "" {
		mode = billing.TaxModeNone
	}
	if err := checkRetiredTaxMode(mode); err != nil {
		return nil, err
	}
	if mode != billing.TaxModeExternal || in.Currency == "" || currency.IsUnitCode(in.Currency) {
		return Calculate(ctx, q, log, settings, nil, in)
	}
	if in.Address == nil && settings.RequireAddress {
		if in.AllowMissingAddress {
			exempt := in.TaxExempt
			if exempt == "" {
				exempt = billing.TaxExemptNone
			}
			return &Calculation{
				Provider:         billing.TaxProviderExternal,
				CustomerTaxID:    in.CustomerTaxID,
				TaxExempt:        exempt,
				LineTaxAmounts:   map[int]int64{},
				LineInclusiveTax: map[int]int64{},
			}, nil
		}
		return nil, apperr.New(http.StatusBadRequest, billing.CodeTaxAddressRequired, "A tax address is required before calculating tax.").WithParam("tax_address")
	}
	if len(in.Lines) == 0 && in.ShippingAmount <= 0 {
		exempt := in.TaxExempt
		if exempt == "" {
			exempt = billing.TaxExemptNone
		}
		return &Calculation{
			Provider:         billing.TaxProviderExternal,
			Address:          in.Address,
			CustomerTaxID:    in.CustomerTaxID,
			TaxExempt:        exempt,
			LineTaxAmounts:   map[int]int64{},
			LineInclusiveTax: map[int]int64{},
		}, nil
	}
	calc := precomputed(ctx, InputFingerprint(in))
	if calc == nil {
		return nil, ErrExternalRecalcNeeded
	}
	return calc, nil
}

// DefaultSettings returns the zero-overhead default TaxSettings.
func DefaultSettings() billing.TaxSettings {
	return billing.TaxSettings{
		Mode:            billing.TaxModeNone,
		DefaultBehavior: billing.TaxBehaviorExclusive,
		FallbackOnError: billing.TaxFallbackFailClosed,
	}
}

// Calculate computes tax according to the merchant's tax settings.
//
// When settings.Mode is empty or "none", this executes zero DB queries, zero
// external calls, and returns TaxAmount=0, TaxInclusiveAmount=0, Lines=nil.
func Calculate(ctx context.Context, _ *gen.Queries, log *slog.Logger, settings billing.TaxSettings, external billing.TaxCalculator, in Input) (*Calculation, error) {
	mode := settings.Mode
	if mode == "" {
		mode = billing.TaxModeNone
	}
	if err := checkRetiredTaxMode(mode); err != nil {
		return nil, err
	}
	exempt := in.TaxExempt
	if exempt == "" {
		exempt = billing.TaxExemptNone
	}
	out := &Calculation{
		Provider:         billing.TaxProvider(mode),
		Address:          in.Address,
		CustomerTaxID:    in.CustomerTaxID,
		TaxExempt:        exempt,
		LineTaxAmounts:   map[int]int64{},
		LineInclusiveTax: map[int]int64{},
	}

	// Zero-overhead fast path when tax is disabled or currency is a merchant unit.
	if mode == billing.TaxModeNone || in.Currency == "" || currency.IsUnitCode(in.Currency) {
		out.Provider = billing.TaxProviderNone
		return out, nil
	}

	if in.Address == nil && settings.RequireAddress {
		if in.AllowMissingAddress {
			return out, nil
		}
		return nil, apperr.New(http.StatusBadRequest, billing.CodeTaxAddressRequired, "A tax address is required before calculating tax.").WithParam("tax_address")
	}

	switch mode {
	case billing.TaxModeExternal:
		return calculateExternal(ctx, log, settings, external, out, in)
	default:
		return nil, apperr.Invalidf("unsupported tax.mode %q", mode).WithParam("tax.mode")
	}
}

func calculateExternal(ctx context.Context, log *slog.Logger, settings billing.TaxSettings, external billing.TaxCalculator, out *Calculation, in Input) (*Calculation, error) {
	if len(in.Lines) == 0 && in.ShippingAmount <= 0 {
		return out, nil
	}
	fallbackZero := settings.FallbackOnError == billing.TaxFallbackZero
	if external == nil {
		if fallbackZero {
			return out, nil
		}
		return nil, apperr.New(http.StatusServiceUnavailable, billing.CodeTaxCalculationFailed, "External tax calculator is not configured.")
	}
	behavior := in.BehaviorOverride
	if behavior == "" {
		behavior = settings.DefaultBehavior
	}
	if behavior == "" {
		behavior = billing.TaxBehaviorExclusive
	}
	behCopy := behavior
	out.Behavior = &behCopy

	calculatedAt := in.CalculatedAt
	if calculatedAt.IsZero() {
		calculatedAt = time.Now().UTC() //openrails:clock default when caller omits CalculatedAt
	} else {
		calculatedAt = calculatedAt.UTC()
	}

	// Non-fiat settlement currencies (e.g. SOL via Pyth, USDC via 1:1 peg) are
	// valued into USD at sale time so external tax providers always calculate,
	// commit, and reverse in exact sale-time fiat USD.
	reqCurrency := moneyutil.NormalizeCurrency(in.Currency)
	settlementCur := moneyutil.NormalizeCurrency(in.SettlementCurrency)
	if settlementCur == "" {
		settlementCur = reqCurrency
	}
	valuation, err := ResolveValuation(ctx, reqCurrency, in.Valuator, calculatedAt)
	if err != nil {
		if fallbackZero {
			if log != nil {
				log.WarnContext(ctx, "external tax valuation failed; falling back to zero tax", "error", err, "merchant_id", in.MerchantID, "currency", reqCurrency)
			}
			return out, nil
		}
		return nil, apperr.New(http.StatusServiceUnavailable, billing.CodeTaxCalculationFailed, "External tax currency valuation failed.")
	}
	if valuation != nil {
		reqCurrency = string(valuation.TargetCurrency)
		out.Valuation = valuation
	}

	formatForReq := func(nativeAmt int64) (catalog.Decimal, error) {
		if valuation != nil {
			usdNative, err := ConvertNativeToUSD(nativeAmt, in.Currency, valuation)
			if err != nil {
				return "", err
			}
			return moneyutil.FormatMoney(usdNative, reqCurrency)
		}
		return moneyutil.FormatMoney(nativeAmt, reqCurrency)
	}

	reqLines := make([]billing.TaxCalculationLine, 0, len(in.Lines))
	for _, line := range in.Lines {
		amtDec, err := formatForReq(line.TaxableAmount)
		if err != nil {
			return nil, fmt.Errorf("tax: format line amount: %w", err)
		}
		qty := line.Quantity
		if qty <= 0 {
			qty = 1
		}
		taxCode := strings.TrimSpace(line.TaxCode)
		if taxCode == "" {
			taxCode = strings.TrimSpace(settings.DefaultTaxCode)
		}
		reqLines = append(reqLines, billing.TaxCalculationLine{
			Position:    line.Position,
			ProductID:   billing.ProductID(line.ProductID),
			ProductKey:  strings.TrimSpace(line.ProductKey),
			PriceID:     line.PriceID,
			TaxCode:     taxCode,
			Description: line.Description,
			Quantity:    qty,
			Amount:      amtDec,
		})
	}
	customerIP := strings.TrimSpace(in.CustomerIP)
	if customerIP == "" {
		customerIP = CustomerIPFromContext(ctx)
	}
	req := billing.TaxCalculationRequest{
		MerchantID:         billing.MerchantID(in.MerchantID),
		CustomerID:         billing.CustomerID(in.CustomerID),
		Currency:           catalog.Currency(reqCurrency),
		SettlementCurrency: catalog.Currency(settlementCur),
		Valuation:          valuation,
		CalculatedAt:       calculatedAt,
		CustomerIP:         customerIP,
		CustomerName:       strings.TrimSpace(in.CustomerName),
		CustomerEmail:      strings.TrimSpace(in.CustomerEmail),
		Address:            in.Address,
		CustomerTaxID:      in.CustomerTaxID,
		TaxExempt:          out.TaxExempt,
		Behavior:           behavior,
		ShippingTaxCode:    strings.TrimSpace(in.ShippingTaxCode),
		Lines:              reqLines,
	}
	if in.ShippingAmount > 0 {
		shipDec, err := formatForReq(in.ShippingAmount)
		if err != nil {
			return nil, fmt.Errorf("tax: format shipping amount: %w", err)
		}
		req.ShippingAmount = shipDec
	}

	callCtx, cancel := context.WithTimeout(ctx, ExternalCalculateTimeout)
	defer cancel()
	res, err := external.Calculate(callCtx, req)
	if err != nil {
		if fallbackZero {
			if log != nil {
				log.WarnContext(ctx, "external tax calculation failed; falling back to zero tax", "error", err, "merchant_id", in.MerchantID)
			}
			out.Valuation = nil
			return out, nil
		}
		return nil, apperr.New(http.StatusServiceUnavailable, billing.CodeTaxCalculationFailed, "External tax calculation failed.")
	}

	parsed, err := parseExternalResult(res, reqCurrency, len(in.Lines))
	if err != nil {
		if fallbackZero {
			if log != nil {
				log.WarnContext(ctx, "external tax calculation returned invalid result; falling back to zero tax", "error", err, "merchant_id", in.MerchantID)
			}
			out.Valuation = nil
			return out, nil
		}
		return nil, apperr.New(http.StatusServiceUnavailable, billing.CodeTaxCalculationFailed, "External tax calculation returned an invalid result.")
	}
	if in.RequireInclusiveOnly && parsed.TaxAmount > 0 {
		if fallbackZero {
			if log != nil {
				log.WarnContext(ctx, "external tax calculation returned exclusive tax for inclusive-only flow; falling back to zero tax", "merchant_id", in.MerchantID)
			}
			out.Valuation = nil
			return out, nil
		}
		return nil, apperr.New(http.StatusServiceUnavailable, billing.CodeTaxCalculationFailed, "External tax calculation returned exclusive tax for an inclusive-only renewal.")
	}

	if valuation != nil {
		if err := convertParsedResultToSettlement(parsed, in.Currency, valuation); err != nil {
			if fallbackZero {
				if log != nil {
					log.WarnContext(ctx, "external tax settlement conversion failed; falling back to zero tax", "error", err, "merchant_id", in.MerchantID)
				}
				out.Valuation = nil
				return out, nil
			}
			return nil, apperr.New(http.StatusServiceUnavailable, billing.CodeTaxCalculationFailed, "External tax settlement conversion failed.")
		}
	}

	out.ProviderKey = parsed.ProviderKey
	out.CalculationID = parsed.CalculationID
	out.TaxAmount = parsed.TaxAmount
	out.TaxInclusiveAmount = parsed.TaxInclusiveAmount
	out.LineTaxAmounts = parsed.LineTaxAmounts
	out.LineInclusiveTax = parsed.LineInclusiveTax
	out.Lines = parsed.Lines
	return out, nil
}

// convertParsedResultToSettlement converts USD-denominated tax figures returned
// by an external provider back into the invoice/checkout settlement currency
// (e.g. SOL lamports or USDC micro-units) using the exact frozen sale-time rate,
// ensuring sums match lines with zero drift.
func convertParsedResultToSettlement(parsed *Calculation, settlementCurrency string, val *billing.TaxValuation) error {
	lineExcl := map[int]int64{}
	lineIncl := map[int]int64{}
	var sumExcl, sumIncl int64
	for i := range parsed.Lines {
		l := &parsed.Lines[i]
		taxable, err := ConvertUSDToNative(l.TaxableAmount, settlementCurrency, val)
		if err != nil {
			return err
		}
		taxAmt, err := ConvertUSDToNative(l.TaxAmount, settlementCurrency, val)
		if err != nil {
			return err
		}
		l.TaxableAmount = taxable
		l.TaxAmount = taxAmt
		if l.Inclusive {
			if sumIncl > math.MaxInt64-taxAmt {
				return errors.New("tax_inclusive_amount overflows")
			}
			sumIncl += taxAmt
			if l.LinePosition != nil {
				lineIncl[*l.LinePosition] += taxAmt
			}
		} else {
			if sumExcl > math.MaxInt64-taxAmt {
				return errors.New("tax_amount overflows")
			}
			sumExcl += taxAmt
			if l.LinePosition != nil {
				lineExcl[*l.LinePosition] += taxAmt
			}
		}
	}
	parsed.TaxAmount = sumExcl
	parsed.TaxInclusiveAmount = sumIncl
	parsed.LineTaxAmounts = lineExcl
	parsed.LineInclusiveTax = lineIncl
	return nil
}

func validTextNoNUL(s string) bool {
	return utf8.ValidString(s) && !strings.ContainsRune(s, 0)
}

func truncateUTF8Bytes(s string, maxBytes int) string {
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
	return s[:n]
}

func parseExternalResult(res billing.TaxCalculationResult, cur string, numInputLines int) (*Calculation, error) {
	out := &Calculation{
		LineTaxAmounts:   map[int]int64{},
		LineInclusiveTax: map[int]int64{},
	}
	if !validTextNoNUL(res.ProviderKey) {
		return nil, fmt.Errorf("provider_key must be valid UTF-8 without NUL bytes")
	}
	if pk := strings.TrimSpace(res.ProviderKey); pk != "" {
		out.ProviderKey = &pk
	}
	if !validTextNoNUL(res.CalculationID) {
		return nil, fmt.Errorf("calculation_id must be valid UTF-8 without NUL bytes")
	}
	if id := strings.TrimSpace(res.CalculationID); id != "" {
		out.CalculationID = &id
	}
	parseOpt := func(d catalog.Decimal) (int64, error) {
		if strings.TrimSpace(string(d)) == "" {
			return 0, nil
		}
		v, err := moneyutil.ParseMoney(cur, d)
		if err != nil || v < 0 {
			return 0, fmt.Errorf("invalid tax amount %q", d)
		}
		if curInfo, ok := moneyutil.LookupCurrency(cur); ok && curInfo.Kind == "fiat" {
			if _, err := moneyutil.NativeToRailMinorExact(cur, v); err != nil {
				return 0, fmt.Errorf("tax amount %q not exact minor unit: %w", d, err)
			}
		}
		return v, nil
	}
	var sumExcl, sumIncl int64
	for i, l := range res.Lines {
		if !validTextNoNUL(l.DisplayName) {
			return nil, fmt.Errorf("tax line %d display_name must be valid UTF-8 without NUL bytes", i)
		}
		name := strings.TrimSpace(l.DisplayName)
		if name == "" || len(name) > 200 {
			return nil, fmt.Errorf("tax line %d invalid display_name", i)
		}
		if !validTextNoNUL(l.Jurisdiction) {
			return nil, fmt.Errorf("tax line %d jurisdiction must be valid UTF-8 without NUL bytes", i)
		}
		if !validTextNoNUL(l.ProviderRef) {
			return nil, fmt.Errorf("tax line %d provider_ref must be valid UTF-8 without NUL bytes", i)
		}
		taxType := l.TaxType
		if taxType == "" {
			taxType = billing.TaxTypeOther
		}
		if !taxType.Valid() {
			return nil, fmt.Errorf("tax line %d invalid tax_type %q", i, taxType)
		}
		if l.RatePPM < 0 || l.RatePPM > int(PPMScale) {
			return nil, fmt.Errorf("tax line %d invalid rate_ppm %d", i, l.RatePPM)
		}
		reason := l.TaxabilityReason
		if reason == "" {
			reason = billing.TaxabilityStandard
		}
		if !reason.Valid() {
			return nil, fmt.Errorf("tax line %d invalid taxability_reason %q", i, reason)
		}
		taxableAmt, err := parseOpt(l.TaxableAmount)
		if err != nil {
			return nil, fmt.Errorf("tax line %d taxable_amount: %w", i, err)
		}
		taxAmt, err := parseOpt(l.TaxAmount)
		if err != nil {
			return nil, fmt.Errorf("tax line %d tax_amount: %w", i, err)
		}
		var lp *int
		if l.LinePosition != nil {
			if *l.LinePosition < 0 || *l.LinePosition >= numInputLines {
				return nil, fmt.Errorf("tax line %d line_position %d out of range", i, *l.LinePosition)
			}
			v := *l.LinePosition
			lp = &v
		}
		var jur *string
		if j := strings.TrimSpace(l.Jurisdiction); j != "" {
			j = strings.TrimSpace(truncateUTF8Bytes(j, 128))
			if j != "" {
				jur = &j
			}
		}
		var pref *string
		if p := strings.TrimSpace(l.ProviderRef); p != "" {
			pref = &p
		}
		out.Lines = append(out.Lines, CalculatedTaxLine{
			Position:         i,
			LinePosition:     lp,
			DisplayName:      name,
			Jurisdiction:     jur,
			TaxType:          taxType,
			RatePPM:          l.RatePPM,
			Inclusive:        l.Inclusive,
			TaxableAmount:    taxableAmt,
			TaxAmount:        taxAmt,
			TaxabilityReason: reason,
			ProviderRef:      pref,
		})
		if l.Inclusive {
			if sumIncl > math.MaxInt64-taxAmt {
				return nil, fmt.Errorf("tax_inclusive_amount overflows")
			}
			sumIncl += taxAmt
			if lp != nil {
				if out.LineInclusiveTax[*lp] > math.MaxInt64-taxAmt {
					return nil, fmt.Errorf("line %d tax_inclusive_amount overflows", *lp)
				}
				out.LineInclusiveTax[*lp] += taxAmt
			}
		} else {
			if sumExcl > math.MaxInt64-taxAmt {
				return nil, fmt.Errorf("tax_amount overflows")
			}
			sumExcl += taxAmt
			if lp != nil {
				if out.LineTaxAmounts[*lp] > math.MaxInt64-taxAmt {
					return nil, fmt.Errorf("line %d tax_amount overflows", *lp)
				}
				out.LineTaxAmounts[*lp] += taxAmt
			}
		}
	}

	if strings.TrimSpace(string(res.TaxAmount)) != "" {
		v, err := parseOpt(res.TaxAmount)
		if err != nil {
			return nil, err
		}
		if len(out.Lines) > 0 && v != sumExcl {
			return nil, fmt.Errorf("tax_amount %d does not match exclusive tax lines sum %d", v, sumExcl)
		}
		out.TaxAmount = v
	} else {
		out.TaxAmount = sumExcl
	}
	if strings.TrimSpace(string(res.TaxInclusiveAmount)) != "" {
		v, err := parseOpt(res.TaxInclusiveAmount)
		if err != nil {
			return nil, err
		}
		if len(out.Lines) > 0 && v != sumIncl {
			return nil, fmt.Errorf("tax_inclusive_amount %d does not match inclusive tax lines sum %d", v, sumIncl)
		}
		out.TaxInclusiveAmount = v
	} else {
		out.TaxInclusiveAmount = sumIncl
	}
	if len(out.Lines) == 0 && (out.TaxAmount > 0 || out.TaxInclusiveAmount > 0) {
		return nil, fmt.Errorf("external tax calculator returned non-zero tax without breakdown lines")
	}
	return out, nil
}

// AddressFromShipping converts a physical ShippingAddress into a TaxAddress
// jurisdiction when no explicit TaxAddress override was provided.
func AddressFromShipping(addr *billing.ShippingAddress) *billing.TaxAddress {
	if addr == nil || strings.TrimSpace(addr.Country) == "" {
		return nil
	}
	return &billing.TaxAddress{
		Country:    strings.ToUpper(strings.TrimSpace(addr.Country)),
		State:      strings.TrimSpace(addr.State),
		PostalCode: strings.TrimSpace(addr.PostalCode),
		City:       strings.TrimSpace(addr.City),
		Line1:      strings.TrimSpace(addr.Line1),
		Line2:      strings.TrimSpace(addr.Line2),
	}
}

// ParseStoredAddress unmarshals a nullable JSONB tax_address column.
func ParseStoredAddress(raw []byte) *billing.TaxAddress {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	var addr billing.TaxAddress
	if err := json.Unmarshal(raw, &addr); err != nil || strings.TrimSpace(addr.Country) == "" {
		return nil
	}
	return &addr
}

// ParseStoredTaxID unmarshals a nullable JSONB customer_tax_id column.
func ParseStoredTaxID(raw []byte) *billing.TaxID {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	var id billing.TaxID
	if err := json.Unmarshal(raw, &id); err != nil || strings.TrimSpace(id.Type) == "" || strings.TrimSpace(id.Value) == "" {
		return nil
	}
	return &id
}

// TaxIDFromCustomer builds a *billing.TaxID from customer columns.
func TaxIDFromCustomer(kind, val *string) *billing.TaxID {
	if kind == nil || val == nil || strings.TrimSpace(*kind) == "" || strings.TrimSpace(*val) == "" {
		return nil
	}
	return &billing.TaxID{Type: *kind, Value: *val}
}

// BehaviorStringPtr converts a *billing.TaxBehavior to a nullable SQL string pointer.
func BehaviorStringPtr(b *billing.TaxBehavior) *string {
	if b == nil || *b == "" {
		return nil
	}
	s := string(*b)
	return &s
}

// MarshalOptionalJSON marshals v to JSON bytes or returns nil if v is nil.
func MarshalOptionalJSON(v any) ([]byte, error) {
	if v == nil {
		return nil, nil
	}
	switch x := v.(type) {
	case *billing.TaxAddress:
		if x == nil {
			return nil, nil
		}
	case *billing.TaxID:
		if x == nil {
			return nil, nil
		}
	case *billing.TaxValuation:
		if x == nil {
			return nil, nil
		}
	}
	return json.Marshal(v)
}

// WireTaxLines converts internal CalculatedTaxLine slices to wire []billing.TaxLine (always non-nil).
func WireTaxLines(money *moneyutil.Wire, cur string, lines []CalculatedTaxLine) []billing.TaxLine {
	if len(lines) == 0 {
		return []billing.TaxLine{}
	}
	out := make([]billing.TaxLine, 0, len(lines))
	for _, l := range lines {
		out = append(out, billing.TaxLine{
			Position:         l.Position,
			LinePosition:     l.LinePosition,
			DisplayName:      l.DisplayName,
			Jurisdiction:     l.Jurisdiction,
			TaxType:          l.TaxType,
			RatePPM:          l.RatePPM,
			Inclusive:        l.Inclusive,
			TaxableAmount:    money.Amount(l.TaxableAmount, cur),
			TaxAmount:        money.Amount(l.TaxAmount, cur),
			TaxabilityReason: l.TaxabilityReason,
			ProviderRef:      l.ProviderRef,
		})
	}
	return out
}

// WireCheckoutTaxLines converts stored checkout_session_tax_lines rows to wire []billing.TaxLine (always non-nil).
func WireCheckoutTaxLines(money *moneyutil.Wire, cur string, rows []gen.BillingCheckoutSessionTaxLine) []billing.TaxLine {
	if len(rows) == 0 {
		return []billing.TaxLine{}
	}
	out := make([]billing.TaxLine, 0, len(rows))
	for _, r := range rows {
		var lp *int
		if r.LinePosition != nil {
			v := int(*r.LinePosition)
			lp = &v
		}
		out = append(out, billing.TaxLine{
			Position:         int(r.Position),
			LinePosition:     lp,
			DisplayName:      r.DisplayName,
			Jurisdiction:     r.Jurisdiction,
			TaxType:          billing.TaxType(r.TaxType),
			RatePPM:          int(r.RatePpm),
			Inclusive:        r.Inclusive,
			TaxableAmount:    money.Amount(r.TaxableAmount, cur),
			TaxAmount:        money.Amount(r.TaxAmount, cur),
			TaxabilityReason: billing.TaxabilityReason(r.TaxabilityReason),
			ProviderRef:      r.ProviderRef,
		})
	}
	return out
}

// WireInvoiceTaxLines converts stored invoice_tax_lines rows to wire []billing.TaxLine (always non-nil).
func WireInvoiceTaxLines(money *moneyutil.Wire, cur string, rows []gen.BillingInvoiceTaxLine) []billing.TaxLine {
	if len(rows) == 0 {
		return []billing.TaxLine{}
	}
	out := make([]billing.TaxLine, 0, len(rows))
	for _, r := range rows {
		id := billing.InvoiceTaxLineID(r.ID)
		var ilID *billing.InvoiceLineID
		if r.InvoiceLineID != nil {
			v := billing.InvoiceLineID(*r.InvoiceLineID)
			ilID = &v
		}
		out = append(out, billing.TaxLine{
			ID:               &id,
			Position:         int(r.Position),
			InvoiceLineID:    ilID,
			DisplayName:      r.DisplayName,
			Jurisdiction:     r.Jurisdiction,
			TaxType:          billing.TaxType(r.TaxType),
			RatePPM:          int(r.RatePpm),
			Inclusive:        r.Inclusive,
			TaxableAmount:    money.Amount(r.TaxableAmount, cur),
			TaxAmount:        money.Amount(r.TaxAmount, cur),
			TaxabilityReason: billing.TaxabilityReason(r.TaxabilityReason),
			ProviderRef:      r.ProviderRef,
		})
	}
	return out
}
