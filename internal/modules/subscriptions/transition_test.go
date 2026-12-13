package subscriptions

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/lifecycle"
)

func TestTransitionCancelAtPeriodEndPreservesEarlierCanceledAt(t *testing.T) {
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	providerCancelAt := time.Date(2026, 11, 20, 8, 30, 0, 0, time.UTC)
	paidThrough := time.Date(2026, 12, 25, 0, 0, 0, 0, time.UTC)

	t.Run("Cancel at period end preserves event At instead of sync-time now", func(t *testing.T) {
		sub := &models.Subscription{
			Rail:                models.RailCCBill,
			CollectionPolicy:    models.CollectionPolicyProvider,
			Status:              models.StatusActive,
			CurrentPeriodEndsAt: &paidThrough,
		}
		_, err := Transition(sub, lifecycle.Cancel{
			Reason:    lifecycle.EndUser,
			Immediate: false,
			At:        providerCancelAt,
		}, now)
		require.NoError(t, err)
		require.True(t, sub.CancelAtPeriodEnd)
		require.NotNil(t, sub.CanceledAt)
		require.True(t, sub.CanceledAt.Equal(providerCancelAt), "got %s want %s", sub.CanceledAt, providerCancelAt)
		require.Nil(t, sub.EndedAt)
	})

	t.Run("Cancel at period end preserves earlier existing CanceledAt", func(t *testing.T) {
		earlier := time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC)
		sub := &models.Subscription{
			Rail:                models.RailStripe,
			CollectionPolicy:    models.CollectionPolicyProvider,
			Status:              models.StatusActive,
			CurrentPeriodEndsAt: &paidThrough,
			CanceledAt:          &earlier,
		}
		_, err := Transition(sub, lifecycle.Cancel{
			Reason:    lifecycle.EndUser,
			Immediate: false,
			At:        providerCancelAt,
		}, now)
		require.NoError(t, err)
		require.True(t, sub.CancelAtPeriodEnd)
		require.NotNil(t, sub.CanceledAt)
		require.True(t, sub.CanceledAt.Equal(earlier), "got %s want %s", sub.CanceledAt, earlier)
	})

	t.Run("ProviderCanceled ending preserves earlier event At for CanceledAt", func(t *testing.T) {
		sub := &models.Subscription{
			Rail:                models.RailCCBill,
			CollectionPolicy:    models.CollectionPolicyProvider,
			Status:              models.StatusActive,
			CurrentPeriodEndsAt: &paidThrough,
		}
		_, err := Transition(sub, lifecycle.ProviderCanceled{
			At:          providerCancelAt,
			PaidThrough: paidThrough,
			Lapse:       true,
			Reason:      lifecycle.EndUser,
		}, now)
		require.NoError(t, err)
		require.Equal(t, models.StatusEnded, sub.Status)
		require.NotNil(t, sub.CanceledAt)
		require.True(t, sub.CanceledAt.Equal(providerCancelAt), "got %s want %s", sub.CanceledAt, providerCancelAt)
		require.NotNil(t, sub.EndedAt)
		require.True(t, sub.EndedAt.Equal(paidThrough))
	})
}
