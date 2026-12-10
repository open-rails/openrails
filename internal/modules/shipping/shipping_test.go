package shipping

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/shared/apperr"
	"github.com/open-rails/openrails/internal/shippingproviders"
)

func strPtr(s string) *string { return &s }
func intPtr(n int) *int       { return &n }
func int32Ptr(n int32) *int32 { return &n }
func int64Ptr(n int64) *int64 { return &n }

func testSecret() string {
	raw := []byte("0123456789abcdef0123456789abcdef")
	return "whsec_" + base64.StdEncoding.EncodeToString(raw)
}

func TestComputeDeliveryWindowAndBusinessDays(t *testing.T) {
	// Friday 2026-12-04 15:00 UTC.
	friday := time.Date(2026, 12, 4, 15, 0, 0, 0, time.UTC)

	t.Run("skips Saturday and Sunday across weekend", func(t *testing.T) {
		// Handling 1-2 business days + transit 2-3 business days = 3-5 business days.
		// Fri Dec 4 + 3 bdays -> Mon 7 (1), Tue 8 (2), Wed 9 (3).
		// Fri Dec 4 + 5 bdays -> Thu 10 (4), Fri 11 (5).
		est := ComputeDeliveryWindow(friday, time.UTC, intPtr(1), intPtr(2), intPtr(2), intPtr(3))
		require.NotNil(t, est)
		require.Equal(t, intPtr(1), est.HandlingDaysMin)
		require.Equal(t, intPtr(2), est.HandlingDaysMax)
		require.Equal(t, intPtr(2), est.TransitDaysMin)
		require.Equal(t, intPtr(3), est.TransitDaysMax)
		require.Equal(t, strPtr("2026-12-09"), est.EstimatedDeliveryMin)
		require.Equal(t, strPtr("2026-12-11"), est.EstimatedDeliveryMax)
	})

	t.Run("spans two weekends accurately", func(t *testing.T) {
		// Fri Dec 4 + 6 bdays -> Mon Dec 14.
		got := AddBusinessDays(friday, time.UTC, 6)
		require.Equal(t, "2026-12-14", got.Format("2006-01-02"))
	})

	t.Run("weekend start advances to Monday", func(t *testing.T) {
		sat := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)
		sun := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)
		require.Equal(t, "2026-12-07", AddBusinessDays(sat, time.UTC, 0).Format("2006-01-02"))
		require.Equal(t, "2026-12-07", AddBusinessDays(sun, time.UTC, 0).Format("2006-01-02"))
		require.Equal(t, "2026-12-07", AddBusinessDays(sat, time.UTC, 1).Format("2006-01-02"))
		require.Equal(t, "2026-12-07", AddBusinessDays(sun, time.UTC, 1).Format("2006-01-02"))
	})

	t.Run("respects merchant timezone across midnight boundary", func(t *testing.T) {
		// 2026-12-04 02:00 UTC is Thu Dec 3 21:00 in America/New_York and Fri Dec 4 11:00 in Asia/Tokyo.
		instant := time.Date(2026, 12, 4, 2, 0, 0, 0, time.UTC)
		ny, err := time.LoadLocation("America/New_York")
		require.NoError(t, err)
		tokyo, err := time.LoadLocation("Asia/Tokyo")
		require.NoError(t, err)

		// +1 business day from Thu Dec 3 (NY) -> Fri Dec 4.
		require.Equal(t, "2026-12-04", AddBusinessDays(instant, ny, 1).Format("2006-01-02"))
		// +1 business day from Fri Dec 4 (Tokyo) -> Mon Dec 7 (skips Sat/Sun).
		require.Equal(t, "2026-12-07", AddBusinessDays(instant, tokyo, 1).Format("2006-01-02"))
	})

	t.Run("nil when no bounds set", func(t *testing.T) {
		require.Nil(t, ComputeDeliveryWindow(friday, time.UTC, nil, nil, nil, nil))
	})

	t.Run("handling only preserves handling days without fabricating delivery dates", func(t *testing.T) {
		est := ComputeDeliveryWindow(friday, time.UTC, intPtr(1), intPtr(2), nil, nil)
		require.NotNil(t, est)
		require.Equal(t, intPtr(1), est.HandlingDaysMin)
		require.Equal(t, intPtr(2), est.HandlingDaysMax)
		require.Nil(t, est.EstimatedDeliveryMin)
		require.Nil(t, est.EstimatedDeliveryMax)
	})

	t.Run("transit only treats missing handling as zero", func(t *testing.T) {
		est := ComputeDeliveryWindow(friday, time.UTC, nil, nil, intPtr(1), intPtr(2))
		require.NotNil(t, est)
		require.Equal(t, strPtr("2026-12-07"), est.EstimatedDeliveryMin)
		require.Equal(t, strPtr("2026-12-08"), est.EstimatedDeliveryMax)
	})
}

