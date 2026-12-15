package catalog

import (
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	catalogwire "github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/currency"
	"github.com/open-rails/openrails/internal/db/gen"
)

func TestPrepareCustomerPriceOverrideValidationAndCanonicalization(t *testing.T) {
	reg, err := currency.NewRegistry(nil)
	require.NoError(t, err)
	start := time.Date(2026, 12, 15, 12, 0, 0, 0, time.FixedZone("EST", -5*3600))
	end := start.Add(24 * time.Hour)
	reason := "  enterprise deal  "

	prep, err := prepareCustomerPriceOverride(reg, billing.CreateCustomerPriceOverrideParams{
		MeterKey: "tokens",
		Currency: "usd",
		DimensionFilter: map[string][]string{
			"model": {"gpt-4o", "gpt-4"},
		},
		Pricing: catalogwire.RatePrice{
			Model:   catalogwire.ModelPerUnit,
			PerUnit: &catalogwire.PerUnitPrice{UnitAmount: "0.01", DivideBy: 1},
		},
		EffectiveFrom:  start,
		EffectiveUntil: &end,
		Reason:         &reason,
	})
	require.NoError(t, err)
	require.NotNil(t, prep.currency)
	require.Equal(t, "USD", *prep.currency)
	require.Equal(t, []string{"gpt-4", "gpt-4o"}, prep.filter["model"])
	require.Equal(t, `{"model":["gpt-4","gpt-4o"]}`, string(prep.filterJSON))
	require.NotNil(t, prep.reason)
	require.Equal(t, "enterprise deal", *prep.reason)
	require.True(t, prep.effectiveFrom.Equal(start.UTC()))
	require.NotNil(t, prep.effectiveUntil)
	require.True(t, prep.effectiveUntil.Equal(end.UTC()))

	// Round-trip through customerPriceOverrideView.
	ovID, custID := uuid.New(), uuid.New()
	view, err := customerPriceOverrideView(reg, gen.BillingCustomerPriceOverride{
		ID:              ovID,
		CustomerID:      custID,
		MeterKey:        prep.meterKey,
		Currency:        prep.currency,
		DimensionFilter: prep.filterJSON,
		Pricing:         prep.pricingJSON,
		EffectiveFrom:   prep.effectiveFrom,
		EffectiveUntil:  prep.effectiveUntil,
		Reason:          prep.reason,
		CreatedAt:       start.UTC(),
		UpdatedAt:       start.UTC(),
	})
	require.NoError(t, err)
	require.Equal(t, billing.CustomerPriceOverrideID(ovID), view.ID)
	require.Equal(t, "cpo_"+ovID.String(), view.ID.String())
	require.Equal(t, catalogwire.Currency("USD"), view.Currency)
	require.Equal(t, catalogwire.Decimal("0.01"), view.Pricing.PerUnit.UnitAmount)
	require.Equal(t, []string{"gpt-4", "gpt-4o"}, view.DimensionFilter["model"])

	// Dynamic pricing allows empty currency and empty filter stores {}.
	dyn, err := prepareCustomerPriceOverride(reg, billing.CreateCustomerPriceOverrideParams{
		MeterKey:      "tokens",
		Pricing:       catalogwire.RatePrice{Model: catalogwire.ModelDynamic},
		EffectiveFrom: start,
	})
	require.NoError(t, err)
	require.Nil(t, dyn.currency)
	require.Equal(t, "{}", string(dyn.filterJSON))

	// Invalid cases.
	t.Run("missing currency on non-dynamic", func(t *testing.T) {
		_, err := prepareCustomerPriceOverride(reg, billing.CreateCustomerPriceOverrideParams{
			MeterKey:      "tokens",
			Pricing:       catalogwire.RatePrice{Model: catalogwire.ModelPerUnit, PerUnit: &catalogwire.PerUnitPrice{UnitAmount: "0.01"}},
			EffectiveFrom: start,
		})
		require.ErrorContains(t, err, "currency is required")
	})

	t.Run("zero effective_from", func(t *testing.T) {
		_, err := prepareCustomerPriceOverride(reg, billing.CreateCustomerPriceOverrideParams{
			MeterKey: "tokens",
			Currency: "USD",
			Pricing:  catalogwire.RatePrice{Model: catalogwire.ModelPerUnit, PerUnit: &catalogwire.PerUnitPrice{UnitAmount: "0.01"}},
		})
		require.ErrorContains(t, err, "effective_from is required")
	})

	t.Run("effective_until not after effective_from", func(t *testing.T) {
		same := start
		_, err := prepareCustomerPriceOverride(reg, billing.CreateCustomerPriceOverrideParams{
			MeterKey:       "tokens",
			Currency:       "USD",
			Pricing:        catalogwire.RatePrice{Model: catalogwire.ModelPerUnit, PerUnit: &catalogwire.PerUnitPrice{UnitAmount: "0.01"}},
			EffectiveFrom:  start,
			EffectiveUntil: &same,
		})
		require.ErrorContains(t, err, "effective_until must be strictly after effective_from")
	})

	t.Run("blank or oversized reason", func(t *testing.T) {
		blank := "   "
		_, err := prepareCustomerPriceOverride(reg, billing.CreateCustomerPriceOverrideParams{
			MeterKey:      "tokens",
			Currency:      "USD",
			Pricing:       catalogwire.RatePrice{Model: catalogwire.ModelPerUnit, PerUnit: &catalogwire.PerUnitPrice{UnitAmount: "0.01"}},
			EffectiveFrom: start,
			Reason:        &blank,
		})
		require.ErrorContains(t, err, "reason cannot be blank")

		tooLong := strings.Repeat("a", 1025)
		_, err = prepareCustomerPriceOverride(reg, billing.CreateCustomerPriceOverrideParams{
			MeterKey:      "tokens",
			Currency:      "USD",
			Pricing:       catalogwire.RatePrice{Model: catalogwire.ModelPerUnit, PerUnit: &catalogwire.PerUnitPrice{UnitAmount: "0.01"}},
			EffectiveFrom: start,
			Reason:        &tooLong,
		})
		require.ErrorContains(t, err, "at most 1024 bytes")
	})
}
