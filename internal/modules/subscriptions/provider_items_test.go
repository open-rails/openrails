package subscriptions

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
)

func TestPlanProviderItemSync(t *testing.T) {
	subID := uuid.New()
	p1Prod, p1Price := uuid.New(), uuid.New()
	p2Prod, p2Price := uuid.New(), uuid.New()
	p3Prod, p3Price := uuid.New(), uuid.New()

	baseSub := &models.Subscription{
		ID:        subID,
		ProductID: p1Prod,
		PriceID:   p1Price,
	}
	primaryRow := gen.BillingSubscriptionItem{
		ID:         uuid.New(),
		IsPrimary:  true,
		ProductID:  p1Prod,
		PriceID:    &p1Price,
		RailItemID: strPtr("si_1"),
	}

	t.Run("drops removed addon and adds new addon", func(t *testing.T) {
		addon2 := gen.BillingSubscriptionItem{
			ID:         uuid.New(),
			ProductID:  p2Prod,
			PriceID:    &p2Price,
			RailItemID: strPtr("si_2"),
		}
		plan, err := planProviderItemSync(baseSub, primaryRow, []gen.BillingSubscriptionItem{addon2}, []ProviderSubscriptionItem{
			{RailItemID: "si_1", Price: &models.Price{ID: p1Price}, Product: &models.Product{ID: p1Prod}},
			{RailItemID: "si_3", Price: &models.Price{ID: p3Price}, Product: &models.Product{ID: p3Prod}},
		}, true)
		require.NoError(t, err)
		require.True(t, plan.CanMirrorPrimary)
		require.False(t, plan.AdoptPrimaryPrice)
		require.Len(t, plan.Removals, 1)
		require.Equal(t, addon2.ID, plan.Removals[0].Existing.ID)
		require.Equal(t, "removed at stripe", plan.Removals[0].Reason)
		require.True(t, plan.Removals[0].EndAccess)
		require.Empty(t, plan.AddonUpdates)
		require.Len(t, plan.AddonCreates, 1)
		require.Equal(t, "si_3", plan.AddonCreates[0].Incoming.RailItemID)
	})

	t.Run("addon promoted to primary when primary price move allowed preserves access", func(t *testing.T) {
		addon2 := gen.BillingSubscriptionItem{
			ID:         uuid.New(),
			ProductID:  p2Prod,
			PriceID:    &p2Price,
			RailItemID: strPtr("si_2"),
		}
		plan, err := planProviderItemSync(baseSub, primaryRow, []gen.BillingSubscriptionItem{addon2}, []ProviderSubscriptionItem{
			{RailItemID: "si_2", Price: &models.Price{ID: p2Price}, Product: &models.Product{ID: p2Prod}},
		}, true)
		require.NoError(t, err)
		require.True(t, plan.AdoptPrimaryPrice)
		require.True(t, plan.PromotedAddon)
		require.Len(t, plan.Removals, 1)
		require.True(t, plan.Removals[0].Promoted)
		require.Equal(t, "promoted to primary at stripe", plan.Removals[0].Reason)
		require.False(t, plan.Removals[0].EndAccess)
	})

	t.Run("unpaid primary price move with item0 matching existing addon keeps addon intact", func(t *testing.T) {
		addon2 := gen.BillingSubscriptionItem{
			ID:         uuid.New(),
			ProductID:  p2Prod,
			PriceID:    &p2Price,
			RailItemID: strPtr("si_2"),
		}
		plan, err := planProviderItemSync(baseSub, primaryRow, []gen.BillingSubscriptionItem{addon2}, []ProviderSubscriptionItem{
			{RailItemID: "si_2", Price: &models.Price{ID: p2Price}, Product: &models.Product{ID: p2Prod}},
		}, false)
		require.NoError(t, err)
		require.False(t, plan.CanMirrorPrimary)
		require.True(t, plan.Item0MatchesAddon)
		require.Empty(t, plan.Removals)
		require.Empty(t, plan.AddonUpdates)
		require.Empty(t, plan.AddonCreates)
	})

	t.Run("slot swap between two addons triggers collision remove-and-recreate", func(t *testing.T) {
		addon2 := gen.BillingSubscriptionItem{
			ID:         uuid.New(),
			ProductID:  p2Prod,
			PriceID:    &p2Price,
			RailItemID: strPtr("si_2"),
		}
		addon3 := gen.BillingSubscriptionItem{
			ID:         uuid.New(),
			ProductID:  p3Prod,
			PriceID:    &p3Price,
			RailItemID: strPtr("si_3"),
		}
		plan, err := planProviderItemSync(baseSub, primaryRow, []gen.BillingSubscriptionItem{addon2, addon3}, []ProviderSubscriptionItem{
			{RailItemID: "si_1", Price: &models.Price{ID: p1Price}, Product: &models.Product{ID: p1Prod}},
			{RailItemID: "si_2", Price: &models.Price{ID: p3Price}, Product: &models.Product{ID: p3Prod}},
			{RailItemID: "si_3", Price: &models.Price{ID: p2Price}, Product: &models.Product{ID: p2Prod}},
		}, true)
		require.NoError(t, err)
		require.Len(t, plan.Removals, 2)
		for _, r := range plan.Removals {
			require.Equal(t, "reassigned at stripe", r.Reason)
			require.False(t, r.EndAccess)
		}
		require.Empty(t, plan.AddonUpdates)
		require.Len(t, plan.AddonCreates, 2)
	})
}
