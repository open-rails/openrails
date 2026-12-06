package tax

import (
	"context"
	"errors"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/db/gen"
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

func TestResolveManualRatesSpecificity(t *testing.T) {
	strPtr := func(s string) *string { return &s }
	usCountry := gen.BillingTaxRate{ID: uuid.New(), Country: "US", TaxType: "sales_tax", RatePpm: 50_000, Active: true}
	usCA := gen.BillingTaxRate{ID: uuid.New(), Country: "US", State: strPtr("CA"), TaxType: "sales_tax", RatePpm: 72_500, Active: true}
	usCA941 := gen.BillingTaxRate{ID: uuid.New(), Country: "US", State: strPtr("CA"), PostalCodePrefix: strPtr("941"), TaxType: "sales_tax", RatePpm: 86_250, Active: true}
	usCA94105 := gen.BillingTaxRate{ID: uuid.New(), Country: "US", State: strPtr("CA"), PostalCodePrefix: strPtr("94105"), TaxType: "sales_tax", RatePpm: 88_750, Active: true}
	usCAInactive := gen.BillingTaxRate{ID: uuid.New(), Country: "US", State: strPtr("CA"), PostalCodePrefix: strPtr("94105"), TaxType: "sales_tax", RatePpm: 99_000, Active: false}
	caGST := gen.BillingTaxRate{ID: uuid.New(), Country: "CA", TaxType: "gst", RatePpm: 50_000, Active: true}
	caQCQST := gen.BillingTaxRate{ID: uuid.New(), Country: "CA", State: strPtr("QC"), TaxType: "qst", RatePpm: 99_750, Active: true}

	usCandidates := []gen.BillingTaxRate{usCountry, usCA, usCA941, usCA94105, usCAInactive}

	// Longest postal prefix wins over shorter prefix, state, and country.
	got := ResolveManualRates(usCandidates, billing.TaxAddress{Country: "US", State: "CA", PostalCode: "94105-1234"})
	require.Len(t, got, 1)
	require.Equal(t, usCA94105.ID, got[0].ID)

	// Shorter postal prefix wins over state when 94105 does not match.
	got = ResolveManualRates(usCandidates, billing.TaxAddress{Country: "US", State: "CA", PostalCode: "94107"})
	require.Len(t, got, 1)
	require.Equal(t, usCA941.ID, got[0].ID)

	// State wins over country when no postal matches.
	got = ResolveManualRates(usCandidates, billing.TaxAddress{Country: "US", State: "CA", PostalCode: "90210"})
	require.Len(t, got, 1)
	require.Equal(t, usCA.ID, got[0].ID)

	// Country fallback when state does not match.
	got = ResolveManualRates(usCandidates, billing.TaxAddress{Country: "US", State: "TX", PostalCode: "73301"})
	require.Len(t, got, 1)
	require.Equal(t, usCountry.ID, got[0].ID)

	// Distinct tax types stack cleanly (Canada GST + Quebec QST).
	got = ResolveManualRates([]gen.BillingTaxRate{caGST, caQCQST}, billing.TaxAddress{Country: "CA", State: "QC"})
	require.Len(t, got, 2)
	require.Equal(t, "gst", got[0].TaxType)
	require.Equal(t, "qst", got[1].TaxType)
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
}