func TestResolveManualRatesSpecificity(t *testing.T) {
	wildcard := gen.BillingShippingRate{ID: uuid.New(), Code: "standard", DisplayName: "Global", Currency: "USD", Country: "*", BaseAmount: 20_000_000, Active: true}
	usCountry := gen.BillingShippingRate{ID: uuid.New(), Code: "standard", DisplayName: "US", Currency: "USD", Country: "US", BaseAmount: 10_000_000, Active: true}
	usCA := gen.BillingShippingRate{ID: uuid.New(), Code: "standard", DisplayName: "US CA", Currency: "USD", Country: "US", State: strPtr("CA"), BaseAmount: 8_000_000, Active: true}
	usCA941 := gen.BillingShippingRate{ID: uuid.New(), Code: "standard", DisplayName: "SF 941", Currency: "USD", Country: "US", State: strPtr("CA"), PostalCodePrefix: strPtr("941"), BaseAmount: 6_000_000, Active: true}
	usCA94105 := gen.BillingShippingRate{ID: uuid.New(), Code: "standard", DisplayName: "SF 94105", Currency: "USD", Country: "US", State: strPtr("CA"), PostalCodePrefix: strPtr("94105"), BaseAmount: 5_000_000, Active: true}
	usCAInactive := gen.BillingShippingRate{ID: uuid.New(), Code: "standard", DisplayName: "Inactive", Currency: "USD", Country: "US", State: strPtr("CA"), PostalCodePrefix: strPtr("94105"), BaseAmount: 1_000_000, Active: false}
	heavyUS := gen.BillingShippingRate{ID: uuid.New(), Code: "standard", DisplayName: "Heavy US", ShippingProfile: strPtr("heavy"), Currency: "USD", Country: "US", BaseAmount: 35_000_000, Active: true}
	expressUS := gen.BillingShippingRate{ID: uuid.New(), Code: "express", DisplayName: "US Express", Currency: "USD", Country: "US", BaseAmount: 15_000_000, Active: true}

	candidates := []gen.BillingShippingRate{wildcard, usCountry, usCA, usCA941, usCA94105, usCAInactive, heavyUS, expressUS}

	// Longest postal prefix wins for catch-all profile.
	got := ResolveManualRates(candidates, "USD", billing.ShippingAddress{Country: "US", State: "CA", PostalCode: "94105-1234"}, "apparel")
	require.Len(t, got, 2)
	require.Equal(t, usCA94105.ID, got["standard"].ID)
	require.Equal(t, expressUS.ID, got["express"].ID)

	// Shorter postal prefix wins when 94105 doesn't match.
	got = ResolveManualRates(candidates, "USD", billing.ShippingAddress{Country: "US", State: "CA", PostalCode: "94107"}, "apparel")
	require.Equal(t, usCA941.ID, got["standard"].ID)

	// State beats country.
	got = ResolveManualRates(candidates, "USD", billing.ShippingAddress{Country: "US", State: "CA", PostalCode: "90210"}, "apparel")
	require.Equal(t, usCA.ID, got["standard"].ID)

	// Country beats wildcard "*".
	got = ResolveManualRates(candidates, "USD", billing.ShippingAddress{Country: "US", State: "NY", PostalCode: "10001"}, "apparel")
	require.Equal(t, usCountry.ID, got["standard"].ID)

	// Wildcard "*" matches international destinations.
	got = ResolveManualRates(candidates, "USD", billing.ShippingAddress{Country: "JP", PostalCode: "100-0001"}, "apparel")
	require.Len(t, got, 1)
	require.Equal(t, wildcard.ID, got["standard"].ID)

	// Profile-specific rate beats catch-all even when catch-all has tighter postal specificity.
	got = ResolveManualRates(candidates, "USD", billing.ShippingAddress{Country: "US", State: "CA", PostalCode: "94105"}, "heavy")
	require.Equal(t, heavyUS.ID, got["standard"].ID)
	require.Equal(t, expressUS.ID, got["express"].ID)
}

