package tax

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/integrations/tax/taxhttp"
)

// Owner decision (2026-12-06): Built-in manual tax rates were retired; shipping
// tax calculation is evaluated exclusively through external TaxCalculator.
func TestExternalTaxPassesShippingAndInputFingerprintIncludesShipping(t *testing.T) {
	mid := uuid.New()
	cid := uuid.New()
	base := Input{
		MerchantID:      mid,
		CustomerID:      cid,
		Currency:        "USD",
		Address:         AddressFromShipping(&billing.ShippingAddress{Line1: "123 Market St", Line2: "Floor 2", City: "San Francisco", State: "CA", PostalCode: "94105", Country: "us"}),
		ShippingAmount:  5_990_000,
		ShippingTaxable: true,
		ShippingTaxCode: "txcd_92010001",
		Lines: []LineInput{
			{Position: 0, ProductID: uuid.New(), ProductKey: "physical-book", Description: "Physical Book", Quantity: 1, TaxableAmount: 20_000_000},
		},
	}
	require.NotNil(t, base.Address)
	require.Equal(t, "US", base.Address.Country)
	require.Equal(t, "CA", base.Address.State)
	require.Equal(t, "Floor 2", base.Address.Line2)

	// InputFingerprint must change whenever ShippingAmount, ShippingTaxable, or ShippingTaxCode changes.
	fpBase := InputFingerprint(base)
	diffAmt := base
	diffAmt.ShippingAmount = 9_990_000
	require.NotEqual(t, fpBase, InputFingerprint(diffAmt))

	diffTaxable := base
	diffTaxable.ShippingTaxable = false
	require.NotEqual(t, fpBase, InputFingerprint(diffTaxable))

	diffCode := base
	diffCode.ShippingTaxCode = "txcd_other"
	require.NotEqual(t, fpBase, InputFingerprint(diffCode))

	// External TaxCalculator receives ShippingAmount + ShippingTaxCode and can return order-level tax line.
	var captured billing.TaxCalculationRequest
	calc := stubCalculator{calcFn: func(_ context.Context, req billing.TaxCalculationRequest) (billing.TaxCalculationResult, error) {
		captured = req
		p0 := 0
		return billing.TaxCalculationResult{
			CalculationID: "calc_ship_1",
			TaxAmount:     "2.60",
			Lines: []billing.TaxCalculatedLine{
				{LinePosition: &p0, DisplayName: "State Tax", TaxType: billing.TaxTypeSalesTax, RatePPM: 100_000, TaxableAmount: "20.00", TaxAmount: "2.00", TaxabilityReason: billing.TaxabilityStandard},
				{LinePosition: nil, DisplayName: "Shipping Tax", TaxType: billing.TaxTypeSalesTax, RatePPM: 100_000, TaxableAmount: "5.99", TaxAmount: "0.60", TaxabilityReason: billing.TaxabilityStandard},
			},
		}, nil
	}}
	res, err := Calculate(context.Background(), nil, nil, billing.TaxSettings{
		Mode:            billing.TaxModeExternal,
		DefaultBehavior: billing.TaxBehaviorExclusive,
		FallbackOnError: billing.TaxFallbackFailClosed,
	}, calc, base)
	require.NoError(t, err)
	require.Equal(t, catalog.Decimal("5.99"), captured.ShippingAmount)
	require.Equal(t, "txcd_92010001", captured.ShippingTaxCode)
	require.Equal(t, "physical-book", captured.Lines[0].ProductKey)
	require.Equal(t, int64(2_600_000), res.TaxAmount)
	require.Len(t, res.Lines, 2)
	require.Nil(t, res.Lines[1].LinePosition)
	require.Equal(t, int64(600_000), res.Lines[1].TaxAmount)
}

func TestExternalCalculateTimeoutMatchesTaxHTTPDefault(t *testing.T) {
	require.Equal(t, taxhttp.DefaultTimeout, ExternalCalculateTimeout)
	require.Equal(t, 10*time.Second, ExternalCalculateTimeout)

	in := Input{
		MerchantID: uuid.New(),
		CustomerID: uuid.New(),
		Currency:   "USD",
		Address:    &billing.TaxAddress{Country: "US", State: "CA", PostalCode: "94105"},
		Lines: []LineInput{
			{Position: 0, ProductID: uuid.New(), ProductKey: "pro", Description: "Pro", Quantity: 1, TaxableAmount: 10_000_000},
		},
	}
	settings := billing.TaxSettings{
		Mode:            billing.TaxModeExternal,
		DefaultBehavior: billing.TaxBehaviorExclusive,
		FallbackOnError: billing.TaxFallbackFailClosed,
	}

	var gotRemaining time.Duration
	calc := stubCalculator{calcFn: func(ctx context.Context, _ billing.TaxCalculationRequest) (billing.TaxCalculationResult, error) {
		dl, ok := ctx.Deadline()
		require.True(t, ok, "external tax Calculate must carry a deadline")
		gotRemaining = time.Until(dl)
		return billing.TaxCalculationResult{CalculationID: "calc_1", TaxAmount: "0"}, nil
	}}

	_, err := Calculate(context.Background(), nil, nil, settings, calc, in)
	require.NoError(t, err)
	require.Greater(t, gotRemaining, 8*time.Second)
	require.LessOrEqual(t, gotRemaining, 11*time.Second)

	shortCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_, err = Calculate(shortCtx, nil, nil, settings, calc, in)
	require.NoError(t, err)
	require.LessOrEqual(t, gotRemaining, 2500*time.Millisecond)
}
