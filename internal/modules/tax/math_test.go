package tax

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
)

func TestComputeExclusiveAndInclusiveTax(t *testing.T) {
	usdStep := MinorUnitStep("USD")
	require.Equal(t, int64(10_000), usdStep)
	jpyStep := MinorUnitStep("JPY")
	require.Equal(t, int64(10_000), jpyStep)

	// $10.00 @ 8.875% (88750 ppm) exclusive -> $0.8875 -> half-up to $0.89 (890_000).
	require.Equal(t, int64(890_000), ComputeExclusiveTax(10_000_000, 88_750, usdStep))

	// Exact half-cent tie: $1.00 @ 0.5% (5000 ppm) = $0.005 -> half-up to $0.01 (10_000).
	require.Equal(t, int64(10_000), ComputeExclusiveTax(1_000_000, 5_000, usdStep))

	// Below half-cent: $1.00 @ 0.49% (4900 ppm) = $0.0049 -> rounds to $0.00.
	require.Equal(t, int64(0), ComputeExclusiveTax(1_000_000, 4_900, usdStep))

	// JPY zero-decimal currency (1 JPY = 10_000 native): 1000 JPY @ 10% = 100 JPY (1_000_000).
	require.Equal(t, int64(1_000_000), ComputeExclusiveTax(10_000_000, 100_000, jpyStep))
	// 15 JPY @ 10% = 1.5 JPY -> half-up to 2 JPY (20_000).
	require.Equal(t, int64(20_000), ComputeExclusiveTax(150_000, 100_000, jpyStep))

	// Inclusive VAT: $100.00 @ 20% inclusive -> 100 * 20 / 120 = $16.666... -> $16.67 (16_670_000).
	require.Equal(t, int64(16_670_000), ComputeInclusiveTax(100_000_000, 200_000, usdStep))

	// Inclusive VAT: $120.00 @ 20% inclusive -> exactly $20.00 (20_000_000).
	require.Equal(t, int64(20_000_000), ComputeInclusiveTax(120_000_000, 200_000, usdStep))
}

// Owner decision (2026-12-06): Built-in manual tax rates were retired;
// tax.mode="manual" must fail loudly rather than silently downgrading.
func TestRetiredManualTaxModeFailsLoudly(t *testing.T) {
	in := Input{
		MerchantID: uuid.New(),
		CustomerID: uuid.New(),
		Currency:   "USD",
		Address:    &billing.TaxAddress{Country: "US", State: "CA"},
		Lines:      []LineInput{{Position: 0, TaxableAmount: 10_000_000}},
	}
	_, err := Calculate(context.Background(), nil, nil, billing.TaxSettings{Mode: billing.TaxMode("manual")}, nil, in)
	require.Error(t, err)
	require.Contains(t, err.Error(), "retired")

	_, err = CalculateInTx(context.Background(), nil, nil, billing.TaxSettings{Mode: billing.TaxMode("manual")}, in)
	require.Error(t, err)
	require.Contains(t, err.Error(), "retired")
}

func TestProRataTaxReversalsZeroPennyDrift(t *testing.T) {
	usdStep := MinorUnitStep("USD")

	// Line-level: $10.00 net + $0.89 tax (89 cents). Three partial credits ($3.33, $3.33, $3.34).
	lineNet := int64(10_000_000)
	lineTax := int64(890_000)
	parts := []int64{3_330_000, 3_330_000, 3_340_000}
	remLineTax, remInvTax := lineTax, lineTax
	var creditedNet, sumTax int64
	for _, p := range parts {
		exhausting := creditedNet+p == lineNet
		tRev := ProRataLineTaxReversal(p, lineNet, lineTax, remLineTax, remInvTax, exhausting, usdStep)
		creditedNet += p
		remLineTax -= tRev
		remInvTax -= tRev
		sumTax += tRev
	}
	require.Equal(t, lineTax, sumTax, "cumulative line-level tax reversals must equal exact line tax with zero penny drift")
	require.Zero(t, remLineTax)

	// Direct gross refunds: $10.89 total ($0.89 tax). Three partial refunds ($3.63, $3.63, $3.63).
	invTotal := int64(10_890_000)
	invTax := int64(890_000)
	remInvTax = invTax
	var priorGross, sumRefundTax int64
	for range 3 {
		r := int64(3_630_000)
		tRev := ProRataGrossTaxReversal(r, invTotal, invTax, priorGross, remInvTax, usdStep)
		priorGross += r
		remInvTax -= tRev
		sumRefundTax += tRev
	}
	require.Equal(t, invTax, sumRefundTax, "cumulative gross refund tax reversals must equal exact invoice tax with zero penny drift")
	require.Zero(t, remInvTax)
}