func TestCalculateManualOptionsPricingThresholdsAndSelection(t *testing.T) {
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC) // Friday
	standardRate := gen.BillingShippingRate{
		ID:                  uuid.New(),
		Code:                "standard",
		DisplayName:         "Standard Ground",
		Currency:            "USD",
		Country:             "US",
		BaseAmount:          5_000_000,            // $5.00
		PerExtraUnitAmount:  1_500_000,            // +$1.50 per extra unit
		FreeThresholdAmount: int64Ptr(50_000_000), // Free at >= $50.00
		TransitDaysMin:      int32Ptr(3),
		TransitDaysMax:      int32Ptr(5),
		Active:              true,
	}
	expressRate := gen.BillingShippingRate{
		ID:                 uuid.New(),
		Code:               "express",
		DisplayName:        "Express 2-Day",
		Currency:           "USD",
		Country:            "US",
		BaseAmount:         14_990_000, // $14.99
		PerExtraUnitAmount: 2_000_000,  // +$2.00 per extra unit
		HandlingDaysMin:    int32Ptr(0),
		HandlingDaysMax:    int32Ptr(1),
		TransitDaysMin:     int32Ptr(2),
		TransitDaysMax:     int32Ptr(2),
		Active:             true,
	}
	candidates := []gen.BillingShippingRate{standardRate, expressRate}
	dest := &billing.ShippingAddress{Line1: "123 Main", City: "Austin", State: "TX", PostalCode: "78701", Country: "US"}

	t.Run("multi-unit pricing and default handling days fallback", func(t *testing.T) {
		settings := billing.ShippingSettings{
			Mode:                   billing.ShippingModeManual,
			FreeShippingBasis:      billing.FreeShippingBasisPostDiscount,
			DefaultHandlingDaysMin: intPtr(1),
			DefaultHandlingDaysMax: intPtr(1),
		}
		lines := []LineInput{
			{Position: 0, ShippingProfile: "apparel", Quantity: 3, Amount: 40_000_000},
		}
		opts, err := CalculateManualOptions(candidates, settings, Input{
			Currency:    "USD",
			Destination: dest,
			Subtotal:    40_000_000,
			Lines:       lines,
		}, lines, now, time.UTC)
		require.NoError(t, err)
		require.Len(t, opts, 2)

		// Standard: $5.00 + 2 * $1.50 = $8.00; handling falls back to settings (1..1) + transit (3..5) = 4..6 bdays.
		require.Equal(t, "standard", opts[0].Code)
		require.Equal(t, int64(8_000_000), opts[0].Amount)
		require.False(t, opts[0].FreeShipping)
		require.NotNil(t, opts[0].DeliveryEstimate)
		require.Equal(t, intPtr(1), opts[0].DeliveryEstimate.HandlingDaysMin)
		require.Equal(t, strPtr("2026-12-10"), opts[0].DeliveryEstimate.EstimatedDeliveryMin)
		require.Equal(t, strPtr("2026-12-14"), opts[0].DeliveryEstimate.EstimatedDeliveryMax)

		// Express: $14.99 + 2 * $2.00 = $18.99; uses rate's own handling 0..1 + transit 2..2 = 2..3 bdays.
		require.Equal(t, "express", opts[1].Code)
		require.Equal(t, int64(18_990_000), opts[1].Amount)
		require.Equal(t, strPtr("2026-12-08"), opts[1].DeliveryEstimate.EstimatedDeliveryMin)
		require.Equal(t, strPtr("2026-12-09"), opts[1].DeliveryEstimate.EstimatedDeliveryMax)
	})

	t.Run("free threshold post_discount vs pre_discount", func(t *testing.T) {
		// Subtotal = $55.00, Discount = $10.00 -> post_discount = $45.00 (< $50 threshold), pre_discount = $55.00 (>= $50).
		lines := []LineInput{
			{Position: 0, ShippingProfile: "apparel", Quantity: 1, Amount: 55_000_000, DiscountAmount: 10_000_000},
		}
		postOpts, err := CalculateManualOptions(candidates, billing.ShippingSettings{
			Mode:              billing.ShippingModeManual,
			FreeShippingBasis: billing.FreeShippingBasisPostDiscount,
		}, Input{
			Currency:       "USD",
			Destination:    dest,
			Subtotal:       55_000_000,
			DiscountAmount: 10_000_000,
			Lines:          lines,
		}, lines, now, time.UTC)
		require.NoError(t, err)
		require.Equal(t, int64(5_000_000), postOpts[0].Amount)
		require.False(t, postOpts[0].FreeShipping)

		preOpts, err := CalculateManualOptions(candidates, billing.ShippingSettings{
			Mode:              billing.ShippingModeManual,
			FreeShippingBasis: billing.FreeShippingBasisPreDiscount,
		}, Input{
			Currency:       "USD",
			Destination:    dest,
			Subtotal:       55_000_000,
			DiscountAmount: 10_000_000,
			Lines:          lines,
		}, lines, now, time.UTC)
		require.NoError(t, err)
		require.Equal(t, int64(0), preOpts[0].Amount)
		require.Equal(t, int64(5_000_000), preOpts[0].OriginalAmount)
		require.True(t, preOpts[0].FreeShipping)
		// Express has no free threshold, stays paid.
		require.Equal(t, int64(14_990_000), preOpts[1].Amount)
	})

	t.Run("free shipping coupon zeroes all options", func(t *testing.T) {
		lines := []LineInput{
			{Position: 0, ShippingProfile: "apparel", Quantity: 1, Amount: 20_000_000},
		}
		opts, err := CalculateManualOptions(candidates, billing.ShippingSettings{Mode: billing.ShippingModeManual}, Input{
			Currency:           "USD",
			Destination:        dest,
			Subtotal:           20_000_000,
			FreeShippingCoupon: true,
			Lines:              lines,
		}, lines, now, time.UTC)
		require.NoError(t, err)
		for _, opt := range opts {
			require.Equal(t, int64(0), opt.Amount)
			require.True(t, opt.FreeShipping)
			require.Greater(t, opt.OriginalAmount, int64(0))
		}
	})

	t.Run("shared catch-all rate does not double charge base_amount across profiles", func(t *testing.T) {
		lines := []LineInput{
			{Position: 0, ShippingProfile: "shirts", Quantity: 1, Amount: 20_000_000},
			{Position: 1, ShippingProfile: "hats", Quantity: 2, Amount: 20_000_000},
		}
		opts, err := CalculateManualOptions(candidates, billing.ShippingSettings{Mode: billing.ShippingModeManual}, Input{
			Currency:    "USD",
			Destination: dest,
			Subtotal:    40_000_000,
			Lines:       lines,
		}, lines, now, time.UTC)
		require.NoError(t, err)
		// Total qty = 3 -> $5.00 + 2 * $1.50 = $8.00 (single base_amount).
		require.Equal(t, int64(8_000_000), opts[0].Amount)
		require.Equal(t, billing.ShippingRateID(standardRate.ID).String(), opts[0].OptionID)
	})
}

