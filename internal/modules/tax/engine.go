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
	"github.com/open-rails/openrails/internal/shared/apperr"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

// ExternalCalculateTimeout caps synchronous calls to TaxCalculator.Calculate.
const ExternalCalculateTimeout = 5 * time.Second

// LineInput is one post-discount taxable line passed into Calculate.
type LineInput struct {
	Position    int
	ProductID   uuid.UUID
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
	Address       *billing.TaxAddress
	CustomerTaxID *billing.TaxID
	TaxExempt     billing.TaxExempt
	Lines         []LineInput
	// ShippingAmount is the selected shipping charge in native currency units.
	ShippingAmount int64
	// ShippingTaxable controls whether TaxModeManual applies destination tax to
	// ShippingAmount (from MerchantSettings.Shipping.Taxable).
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
	TaxRateID        *uuid.UUID               `json:"tax_rate_id,omitempty"`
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
// inside a subsequent write transaction.
func WithPrecomputed(ctx context.Context, p *Precomputed) context.Context {
	if p == nil {
		return ctx
	}
	return context.WithValue(ctx, precomputedKey{}, p)
}

// PrecomputedFromContext retrieves a precomputed external tax result from ctx.
func PrecomputedFromContext(ctx context.Context) *Precomputed {
	if ctx == nil {
		return nil
	}
	p, _ := ctx.Value(precomputedKey{}).(*Precomputed)
	return p
}

// InputFingerprint produces a deterministic SHA-256 digest of all inputs that
// affect an external tax calculation.
func InputFingerprint(in Input) string {
	type fpLine struct {
		Position      int             `json:"p"`
		ProductID     uuid.UUID       `json:"prod"`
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
			PriceID:       l.PriceID,
			TaxCode:       l.TaxCode,
			Quantity:      l.Quantity,
			TaxableAmount: l.TaxableAmount,
		}
	}
	payload := struct {
		MerchantID      uuid.UUID           `json:"m"`
		CustomerID      uuid.UUID           `json:"c"`
		Currency        string              `json:"cur"`
		Address         *billing.TaxAddress `json:"addr"`
		CustomerTaxID   *billing.TaxID      `json:"tid"`
		TaxExempt       billing.TaxExempt   `json:"ex"`
		ShippingAmount  int64               `json:"sa,omitempty"`
		ShippingTaxable bool                `json:"st,omitempty"`
		ShippingTaxCode string              `json:"stc,omitempty"`
		Lines           []fpLine            `json:"l"`
	}{
		MerchantID:      in.MerchantID,
		CustomerID:      in.CustomerID,
		Currency:        strings.ToUpper(strings.TrimSpace(in.Currency)),
		Address:         in.Address,
		CustomerTaxID:   in.CustomerTaxID,
		TaxExempt:       in.TaxExempt,
		ShippingAmount:  in.ShippingAmount,
		ShippingTaxable: in.ShippingTaxable,
		ShippingTaxCode: strings.TrimSpace(in.ShippingTaxCode),
		Lines:           lines,
	}
	raw, _ := json.Marshal(payload)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// CalculateInTx evaluates tax inside an open Postgres transaction. For
// tax.mode="none" and tax.mode="manual" it runs locally; for
// tax.mode="external" it NEVER invokes external network I/O and instead
// validates a precomputed calculation from ctx (returning
// ErrExternalRecalcNeeded if inputs changed concurrently under lock).
func CalculateInTx(ctx context.Context, q *gen.Queries, log *slog.Logger, settings billing.TaxSettings, in Input) (*Calculation, error) {
	mode := settings.Mode
	if mode == "" {
		mode = billing.TaxModeNone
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
	pre := PrecomputedFromContext(ctx)
	if pre == nil || pre.Calculation == nil || pre.Fingerprint != InputFingerprint(in) {
		return nil, ErrExternalRecalcNeeded
	}
	return pre.Calculation, nil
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
func Calculate(ctx context.Context, q *gen.Queries, log *slog.Logger, settings billing.TaxSettings, external billing.TaxCalculator, in Input) (*Calculation, error) {
	mode := settings.Mode
	if mode == "" {
		mode = billing.TaxModeNone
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

	if in.Address == nil {
		if settings.RequireAddress {
			if in.AllowMissingAddress {
				return out, nil
			}
			return nil, apperr.New(http.StatusBadRequest, billing.CodeTaxAddressRequired, "A tax address is required before calculating tax.").WithParam("tax_address")
		}
		if mode == billing.TaxModeManual {
			return out, nil
		}
	}

	switch mode {
	case billing.TaxModeManual:
		return calculateManual(ctx, q, out, in)
	case billing.TaxModeExternal:
		return calculateExternal(ctx, log, settings, external, out, in)
	default:
		out.Provider = billing.TaxProviderNone
		return out, nil
	}
}

func calculateManual(ctx context.Context, q *gen.Queries, out *Calculation, in Input) (*Calculation, error) {
	if in.Address == nil || (len(in.Lines) == 0 && (!in.ShippingTaxable || in.ShippingAmount <= 0)) {
		return out, nil
	}
	candidates, err := q.ListActiveTaxRatesByCountry(ctx, gen.ListActiveTaxRatesByCountryParams{
		MerchantID: in.MerchantID,
		Country:    in.Address.Country,
	})
	if err != nil {
		return nil, fmt.Errorf("tax: list active rates: %w", err)
	}
	rates := ResolveManualRates(candidates, *in.Address)
	step := MinorUnitStep(in.Currency)
	pos := 0

	// Exempt or reverse-charge customer posture produces 0 tax with explicit taxability_reason.
	if out.TaxExempt == billing.TaxExemptExempt || out.TaxExempt == billing.TaxExemptReverse {
		reason := billing.TaxabilityExempt
		fallbackName := "Tax Exempt"
		if out.TaxExempt == billing.TaxExemptReverse {
			reason = billing.TaxabilityReverseCharge
			fallbackName = "Reverse Charge"
		}
		emitExempt := func(lp *int, taxableAmt int64) {
			if len(rates) == 0 {
				out.Lines = append(out.Lines, CalculatedTaxLine{
					Position:         pos,
					LinePosition:     lp,
					DisplayName:      fallbackName,
					TaxType:          billing.TaxTypeOther,
					RatePPM:          0,
					Inclusive:        false,
					TaxableAmount:    taxableAmt,
					TaxAmount:        0,
					TaxabilityReason: reason,
				})
				pos++
				return
			}
			for _, rate := range rates {
				rateID := rate.ID
				out.Lines = append(out.Lines, CalculatedTaxLine{
					Position:         pos,
					LinePosition:     lp,
					TaxRateID:        &rateID,
					DisplayName:      rate.DisplayName,
					Jurisdiction:     rate.Jurisdiction,
					TaxType:          billing.TaxType(rate.TaxType),
					RatePPM:          int(rate.RatePpm),
					Inclusive:        rate.Inclusive,
					TaxableAmount:    taxableAmt,
					TaxAmount:        0,
					TaxabilityReason: reason,
				})
				pos++
			}
		}
		for _, line := range in.Lines {
			if line.TaxableAmount <= 0 {
				continue
			}
			lp := line.Position
			emitExempt(&lp, line.TaxableAmount)
		}
		if in.ShippingTaxable && in.ShippingAmount > 0 {
			emitExempt(nil, in.ShippingAmount)
		}
		return out, nil
	}

	if len(rates) == 0 {
		return out, nil
	}

	var totalInclusivePPM int64
	for _, rate := range rates {
		if rate.Inclusive && rate.RatePpm > 0 {
			totalInclusivePPM += int64(rate.RatePpm)
		}
	}

	applyRates := func(lp *int, taxableAmt int64) error {
		var lineInclSum int64
		for _, rate := range rates {
			var amt int64
			if rate.Inclusive {
				amt = ComputeCombinedInclusiveTax(taxableAmt, int(rate.RatePpm), totalInclusivePPM, step)
				if lineInclSum > math.MaxInt64-amt || lineInclSum+amt > taxableAmt {
					amt = max(taxableAmt-lineInclSum, 0)
				}
				lineInclSum += amt
			} else {
				amt = ComputeExclusiveTax(taxableAmt, int(rate.RatePpm), step)
			}
			reason := billing.TaxabilityStandard
			if rate.RatePpm == 0 {
				reason = billing.TaxabilityZeroRated
			}
			rateID := rate.ID
			out.Lines = append(out.Lines, CalculatedTaxLine{
				Position:         pos,
				LinePosition:     lp,
				TaxRateID:        &rateID,
				DisplayName:      rate.DisplayName,
				Jurisdiction:     rate.Jurisdiction,
				TaxType:          billing.TaxType(rate.TaxType),
				RatePPM:          int(rate.RatePpm),
				Inclusive:        rate.Inclusive,
				TaxableAmount:    taxableAmt,
				TaxAmount:        amt,
				TaxabilityReason: reason,
			})
			pos++
			if rate.Inclusive {
				if out.TaxInclusiveAmount > math.MaxInt64-amt {
					return apperr.Invalidf("tax_inclusive_amount overflows")
				}
				out.TaxInclusiveAmount += amt
				if lp != nil {
					out.LineInclusiveTax[*lp] += amt
				}
			} else {
				if out.TaxAmount > math.MaxInt64-amt {
					return apperr.Invalidf("tax_amount overflows")
				}
				out.TaxAmount += amt
				if lp != nil {
					out.LineTaxAmounts[*lp] += amt
				}
			}
		}
		return nil
	}

	for _, line := range in.Lines {
		if line.TaxableAmount <= 0 {
			continue
		}
		lp := line.Position
		if err := applyRates(&lp, line.TaxableAmount); err != nil {
			return nil, err
		}
	}
	// Apply destination tax to shipping when merchant settings mark shipping
	// taxable, emitting order-level tax lines (line_position = NULL).
	if in.ShippingTaxable && in.ShippingAmount > 0 {
		if err := applyRates(nil, in.ShippingAmount); err != nil {
			return nil, err
		}
	}
	return out, nil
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
	behavior := settings.DefaultBehavior
	if behavior == "" {
		behavior = billing.TaxBehaviorExclusive
	}
	reqLines := make([]billing.TaxCalculationLine, 0, len(in.Lines))
	for _, line := range in.Lines {
		amtDec, err := moneyutil.FormatMoney(line.TaxableAmount, in.Currency)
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
			PriceID:     line.PriceID,
			TaxCode:     taxCode,
			Description: line.Description,
			Quantity:    qty,
			Amount:      amtDec,
		})
	}
	req := billing.TaxCalculationRequest{
		MerchantID:      billing.MerchantID(in.MerchantID),
		CustomerID:      billing.CustomerID(in.CustomerID),
		Currency:        catalog.Currency(in.Currency),
		Address:         in.Address,
		CustomerTaxID:   in.CustomerTaxID,
		TaxExempt:       out.TaxExempt,
		Behavior:        behavior,
		ShippingTaxCode: strings.TrimSpace(in.ShippingTaxCode),
		Lines:           reqLines,
	}
	if in.ShippingAmount > 0 {
		shipDec, err := moneyutil.FormatMoney(in.ShippingAmount, in.Currency)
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
			return out, nil
		}
		return nil, apperr.New(http.StatusServiceUnavailable, billing.CodeTaxCalculationFailed, "External tax calculation failed.")
	}

	parsed, err := parseExternalResult(res, in.Currency, len(in.Lines))
	if err != nil {
		if fallbackZero {
			if log != nil {
				log.WarnContext(ctx, "external tax calculation returned invalid result; falling back to zero tax", "error", err, "merchant_id", in.MerchantID)
			}
			return out, nil
		}
		return nil, apperr.New(http.StatusServiceUnavailable, billing.CodeTaxCalculationFailed, "External tax calculation returned an invalid result.")
	}
	out.CalculationID = parsed.CalculationID
	out.TaxAmount = parsed.TaxAmount
	out.TaxInclusiveAmount = parsed.TaxInclusiveAmount
	out.LineTaxAmounts = parsed.LineTaxAmounts
	out.LineInclusiveTax = parsed.LineInclusiveTax
	out.Lines = parsed.Lines
	return out, nil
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
		var rateID *billing.TaxRateID
		if l.TaxRateID != nil {
			id := billing.TaxRateID(*l.TaxRateID)
			rateID = &id
		}
		out = append(out, billing.TaxLine{
			Position:         l.Position,
			LinePosition:     l.LinePosition,
			TaxRateID:        rateID,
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
		var rateID *billing.TaxRateID
		if r.TaxRateID != nil {
			id := billing.TaxRateID(*r.TaxRateID)
			rateID = &id
		}
		out = append(out, billing.TaxLine{
			Position:         int(r.Position),
			LinePosition:     lp,
			TaxRateID:        rateID,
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
		var rateID *billing.TaxRateID
		if r.TaxRateID != nil {
			v := billing.TaxRateID(*r.TaxRateID)
			rateID = &v
		}
		out = append(out, billing.TaxLine{
			ID:               &id,
			Position:         int(r.Position),
			InvoiceLineID:    ilID,
			TaxRateID:        rateID,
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

// WireTaxRate converts a DB tax_rates row to wire billing.TaxRate.
func WireTaxRate(r gen.BillingTaxRate) billing.TaxRate {
	return billing.TaxRate{
		ID:               billing.TaxRateID(r.ID),
		DisplayName:      r.DisplayName,
		Jurisdiction:     r.Jurisdiction,
		Country:          r.Country,
		State:            r.State,
		PostalCodePrefix: r.PostalCodePrefix,
		TaxType:          billing.TaxType(r.TaxType),
		RatePPM:          int(r.RatePpm),
		Inclusive:        r.Inclusive,
		Active:           r.Active,
		CreatedAt:        r.CreatedAt.UTC(),
		UpdatedAt:        r.UpdatedAt.UTC(),
	}
}
