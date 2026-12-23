package manage

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	catalogwire "github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/currency"
)

func TestMeteredPriceEffectiveWindowTermsAndID(t *testing.T) {
	reg, err := currency.NewRegistry(nil)
	require.NoError(t, err)
	productID := uuid.New()
	t1 := time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)
	t2 := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)

	metered := &catalogwire.MeteredPrice{
		Meter: "tokens",
		MeteredTerms: catalogwire.MeteredTerms{
			Pricing: catalogwire.RatePrice{
				Model:   catalogwire.ModelPerUnit,
				PerUnit: &catalogwire.PerUnitPrice{UnitAmount: "0.01", DivideBy: 1},
			},
		},
	}

	reqUnbounded := billing.CreatePriceParams{
		ProductID: billing.ProductID(productID),
		Key:       "tokens",
		Kind:      catalogwire.PriceMetered,
		Currency:  "USD",
		Metered:   metered,
	}
	reqT1 := reqUnbounded
	reqT1.EffectiveFrom = &t1
	reqT2 := reqUnbounded
	reqT2.EffectiveFrom = &t2

	termsUnbounded, err := storedTerms(reg, reqUnbounded)
	require.NoError(t, err)
	termsT1, err := storedTerms(reg, reqT1)
	require.NoError(t, err)
	termsT2, err := storedTerms(reg, reqT2)
	require.NoError(t, err)

	idUnbounded := termsUnbounded.id(productID, "tokens")
	idT1 := termsT1.id(productID, "tokens")
	idT2 := termsT2.id(productID, "tokens")

	require.NotEqual(t, idUnbounded, idT1)
	require.NotEqual(t, idT1, idT2)
	require.NotEqual(t, idUnbounded, idT2)

	// Fixed prices refuse effective_from / effective_until.
	fixedReq := billing.CreatePriceParams{
		ProductID:       billing.ProductID(productID),
		Key:             "monthly",
		Kind:            catalogwire.PriceFixed,
		Currency:        "USD",
		FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: "9.99"},
		EffectiveFrom:   &t1,
	}
	require.ErrorContains(t, validateCatalogPriceTerms(reg, &fixedReq), "only for metered prices")

	// Metered prices refuse effective_until <= effective_from.
	badWindow := reqT1
	badWindow.EffectiveUntil = &t1
	require.ErrorContains(t, validateCatalogPriceTerms(reg, &badWindow), "strictly after effective_from")

	// pricePatch parses EffectiveUntil (set vs explicit null).
	patched, err := pricePatch(billing.UpdatePriceParams{
		EffectiveUntil: catalogwire.Field[time.Time]{Set: true, Value: t2},
	})
	require.NoError(t, err)
	require.True(t, patched.SetEffectiveUntil)
	require.NotNil(t, patched.EffectiveUntil)
	require.True(t, patched.EffectiveUntil.Equal(t2))

	cleared, err := pricePatch(billing.UpdatePriceParams{
		EffectiveUntil: catalogwire.Field[time.Time]{Set: true, Null: true},
	})
	require.NoError(t, err)
	require.True(t, cleared.SetEffectiveUntil)
	require.Nil(t, cleared.EffectiveUntil)
}

func TestMeteredEditPreservesProtectedVersionsAndGaps(t *testing.T) {
	safe := time.Date(2027, 2, 1, 0, 0, 0, 0, time.UTC)
	before := []meteredWindow{{id: uuid.New()}}
	require.NoError(t, validateMeteredEdit(before, withdrawMeteredWindows(before, safe), safe, false))

	inside := safe.Add(-time.Microsecond)
	require.ErrorContains(t, validateMeteredEdit(before, withdrawMeteredWindows(before, inside), safe, false), "earliest safe effective time")
	require.ErrorContains(t, validateMeteredEdit(nil, before, safe, false), "earliest safe effective time")
	require.NoError(t, validateMeteredEdit(nil, before, safe, true))

	gap := []meteredWindow{{id: before[0].id, Until: &inside}}
	require.ErrorContains(t, validateMeteredEdit(gap, before, safe, false), "earliest safe effective time")
	replacement := []meteredWindow{{id: uuid.New()}}
	require.ErrorContains(t, validateMeteredEdit(before, replacement, safe, false), "earliest safe effective time")
}