func TestDigitalOnlyAndMisconfigurationGuard(t *testing.T) {
	ctx := context.Background()

	// Digital-only cart with ShippingModeNone incurs zero DB queries / zero error.
	calc, err := CalculateInTx(ctx, nil, nil, DefaultSettings(), Input{
		MerchantID: uuid.New(),
		Currency:   "USD",
		Lines: []LineInput{
			{Position: 0, ProductID: uuid.New(), Quantity: 1, Amount: 10_000_000}, // empty ShippingProfile
		},
	})
	require.NoError(t, err)
	require.False(t, calc.RequiresShipping)
	require.Equal(t, billing.ShippingProviderNone, calc.Provider)
	require.Equal(t, int64(0), calc.ShippingAmount)

	// Physical product with ShippingModeNone fails loudly with 400 shipping_not_configured.
	_, err = CalculateInTx(ctx, nil, nil, DefaultSettings(), Input{
		MerchantID: uuid.New(),
		Currency:   "USD",
		Lines: []LineInput{
			{Position: 0, ProductID: uuid.New(), ShippingProfile: "standard", Quantity: 1, Amount: 10_000_000},
		},
	})
	var appErr *apperr.Error
	require.ErrorAs(t, err, &appErr)
	require.Equal(t, http.StatusBadRequest, appErr.Status)
	require.Equal(t, billing.CodeShippingNotConfigured, appErr.Code)

	// Physical product without destination fails with 400 shipping_address_required when AllowMissingAddress=false.
	_, err = CalculateInTx(ctx, nil, nil, billing.ShippingSettings{Mode: billing.ShippingModeManual}, Input{
		MerchantID: uuid.New(),
		Currency:   "USD",
		Lines: []LineInput{
			{Position: 0, ProductID: uuid.New(), ShippingProfile: "standard", Quantity: 1, Amount: 10_000_000},
		},
	})
	require.ErrorAs(t, err, &appErr)
	require.Equal(t, http.StatusBadRequest, appErr.Status)
	require.Equal(t, billing.CodeShippingAddressRequired, appErr.Code)

	// AllowMissingAddress returns empty draft view cleanly without touching DB.
	draftCalc, err := CalculateInTx(ctx, nil, nil, billing.ShippingSettings{Mode: billing.ShippingModeManual}, Input{
		MerchantID:          uuid.New(),
		Currency:            "USD",
		AllowMissingAddress: true,
		Lines: []LineInput{
			{Position: 0, ProductID: uuid.New(), ShippingProfile: "standard", Quantity: 1, Amount: 10_000_000},
		},
	})
	require.NoError(t, err)
	require.True(t, draftCalc.RequiresShipping)
	require.Empty(t, draftCalc.Options)
}

type stubExternalCalculator struct {
	calls atomic.Int32
	fn    func(ctx context.Context, req billing.ShippingQuoteRequest) (billing.ShippingQuoteResult, error)
}

func (s *stubExternalCalculator) Quote(ctx context.Context, req billing.ShippingQuoteRequest) (billing.ShippingQuoteResult, error) {
	s.calls.Add(1)
	return s.fn(ctx, req)
}

