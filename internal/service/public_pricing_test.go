package service

import (
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
)

func TestProjectPublicPricingProductRedactsInternalFields(t *testing.T) {
	plan := "999999"
	group := "core"
	months := 1
	hours := 720
	prodID := billing.ProductID(uuid.New())

	active := billing.Product{
		ID:           prodID,
		Key:          "pro",
		DisplayName:  "Pro Plan",
		Description:  "All features",
		Entitlements: []string{"pro", "api"},
		TierGroup:    &group,
		TierRank:     2,
		Archived:     false,
		Prices: []billing.Price{
			{
				ID:        billing.PriceID("pro:monthly:v1"),
				Key:       "monthly",
				ProductID: prodID,
				Kind:      catalog.PriceFixed,
				Currency:  catalog.Currency("USD"),
				FixedPriceTerms: &billing.FixedPriceTerms{
					UnitAmount:            catalog.Decimal("19.99"),
					BillingIntervalMonths: &months,
					AccessDurationHours:   &hours,
					SellVia:               []catalog.SellVia{catalog.SellViaCard},
				},
				SolanaPlan: &plan,
			},
			{
				ID:        billing.PriceID("pro:legacy:v1"),
				Key:       "legacy",
				ProductID: prodID,
				Kind:      catalog.PriceFixed,
				Archived:  true,
				Currency:  catalog.Currency("USD"),
				FixedPriceTerms: &billing.FixedPriceTerms{
					UnitAmount: catalog.Decimal("9.99"),
				},
			},
			{
				ID:        billing.PriceID("pro:stripe-internal:v1"),
				Key:       "stripe-internal",
				ProductID: prodID,
				Kind:      catalog.PriceFixed,
				Currency:  catalog.Currency("USD"),
				FixedPriceTerms: &billing.FixedPriceTerms{
					UnitAmount: catalog.Decimal("19.99"),
				},
				Provider: &billing.PriceProvider{
					PSP:   "stripe-main",
					PSPID: billing.PSPID(uuid.New()),
					Rail:  "stripe",
					IDs:   map[string]string{"price_id": "price_secret_internal"},
				},
			},
			{
				ID:        billing.PriceID("pro:ccbill-retired:v1"),
				Key:       "ccbill-retired",
				ProductID: prodID,
				Kind:      catalog.PriceFixed,
				Currency:  catalog.Currency("USD"),
				FixedPriceTerms: &billing.FixedPriceTerms{
					UnitAmount:           catalog.Decimal("14.99"),
					BillingIntervalHours: &hours,
				},
				Provider: &billing.PriceProvider{
					PSP:     "ccbill-legacy",
					PSPID:   billing.PSPID(uuid.New()),
					Rail:    "ccbill",
					Retired: true,
					IDs:     map[string]string{"flex_id": "flex_retired"},
				},
			},
			{
				ID:        billing.PriceID("pro:metered:v1"),
				Key:       "metered",
				ProductID: prodID,
				Kind:      catalog.PriceMetered,
				Currency:  catalog.Currency("USD"),
			},
		},
	}

	got, ok := ProjectPublicPricingProduct(active)
	require.True(t, ok)
	require.Equal(t, prodID, got.ID)
	require.Equal(t, "pro", got.Key)
	require.Equal(t, "Pro Plan", got.DisplayName)
	require.Len(t, got.Prices, 1)
	require.Equal(t, billing.PriceID("pro:monthly:v1"), got.Prices[0].ID)
	require.Equal(t, billing.PublicPriceRecurring, got.Prices[0].BillingType)
	require.Equal(t, catalog.Decimal("19.99"), got.Prices[0].Amount)

	raw, err := json.Marshal(got)
	require.NoError(t, err)
	body := string(raw)
	for _, leaked := range []string{"price_secret_internal", "stripe-main", "ccbill-retired", "flex_retired", "999999", "psp_id", "solana_plan", "sell_via", "legacy", "metered", "revision"} {
		require.NotContains(t, body, leaked)
	}

	// Archived product is excluded.
	archived := active
	archived.Archived = true
	_, ok = ProjectPublicPricingProduct(archived)
	require.False(t, ok)

	// Product with no active buyer-facing prices is excluded.
	noPrices := active
	noPrices.Prices = []billing.Price{active.Prices[1], active.Prices[3]}
	_, ok = ProjectPublicPricingProduct(noPrices)
	require.False(t, ok)
}
