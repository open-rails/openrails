package tax

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/db/gen"
)

type fakeTaxRateDB struct {
	pgx.Tx
	rates []gen.BillingTaxRate
}

func (f *fakeTaxRateDB) Query(_ context.Context, _ string, _ ...any) (pgx.Rows, error) {
	return &fakeTaxRateRows{items: f.rates, idx: -1}, nil
}

func (f *fakeTaxRateDB) Exec(context.Context, string, ...any) (pgconn.CommandTag, error) {
	return pgconn.CommandTag{}, nil
}

func (f *fakeTaxRateDB) QueryRow(context.Context, string, ...any) pgx.Row {
	return fakeTaxEmptyRow{}
}

type fakeTaxEmptyRow struct{}

func (fakeTaxEmptyRow) Scan(...any) error { return pgx.ErrNoRows }

type fakeTaxRateRows struct {
	pgx.Rows
	items []gen.BillingTaxRate
	idx   int
}

func (r *fakeTaxRateRows) Close()     {}
func (r *fakeTaxRateRows) Err() error { return nil }
func (r *fakeTaxRateRows) Next() bool { r.idx++; return r.idx < len(r.items) }
func (r *fakeTaxRateRows) Scan(dest ...any) error {
	it := r.items[r.idx]
	*(dest[0].(*uuid.UUID)) = it.MerchantID
	*(dest[1].(*uuid.UUID)) = it.ID
	*(dest[2].(*string)) = it.DisplayName
	*(dest[3].(**string)) = it.Jurisdiction
	*(dest[4].(*string)) = it.Country
	*(dest[5].(**string)) = it.State
	*(dest[6].(**string)) = it.PostalCodePrefix
	*(dest[7].(*string)) = it.TaxType
	*(dest[8].(*int32)) = it.RatePpm
	*(dest[9].(*bool)) = it.Inclusive
	*(dest[10].(*bool)) = it.Active
	return nil
}

func TestManualTaxOnShippingTaxableTrueVsFalse(t *testing.T) {
	mid := uuid.New()
	cid := uuid.New()
	rateID := uuid.New()
	ca := "CA"
	jur := "California"
	q := gen.New(&fakeTaxRateDB{
		rates: []gen.BillingTaxRate{
			{
				MerchantID:   mid,
				ID:           rateID,
				DisplayName:  "CA Sales Tax",
				Jurisdiction: &jur,
				Country:      "US",
				State:        &ca,
				TaxType:      string(billing.TaxTypeSalesTax),
				RatePpm:      100_000, // 10%
				Inclusive:    false,
				Active:       true,
			},
		},
	})
	settings := billing.TaxSettings{Mode: billing.TaxModeManual}
	baseInput := Input{
		MerchantID:     mid,
		CustomerID:     cid,
		Currency:       "USD",
		Address:        &billing.TaxAddress{Country: "US", State: "CA", PostalCode: "94105"},
		ShippingAmount: 5_000_000, // $5.00
		Lines: []LineInput{
			{Position: 0, ProductID: uuid.New(), Description: "Hoodie", Quantity: 1, TaxableAmount: 20_000_000}, // $20.00
		},
	}

	// Taxable: false -> only line 0 is taxed ($2.00); shipping is NOT taxed.
	nonTaxable := baseInput
	nonTaxable.ShippingTaxable = false
	resFalse, err := Calculate(context.Background(), q, nil, settings, nil, nonTaxable)
	require.NoError(t, err)
	require.Equal(t, int64(2_000_000), resFalse.TaxAmount)
	require.Len(t, resFalse.Lines, 1)
	require.NotNil(t, resFalse.Lines[0].LinePosition)
	require.Equal(t, 0, *resFalse.Lines[0].LinePosition)

	// Taxable: true -> line 0 ($2.00) + order-level shipping tax line ($0.50, line_position = NULL).
	taxable := baseInput
	taxable.ShippingTaxable = true
	resTrue, err := Calculate(context.Background(), q, nil, settings, nil, taxable)
	require.NoError(t, err)
	require.Equal(t, int64(2_500_000), resTrue.TaxAmount)
	require.Equal(t, int64(2_000_000), resTrue.LineTaxAmounts[0])
	require.Len(t, resTrue.Lines, 2)
	require.NotNil(t, resTrue.Lines[0].LinePosition)
	require.Equal(t, 0, *resTrue.Lines[0].LinePosition)
	require.Nil(t, resTrue.Lines[1].LinePosition, "shipping tax line must be order-level (line_position = NULL)")
	require.Equal(t, int64(5_000_000), resTrue.Lines[1].TaxableAmount)
	require.Equal(t, int64(500_000), resTrue.Lines[1].TaxAmount)
}

func TestExternalTaxPassesShippingAndInputFingerprintIncludesShipping(t *testing.T) {
	mid := uuid.New()
	cid := uuid.New()
	base := Input{
		MerchantID:      mid,
		CustomerID:      cid,
		Currency:        "USD",
		Address:         AddressFromShipping(&billing.ShippingAddress{Line1: "123 Market St", City: "San Francisco", State: "CA", PostalCode: "94105", Country: "us"}),
		ShippingAmount:  5_990_000,
		ShippingTaxable: true,
		ShippingTaxCode: "txcd_92010001",
		Lines: []LineInput{
			{Position: 0, ProductID: uuid.New(), Description: "Physical Book", Quantity: 1, TaxableAmount: 20_000_000},
		},
	}
	require.NotNil(t, base.Address)
	require.Equal(t, "US", base.Address.Country)
	require.Equal(t, "CA", base.Address.State)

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
	require.Equal(t, int64(2_600_000), res.TaxAmount)
	require.Len(t, res.Lines, 2)
	require.Nil(t, res.Lines[1].LinePosition)
	require.Equal(t, int64(600_000), res.Lines[1].TaxAmount)
}