func TestExternalPrecomputeFingerprintSelectionAndFallbacks(t *testing.T) {
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	dest := &billing.ShippingAddress{Line1: "500 Howard St", City: "San Francisco", State: "CA", PostalCode: "94105", Country: "US"}
	mid := uuid.New()
	prodID := uuid.New()
	priceID, _ := billing.ParsePriceID("shirt:oneoff:v1")

	baseInput := Input{
		MerchantID:  mid,
		Currency:    "USD",
		Destination: dest,
		Subtotal:    40_000_000,
		Timezone:    "UTC",
		Now:         now,
		Lines: []LineInput{
			{
				Position:        0,
				ProductID:       prodID,
				PriceID:         priceID,
				ShippingProfile: "apparel",
				ShippingSpec:    &catalog.ShippingSpec{WeightGrams: intPtr(450)},
				Description:     "T-Shirt",
				Quantity:        2,
				Amount:          40_000_000,
			},
		},
	}

	t.Run("happy path, TTL clamping, option switching without re-quote, and fingerprint drift", func(t *testing.T) {
		farFuture := now.Add(48 * time.Hour) // should clamp to configured QuoteTTLSeconds (600s)
		stub := &stubExternalCalculator{
			fn: func(_ context.Context, req billing.ShippingQuoteRequest) (billing.ShippingQuoteResult, error) {
				require.Equal(t, catalog.Currency("USD"), req.Currency)
				require.Len(t, req.Lines, 1)
				require.Equal(t, intPtr(450), req.Lines[0].ShippingSpec.WeightGrams)
				return billing.ShippingQuoteResult{
					QuoteID:   "qt_123",
					ExpiresAt: &farFuture,
					Options: []billing.ShippingQuotedOption{
						{
							OptionID:    "opt_express",
							Code:        "express",
							DisplayName: "UPS 2nd Day Air",
							Carrier:     "UPS",
							Service:     "2nd Day Air",
							Amount:      "14.99",
							DeliveryEstimate: &billing.DeliveryEstimate{
								TransitDaysMin: intPtr(2),
								TransitDaysMax: intPtr(2),
								Guaranteed:     true,
							},
						},
						{
							OptionID:    "opt_standard",
							Code:        "standard",
							DisplayName: "UPS Ground",
							Carrier:     "UPS",
							Service:     "Ground",
							Amount:      "5.99",
							DeliveryEstimate: &billing.DeliveryEstimate{
								TransitDaysMin: intPtr(3),
								TransitDaysMax: intPtr(5),
							},
						},
					},
				}, nil
			},
		}
		settings := billing.ShippingSettings{
			Mode:             billing.ShippingModeExternal,
			DefaultSelection: billing.ShippingDefaultCheapest,
			QuoteTTLSeconds:  600,
		}
		pre, err := PrecomputeExternalShipping(context.Background(), nil, settings, stub, baseInput)
		require.NoError(t, err)
		require.NotNil(t, pre)
		require.Equal(t, int32(1), stub.calls.Load())
		require.True(t, pre.Calculation.ExpiresAt.Equal(now.Add(600*time.Second)))

		// CalculateInTx picks cheapest by default without calling external calculator again.
		txCtx := WithPrecomputed(context.Background(), pre)
		calc, err := CalculateInTx(txCtx, nil, nil, settings, baseInput)
		require.NoError(t, err)
		require.Equal(t, billing.ShippingProviderExternal, calc.Provider)
		require.Equal(t, "opt_standard", calc.Selected.OptionID)
		require.Equal(t, int64(5_990_000), calc.ShippingAmount)
		require.Equal(t, strPtr("2026-12-09"), calc.Selected.DeliveryEstimate.EstimatedDeliveryMin)

		// Switching SelectedOptionID reuses the same precomputed quote (zero external calls).
		switched := baseInput
		switched.SelectedOptionID = "opt_express"
		calc2, err := CalculateInTx(txCtx, nil, nil, settings, switched)
		require.NoError(t, err)
		require.Equal(t, "opt_express", calc2.Selected.OptionID)
		require.Equal(t, int64(14_990_000), calc2.ShippingAmount)
		require.Equal(t, int32(1), stub.calls.Load())

		// DefaultSelection=first picks first returned option (opt_express).
		firstSettings := settings
		firstSettings.DefaultSelection = billing.ShippingDefaultFirst
		calcFirst, err := CalculateInTx(txCtx, nil, nil, firstSettings, baseInput)
		require.NoError(t, err)
		require.Equal(t, "opt_express", calcFirst.Selected.OptionID)

		// DefaultSelection=none requires explicit selection when AllowMissingSelection=false.
		noneSettings := settings
		noneSettings.DefaultSelection = billing.ShippingDefaultNone
		_, err = CalculateInTx(txCtx, nil, nil, noneSettings, baseInput)
		var appErr *apperr.Error
		require.ErrorAs(t, err, &appErr)
		require.Equal(t, billing.CodeShippingOptionRequired, appErr.Code)

		// Unknown SelectedOptionID returns 422 shipping_option_unavailable.
		badSel := baseInput
		badSel.SelectedOptionID = "opt_unknown"
		_, err = CalculateInTx(txCtx, nil, nil, settings, badSel)
		require.ErrorAs(t, err, &appErr)
		require.Equal(t, http.StatusUnprocessableEntity, appErr.Status)
		require.Equal(t, billing.CodeShippingOptionUnavailable, appErr.Code)

		// Changing destination causes fingerprint drift -> ErrExternalRecalcNeeded!
		drifted := baseInput
		drifted.Destination = &billing.ShippingAddress{Line1: "999 Other", City: "NYC", State: "NY", PostalCode: "10001", Country: "US"}
		_, err = CalculateInTx(txCtx, nil, nil, settings, drifted)
		require.ErrorIs(t, err, ErrExternalRecalcNeeded)
	})

	t.Run("rejects invalid external payloads: negative, sub-cent, duplicate, NUL, expired", func(t *testing.T) {
		settings := billing.ShippingSettings{Mode: billing.ShippingModeExternal, FallbackOnError: billing.ShippingFallbackFailClosed}
		past := now.Add(-time.Minute)
		cases := []struct {
			name string
			res  billing.ShippingQuoteResult
		}{
			{
				name: "negative amount",
				res:  billing.ShippingQuoteResult{Options: []billing.ShippingQuotedOption{{OptionID: "a", Code: "std", DisplayName: "Std", Amount: "-1.00"}}},
			},
			{
				name: "sub-cent fiat amount",
				res:  billing.ShippingQuoteResult{Options: []billing.ShippingQuotedOption{{OptionID: "a", Code: "std", DisplayName: "Std", Amount: "5.999"}}},
			},
			{
				name: "duplicate option_id",
				res: billing.ShippingQuoteResult{Options: []billing.ShippingQuotedOption{
					{OptionID: "dup", Code: "std", DisplayName: "Std 1", Amount: "5.00"},
					{OptionID: "dup", Code: "exp", DisplayName: "Std 2", Amount: "10.00"},
				}},
			},
			{
				name: "NUL byte in display_name",
				res:  billing.ShippingQuoteResult{Options: []billing.ShippingQuotedOption{{OptionID: "a", Code: "std", DisplayName: "Bad\x00Name", Amount: "5.00"}}},
			},
			{
				name: "already expired quote",
				res:  billing.ShippingQuoteResult{ExpiresAt: &past, Options: []billing.ShippingQuotedOption{{OptionID: "a", Code: "std", DisplayName: "Std", Amount: "5.00"}}},
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				stub := &stubExternalCalculator{fn: func(context.Context, billing.ShippingQuoteRequest) (billing.ShippingQuoteResult, error) {
					return tc.res, nil
				}}
				_, err := PrecomputeExternalShipping(context.Background(), nil, settings, stub, baseInput)
				var appErr *apperr.Error
				require.ErrorAs(t, err, &appErr)
				require.Equal(t, http.StatusServiceUnavailable, appErr.Status)
				require.Equal(t, billing.CodeShippingCalculationFailed, appErr.Code)
			})
		}
	})

	t.Run("timeout or error respects fail_closed vs manual fallback", func(t *testing.T) {
		failing := &stubExternalCalculator{fn: func(context.Context, billing.ShippingQuoteRequest) (billing.ShippingQuoteResult, error) {
			return billing.ShippingQuoteResult{}, errors.New("carrier timeout")
		}}
		_, err := PrecomputeExternalShipping(context.Background(), nil, billing.ShippingSettings{
			Mode:            billing.ShippingModeExternal,
			FallbackOnError: billing.ShippingFallbackFailClosed,
		}, failing, baseInput)
		var appErr *apperr.Error
		require.ErrorAs(t, err, &appErr)
		require.Equal(t, http.StatusServiceUnavailable, appErr.Status)
		require.Equal(t, billing.CodeShippingCalculationFailed, appErr.Code)

		pre, err := PrecomputeExternalShipping(context.Background(), nil, billing.ShippingSettings{
			Mode:            billing.ShippingModeExternal,
			FallbackOnError: billing.ShippingFallbackManual,
		}, failing, baseInput)
		require.NoError(t, err)
		require.NotNil(t, pre)
		require.True(t, pre.FallbackToManual)
		require.Nil(t, pre.Calculation)
	})
}

