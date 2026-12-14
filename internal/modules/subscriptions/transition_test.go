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

func TestTransitionUnpaidDueRewindClearsStalePeriodStart(t *testing.T) {
	now := time.Date(2026, 12, 13, 18, 0, 0, 0, time.UTC)
	started := time.Date(2026, 11, 13, 14, 26, 51, 0, time.UTC)
	hydratedStart := time.Date(2026, 12, 13, 0, 0, 0, 0, time.UTC)
	prematureEnd := time.Date(2027, 1, 12, 0, 0, 0, 0, time.UTC)
	unpaidDue := time.Date(2026, 12, 13, 0, 0, 0, 0, time.UTC)

	sub := &models.Subscription{
		Rail:                  models.RailNMI,
		CollectionPolicy:      models.CollectionPolicyNMISchedule,
		Status:                models.StatusActive,
		StartedAt:             &started,
		CurrentPeriodStartsAt: &hydratedStart,
		CurrentPeriodEndsAt:   &prematureEnd,
	}

	_, err := Transition(sub, lifecycle.RenewalDeclined{
		PeriodStart: unpaidDue,
		Bucket:      lifecycle.Retry,
		At:          now,
		UnpaidDue:   true,
	}, now)
	require.NoError(t, err)
	require.Equal(t, models.StatusPastDue, sub.Status)
	require.NotNil(t, sub.CurrentPeriodEndsAt)
	require.True(t, sub.CurrentPeriodEndsAt.Equal(unpaidDue), "got %s want %s", sub.CurrentPeriodEndsAt, unpaidDue)
	require.Nil(t, sub.CurrentPeriodStartsAt, "period start equal to rewound period end must be cleared to satisfy subscriptions_valid_period_check")
}