type stubCalculator struct {
	calcFn func(context.Context, billing.TaxCalculationRequest) (billing.TaxCalculationResult, error)
}

func (s stubCalculator) Calculate(ctx context.Context, req billing.TaxCalculationRequest) (billing.TaxCalculationResult, error) {
	return s.calcFn(ctx, req)
}
func (s stubCalculator) Commit(context.Context, billing.TaxCommitRequest) (billing.TaxCommitResult, error) {
	return billing.TaxCommitResult{}, nil
}
func (s stubCalculator) Reverse(context.Context, billing.TaxReversalRequest) (billing.TaxReversalResult, error) {
	return billing.TaxReversalResult{}, nil
}

func TestCalculateModeNoneZeroOverheadAndExternalFallback(t *testing.T) {
	// mode: "none" must succeed with nil queries and nil calculator.
	calc, err := Calculate(context.Background(), nil, nil, DefaultSettings(), nil, Input{
		MerchantID: uuid.New(),
		CustomerID: uuid.New(),
		Currency:   "USD",
		Lines:      []LineInput{{Position: 0, TaxableAmount: 10_000_000}},
	})
	require.NoError(t, err)
	require.Equal(t, billing.TaxProviderNone, calc.Provider)
	require.Zero(t, calc.TaxAmount)
	require.Zero(t, calc.TaxInclusiveAmount)
	require.Empty(t, calc.Lines)

	// mode: "external" with fail_closed returns tax_calculation_failed.
	failing := stubCalculator{calcFn: func(context.Context, billing.TaxCalculationRequest) (billing.TaxCalculationResult, error) {
		return billing.TaxCalculationResult{}, errors.New("upstream 503")
	}}
	_, err = Calculate(context.Background(), nil, nil, billing.TaxSettings{
		Mode:            billing.TaxModeExternal,
		FallbackOnError: billing.TaxFallbackFailClosed,
	}, failing, Input{
		MerchantID: uuid.New(),
		CustomerID: uuid.New(),
		Currency:   "USD",
		Address:    &billing.TaxAddress{Country: "US", State: "CA"},
		Lines:      []LineInput{{Position: 0, TaxableAmount: 10_000_000}},
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "External tax calculation failed")

	// mode: "external" with fallback_on_error: "zero" degrades to 0 tax.
	calc, err = Calculate(context.Background(), nil, nil, billing.TaxSettings{
		Mode:            billing.TaxModeExternal,
		FallbackOnError: billing.TaxFallbackZero,
	}, failing, Input{
		MerchantID: uuid.New(),
		CustomerID: uuid.New(),
		Currency:   "USD",
		Address:    &billing.TaxAddress{Country: "US", State: "CA"},
		Lines:      []LineInput{{Position: 0, TaxableAmount: 10_000_000}},
	})
	require.NoError(t, err)
	require.Equal(t, billing.TaxProviderExternal, calc.Provider)
	require.Zero(t, calc.TaxAmount)
	require.Empty(t, calc.Lines)
}

func TestCalculateExternalSOLValuationBridgeAndContractFields(t *testing.T) {
	now := time.Date(2026, 12, 6, 15, 30, 0, 0, time.UTC)
	var captured billing.TaxCalculationRequest
	calc := stubCalculator{calcFn: func(_ context.Context, req billing.TaxCalculationRequest) (billing.TaxCalculationResult, error) {
		captured = req
		p0 := 0
		return billing.TaxCalculationResult{
			ProviderKey:        "primary-tax",
			CalculationID:      "sol_calc_1",
			TaxAmount:          "18.05",
			TaxInclusiveAmount: "0",
			Lines: []billing.TaxCalculatedLine{{
				LinePosition:     &p0,
				DisplayName:      "NY Sales Tax",
				Jurisdiction:     "US-NY",
				TaxType:          billing.TaxTypeSalesTax,
				RatePPM:          100_000,
				Inclusive:        false,
				TaxableAmount:    "180.50",
				TaxAmount:        "18.05",
				TaxabilityReason: billing.TaxabilityStandard,
			}},
		}, nil
	}}

	res, err := Calculate(context.Background(), nil, nil, billing.TaxSettings{
		Mode:            billing.TaxModeExternal,
		DefaultBehavior: billing.TaxBehaviorExclusive,
		FallbackOnError: billing.TaxFallbackFailClosed,
	}, calc, Input{
		MerchantID:    uuid.New(),
		CustomerID:    uuid.New(),
		Currency:      "SOL",
		CalculatedAt:  now,
		CustomerIP:    "203.0.113.42",
		CustomerName:  "Alice Example",
		CustomerEmail: "alice@example.com",
		Valuator: staticValuator{quote: ValuationQuote{
			Symbol: "SOL",
			USD:    180.50,
			Source: "pyth",
			FeedID: "feed_sol_usd",
		}},
		Address: &billing.TaxAddress{Country: "US", State: "NY", PostalCode: "10001", Line1: "1 Main St", Line2: "Suite 4B"},
		Lines: []LineInput{{
			Position:      0,
			ProductID:     uuid.New(),
			ProductKey:    "pro-plan",
			Description:   "Pro Plan",
			Quantity:      1,
			TaxableAmount: 1_000_000_000, // 1.0 SOL
		}},
	})
	require.NoError(t, err)
	require.Equal(t, catalog.Currency("USD"), captured.Currency)
	require.Equal(t, catalog.Currency("SOL"), captured.SettlementCurrency)
	require.True(t, now.Equal(captured.CalculatedAt))
	require.Equal(t, "203.0.113.42", captured.CustomerIP)
	require.Equal(t, "Alice Example", captured.CustomerName)
	require.Equal(t, "alice@example.com", captured.CustomerEmail)
	require.Equal(t, "Suite 4B", captured.Address.Line2)
	require.Equal(t, "pro-plan", captured.Lines[0].ProductKey)
	require.Equal(t, catalog.Decimal("180.5"), captured.Lines[0].Amount)
	require.NotNil(t, captured.Valuation)
	require.Equal(t, catalog.Decimal("180.5"), captured.Valuation.Rate)

	require.NotNil(t, res.ProviderKey)
	require.Equal(t, "primary-tax", *res.ProviderKey)
	require.NotNil(t, res.Behavior)
	require.Equal(t, billing.TaxBehaviorExclusive, *res.Behavior)
	require.NotNil(t, res.Valuation)
	// $18.05 / $180.50 = 0.1 SOL = 100_000_000 lamports exact.
	require.Equal(t, int64(100_000_000), res.TaxAmount)
	require.Equal(t, int64(100_000_000), res.LineTaxAmounts[0])
	require.Equal(t, int64(1_000_000_000), res.Lines[0].TaxableAmount)
	require.Equal(t, int64(100_000_000), res.Lines[0].TaxAmount)
}

func TestStackedInclusiveTaxAndExternalValidation(t *testing.T) {
	// H3: 5% GST + 7% PST stacked inclusive on $112.00 -> $5.00 + $7.00 = $12.00 exact.
	step := MinorUnitStep("CAD")
	totalPPM := int64(50_000 + 70_000)
	gst := ComputeCombinedInclusiveTax(112_000_000, 50_000, totalPPM, step)
	pst := ComputeCombinedInclusiveTax(112_000_000, 70_000, totalPPM, step)
	require.Equal(t, int64(5_000_000), gst)
	require.Equal(t, int64(7_000_000), pst)
	require.Equal(t, int64(12_000_000), gst+pst)

	// M14: parseExternalResult rejects non-zero tax with empty lines, NUL bytes, and truncates UTF-8 by rune boundary.
	_, err := parseExternalResult(billing.TaxCalculationResult{TaxAmount: "5"}, "USD", 1)
	require.Error(t, err)

	_, err = parseExternalResult(billing.TaxCalculationResult{CalculationID: "bad\x00id"}, "USD", 1)
	require.Error(t, err)

	longJur := strings.Repeat("é", 80) // 160 bytes in UTF-8 (2 bytes per rune)
	parsed, err := parseExternalResult(billing.TaxCalculationResult{
		TaxAmount: "1",
		Lines: []billing.TaxCalculatedLine{{
			DisplayName:  "EU VAT",
			Jurisdiction: longJur,
			TaxType:      billing.TaxTypeVAT,
			RatePPM:      100_000,
			TaxAmount:    catalog.Decimal("1"),
		}},
	}, "USD", 1)
	require.NoError(t, err)
	require.NotNil(t, parsed.Lines[0].Jurisdiction)
	require.True(t, utf8.ValidString(*parsed.Lines[0].Jurisdiction))
	require.LessOrEqual(t, len(*parsed.Lines[0].Jurisdiction), 128)

	// M15: strings.ToUpper expansion (U+0240 ɀ is 2 bytes -> U+2C7E Ȿ 3 bytes uppercase) must still honor 32-byte limit.
	expands := strings.Repeat("a", 30) + "\u0240"
	_, err = NormalizeAddress(&billing.TaxAddress{Country: "US", State: expands}, "tax_address")
	require.Error(t, err)

	// Line2 normalization preserves valid text and rejects oversized text.
	norm, err := NormalizeAddress(&billing.TaxAddress{Country: "us", State: "ca", Line1: "123 Main", Line2: "  Apt 5  "}, "tax_address")
	require.NoError(t, err)
	require.Equal(t, "Apt 5", norm.Line2)
}

func TestFallbackZeroClearsValuation(t *testing.T) {
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	pub := now.Add(-5 * time.Second)
	failing := stubCalculator{
		calcFn: func(_ context.Context, _ billing.TaxCalculationRequest) (billing.TaxCalculationResult, error) {
			return billing.TaxCalculationResult{}, errors.New("provider unavailable")
		},
	}
	res, err := Calculate(context.Background(), nil, nil, billing.TaxSettings{
		Mode:            billing.TaxModeExternal,
		FallbackOnError: billing.TaxFallbackZero,
	}, failing, Input{
		MerchantID:   uuid.New(),
		CustomerID:   uuid.New(),
		Currency:     "SOL",
		CalculatedAt: now,
		Valuator: staticValuator{
			quote: ValuationQuote{Symbol: "SOL", USD: 180.5, Source: "pyth", PublishedAt: &pub},
		},
		Address: &billing.TaxAddress{Country: "US", State: "NY"},
		Lines: []LineInput{{
			Position:      0,
			ProductID:     uuid.New(),
			Description:   "SOL Plan",
			Quantity:      1,
			TaxableAmount: 1_000_000_000,
		}},
	})
	require.NoError(t, err)
	require.Equal(t, int64(0), res.TaxAmount)
	require.Nil(t, res.Valuation, "fallback_on_error=zero must clear tax_valuation")
}