func TestWebhookCalculatorSigningAndErrors(t *testing.T) {
	secret := testSecret()
	fixedNow := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)

	t.Run("signs request per Standard Webhooks and decodes quote", func(t *testing.T) {
		var gotHeaders http.Header
		var gotBody []byte
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			require.Equal(t, http.MethodPost, r.Method)
			require.Equal(t, "application/json", r.Header.Get("Content-Type"))
			gotHeaders = r.Header.Clone()
			var err error
			gotBody, err = io.ReadAll(r.Body)
			require.NoError(t, err)

			// Verify Standard Webhooks HMAC signature.
			msgID := r.Header.Get("webhook-id")
			tsStr := r.Header.Get("webhook-timestamp")
			sig := r.Header.Get("webhook-signature")
			require.True(t, strings.HasPrefix(msgID, "msg_"))
			tsUnix, err := strconv.ParseInt(tsStr, 10, 64)
			require.NoError(t, err)
			require.Equal(t, fixedNow.Unix(), tsUnix)
			expectedSig := billing.SignStandardWebhook(msgID, time.Unix(tsUnix, 0).UTC(), gotBody, secret)
			require.Equal(t, expectedSig, sig)

			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(billing.ShippingQuoteResult{
				QuoteID: "wh_qt_1",
				Options: []billing.ShippingQuotedOption{
					{
						OptionID:    "usps_priority",
						Code:        "standard",
						DisplayName: "USPS Priority",
						Carrier:     "USPS",
						Service:     "Priority Mail",
						Amount:      "7.50",
						DeliveryEstimate: &billing.DeliveryEstimate{
							TransitDaysMin: intPtr(2),
							TransitDaysMax: intPtr(3),
						},
					},
				},
			})
		}))
		defer srv.Close()

		calc, err := NewWebhookCalculator(billing.ShippingWebhookConfig{
			URL:            srv.URL + "/shipping/quote",
			SigningSecret:  secret,
			TimeoutSeconds: 5,
		}, WithWebhookClock(func() time.Time { return fixedNow }))
		require.NoError(t, err)

		req := billing.ShippingQuoteRequest{
			MerchantID:        billing.MerchantID(uuid.New()),
			Currency:          "USD",
			Destination:       billing.ShippingAddress{Line1: "1 Market St", City: "San Francisco", State: "CA", PostalCode: "94105", Country: "US"},
			Subtotal:          "25.00",
			DiscountAmount:    "0.00",
			FreeShippingBasis: billing.FreeShippingBasisPostDiscount,
			Lines: []billing.ShippingQuoteLine{
				{Position: 0, ProductID: billing.ProductID(uuid.New()), ShippingProfile: "standard", Description: "Book", Quantity: 1, Amount: "25.00", DiscountAmount: "0.00"},
			},
		}
		res, err := calc.Quote(context.Background(), req)
		require.NoError(t, err)
		require.Equal(t, "wh_qt_1", res.QuoteID)
		require.Len(t, res.Options, 1)
		require.Equal(t, catalog.Decimal("7.50"), res.Options[0].Amount)
		require.NotEmpty(t, gotHeaders.Get("webhook-signature"))
		require.NotEmpty(t, gotBody)
	})

	t.Run("non-200 status returns error", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "upstream down", http.StatusBadGateway)
		}))
		defer srv.Close()

		calc, err := NewWebhookCalculator(billing.ShippingWebhookConfig{
			URL:           srv.URL,
			SigningSecret: secret,
		})
		require.NoError(t, err)
		_, err = calc.Quote(context.Background(), billing.ShippingQuoteRequest{Currency: "USD"})
		require.Error(t, err)
		require.Contains(t, err.Error(), "status 502")
	})

	t.Run("rejects invalid webhook config", func(t *testing.T) {
		_, err := NewWebhookCalculator(billing.ShippingWebhookConfig{
			URL:           "http://example.com/quote", // non-loopback HTTP forbidden
			SigningSecret: secret,
		})
		require.Error(t, err)

		_, err = NewWebhookCalculator(billing.ShippingWebhookConfig{
			URL:           "https://shipping.example.com/quote",
			SigningSecret: "not_a_whsec_secret",
		})
		require.Error(t, err)
	})

	t.Run("reuses a single shared transport across calculators", func(t *testing.T) {
		c1, err := NewWebhookCalculator(billing.ShippingWebhookConfig{
			URL:            "https://shipping-a.example.com/quote",
			SigningSecret:  secret,
			TimeoutSeconds: 3,
		})
		require.NoError(t, err)
		c2, err := NewWebhookCalculator(billing.ShippingWebhookConfig{
			URL:            "https://shipping-b.example.com/quote",
			SigningSecret:  secret,
			TimeoutSeconds: 9,
		})
		require.NoError(t, err)

		tr1, ok := c1.client.Transport.(*http.Transport)
		require.True(t, ok, "expected *http.Transport")
		tr2, ok := c2.client.Transport.(*http.Transport)
		require.True(t, ok, "expected *http.Transport")
		require.Same(t, tr1, tr2, "webhook calculators must share one *http.Transport")
		require.Equal(t, 3*time.Second, c1.client.Timeout)
		require.Equal(t, 9*time.Second, c2.client.Timeout)

		custom := &http.Client{Timeout: 4 * time.Second}
		c3, err := NewWebhookCalculator(billing.ShippingWebhookConfig{
			URL:           "https://shipping-c.example.com/quote",
			SigningSecret: secret,
		}, WithWebhookHTTPClient(custom))
		require.NoError(t, err)
		require.Same(t, custom, c3.client)
	})
}

type routerTestDriver struct {
	kind string
	calc billing.ShippingCalculator
}

func (d routerTestDriver) Descriptor() shippingproviders.Descriptor {
	return shippingproviders.Descriptor{Kind: d.kind, DisplayName: "Test"}
}

func (d routerTestDriver) New(context.Context, shippingproviders.BuildOptions) (billing.ShippingCalculator, error) {
	return d.calc, nil
}

func TestPrecomputeExternalShippingRouterWebhookFallback(t *testing.T) {
	secret := testSecret()
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	mid := uuid.New()

	var webhookHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		webhookHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(billing.ShippingQuoteResult{
			QuoteID: "wh_fallback_quote",
			Options: []billing.ShippingQuotedOption{
				{OptionID: "wh_std", Code: "standard", DisplayName: "Webhook Standard", Amount: "8.00"},
			},
		})
	}))
	defer srv.Close()

	baseIn := Input{
		MerchantID:  mid,
		Currency:    "USD",
		Destination: &billing.ShippingAddress{Line1: "1 Market St", City: "SF", State: "CA", PostalCode: "94105", Country: "US"},
		Subtotal:    50_000_000,
		Timezone:    "UTC",
		Now:         now,
		Lines: []LineInput{
			{Position: 0, ProductID: uuid.New(), ShippingProfile: "standard", Description: "Widget", Quantity: 1, Amount: 50_000_000},
		},
	}
	settingsWithWebhook := billing.ShippingSettings{
		Mode:            billing.ShippingModeExternal,
		FallbackOnError: billing.ShippingFallbackFailClosed,
		Webhook: &billing.ShippingWebhookConfig{
			URL:            srv.URL + "/quote",
			SigningSecret:  secret,
			TimeoutSeconds: 5,
		},
	}

	t.Run("no vault provider and no fallback routes cleanly to ShippingSettings.Webhook", func(t *testing.T) {
		webhookHits.Store(0)
		router := shippingproviders.NewRouter(shippingproviders.RouterOptions{
			Registry: shippingproviders.NewRegistry(),
			Config: func(context.Context, billing.MerchantID) (map[string]shippingproviders.ProviderDoc, error) {
				return nil, nil
			},
		})
		pre, err := PrecomputeExternalShipping(context.Background(), nil, settingsWithWebhook, router, baseIn)
		require.NoError(t, err)
		require.NotNil(t, pre)
		require.NotNil(t, pre.Calculation)
		require.Equal(t, strPtr("wh_fallback_quote"), pre.Calculation.QuoteID)
		require.Equal(t, int32(1), webhookHits.Load())
	})

	t.Run("active vault provider takes precedence over Fallback and Webhook", func(t *testing.T) {
		webhookHits.Store(0)
		vaultCalc := &stubExternalCalculator{fn: func(context.Context, billing.ShippingQuoteRequest) (billing.ShippingQuoteResult, error) {
			return billing.ShippingQuoteResult{
				QuoteID: "vault_quote",
				Options: []billing.ShippingQuotedOption{
					{OptionID: "v_std", Code: "standard", DisplayName: "Vault Standard", Amount: "4.50"},
				},
			}, nil
		}}
		fallbackCalc := &stubExternalCalculator{fn: func(context.Context, billing.ShippingQuoteRequest) (billing.ShippingQuoteResult, error) {
			return billing.ShippingQuoteResult{QuoteID: "embedded_quote"}, nil
		}}
		reg := shippingproviders.NewRegistry(routerTestDriver{kind: "ship_engine_test_drv", calc: vaultCalc})
		router := shippingproviders.NewRouter(shippingproviders.RouterOptions{
			Registry: reg,
			Fallback: fallbackCalc,
			Config: func(context.Context, billing.MerchantID) (map[string]shippingproviders.ProviderDoc, error) {
				return map[string]shippingproviders.ProviderDoc{
					"primary": {Key: "primary", Kind: "ship_engine_test_drv", Environment: "live", Active: true, Revision: 1},
				}, nil
			},
		})
		pre, err := PrecomputeExternalShipping(context.Background(), nil, settingsWithWebhook, router, baseIn)
		require.NoError(t, err)
		require.Equal(t, strPtr("vault_quote"), pre.Calculation.QuoteID)
		require.Equal(t, int32(0), fallbackCalc.calls.Load())
		require.Equal(t, int32(0), webhookHits.Load())
	})

	t.Run("embedded Fallback takes precedence over Webhook when no vault provider", func(t *testing.T) {
		webhookHits.Store(0)
		fallbackCalc := &stubExternalCalculator{fn: func(context.Context, billing.ShippingQuoteRequest) (billing.ShippingQuoteResult, error) {
			return billing.ShippingQuoteResult{
				QuoteID: "embedded_quote",
				Options: []billing.ShippingQuotedOption{
					{OptionID: "e_std", Code: "standard", DisplayName: "Embedded Standard", Amount: "6.00"},
				},
			}, nil
		}}
		router := shippingproviders.NewRouter(shippingproviders.RouterOptions{
			Registry: shippingproviders.NewRegistry(),
			Fallback: fallbackCalc,
			Config: func(context.Context, billing.MerchantID) (map[string]shippingproviders.ProviderDoc, error) {
				return nil, nil
			},
		})
		pre, err := PrecomputeExternalShipping(context.Background(), nil, settingsWithWebhook, router, baseIn)
		require.NoError(t, err)
		require.Equal(t, strPtr("embedded_quote"), pre.Calculation.QuoteID)
		require.Equal(t, int32(1), fallbackCalc.calls.Load())
		require.Equal(t, int32(0), webhookHits.Load())
	})

	t.Run("active vault provider failure does not silently fall through to Webhook", func(t *testing.T) {
		webhookHits.Store(0)
		failingVaultCalc := &stubExternalCalculator{fn: func(context.Context, billing.ShippingQuoteRequest) (billing.ShippingQuoteResult, error) {
			return billing.ShippingQuoteResult{}, errors.New("upstream 503")
		}}
		reg := shippingproviders.NewRegistry(routerTestDriver{kind: "ship_engine_fail_drv", calc: failingVaultCalc})
		router := shippingproviders.NewRouter(shippingproviders.RouterOptions{
			Registry: reg,
			Config: func(context.Context, billing.MerchantID) (map[string]shippingproviders.ProviderDoc, error) {
				return map[string]shippingproviders.ProviderDoc{
					"primary": {Key: "primary", Kind: "ship_engine_fail_drv", Environment: "live", Active: true, Revision: 1},
				}, nil
			},
		})
		_, err := PrecomputeExternalShipping(context.Background(), nil, settingsWithWebhook, router, baseIn)
		var appErr *apperr.Error
		require.ErrorAs(t, err, &appErr)
		require.Equal(t, billing.CodeShippingCalculationFailed, appErr.Code)
		require.Equal(t, int32(0), webhookHits.Load())
	})

	t.Run("no vault provider, no fallback, and no webhook respects fail_closed and manual fallback", func(t *testing.T) {
		router := shippingproviders.NewRouter(shippingproviders.RouterOptions{
			Registry: shippingproviders.NewRegistry(),
			Config: func(context.Context, billing.MerchantID) (map[string]shippingproviders.ProviderDoc, error) {
				return nil, nil
			},
		})
		_, err := PrecomputeExternalShipping(context.Background(), nil, billing.ShippingSettings{
			Mode:            billing.ShippingModeExternal,
			FallbackOnError: billing.ShippingFallbackFailClosed,
		}, router, baseIn)
		var appErr *apperr.Error
		require.ErrorAs(t, err, &appErr)
		require.Equal(t, billing.CodeShippingCalculationFailed, appErr.Code)

		pre, err := PrecomputeExternalShipping(context.Background(), nil, billing.ShippingSettings{
			Mode:            billing.ShippingModeExternal,
			FallbackOnError: billing.ShippingFallbackManual,
		}, router, baseIn)
		require.NoError(t, err)
		require.True(t, pre.FallbackToManual)
	})
}

func TestExternalQuoteTimeoutAllowsShipHTTPRetries(t *testing.T) {
	require.Equal(t, 15*time.Second, ExternalQuoteTimeout)

	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	in := Input{
		MerchantID:  uuid.New(),
		Currency:    "USD",
		Destination: &billing.ShippingAddress{Line1: "1 Market St", City: "SF", State: "CA", PostalCode: "94105", Country: "US"},
		Subtotal:    50_000_000,
		Timezone:    "UTC",
		Now:         now,
		Lines: []LineInput{
			{Position: 0, ProductID: uuid.New(), ShippingProfile: "standard", Description: "Widget", Quantity: 1, Amount: 50_000_000},
		},
	}
	settings := billing.ShippingSettings{
		Mode:            billing.ShippingModeExternal,
		FallbackOnError: billing.ShippingFallbackFailClosed,
	}

	var gotRemaining time.Duration
	calc := &stubExternalCalculator{fn: func(ctx context.Context, _ billing.ShippingQuoteRequest) (billing.ShippingQuoteResult, error) {
		dl, ok := ctx.Deadline()
		require.True(t, ok, "external shipping Quote must carry a deadline")
		gotRemaining = time.Until(dl)
		return billing.ShippingQuoteResult{
			QuoteID: "q_timeout_check",
			Options: []billing.ShippingQuotedOption{
				{OptionID: "opt_1", Code: "standard", DisplayName: "Standard", Amount: "5.00"},
			},
		}, nil
	}}

	pre, err := PrecomputeExternalShipping(context.Background(), nil, settings, calc, in)
	require.NoError(t, err)
	require.NotNil(t, pre)
	require.Greater(t, gotRemaining, 13*time.Second, "outer quote timeout must leave headroom for exthttp retries")
	require.LessOrEqual(t, gotRemaining, 16*time.Second)

	// A tighter caller deadline always wins.
	shortCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_, err = PrecomputeExternalShipping(shortCtx, nil, settings, calc, in)
	require.NoError(t, err)
	require.LessOrEqual(t, gotRemaining, 2500*time.Millisecond)
}
