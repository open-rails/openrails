package nmi

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	nmiint "github.com/open-rails/openrails/internal/integrations/nmi"
	"github.com/open-rails/openrails/internal/reconcile"
)

func TestRemoteSubscriptionDelayedStartDateNotFutureCreatedAt(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

	t.Run("delayed start future start_date leaves CreatedAt zero and StartedAt nil", func(t *testing.T) {
		rs, err := RemoteSubscription(nmiint.V5Subscription{
			ID:               "sub_delayed_1",
			CustomerVaultID:  "vault_1",
			DelayedCondition: "active",
			StartDate:        "2027-01-05",
			NextBillingDate:  "2027-01-05",
			Amount:           "23.00",
			Plan: &nmiint.V5Plan{
				ID:           "plan_monthly",
				DayFrequency: "30",
			},
		}, now)
		require.NoError(t, err)
		require.Equal(t, reconcile.SubscriptionStatusActive, rs.Status)
		require.True(t, rs.CreatedAt.IsZero(), "future NMI start_date must not populate CreatedAt")
		require.Nil(t, rs.StartedAt, "NMI Recurring v5 has no subscription signup StartedAt")
		require.NotNil(t, rs.NextBillingAt)
		wantNext := time.Date(2027, 1, 5, 0, 0, 0, 0, time.UTC)
		require.True(t, rs.NextBillingAt.Equal(wantNext))
	})

	t.Run("historical past start_date populates CreatedAt for provenance", func(t *testing.T) {
		rs, err := RemoteSubscription(nmiint.V5Subscription{
			ID:               "sub_hist_1",
			CustomerVaultID:  "vault_2",
			DelayedCondition: "active",
			StartDate:        "2025-06-01",
			NextBillingDate:  "2027-01-01",
			Amount:           "23.00",
		}, now)
		require.NoError(t, err)
		require.Equal(t, reconcile.SubscriptionStatusActive, rs.Status)
		wantStart := time.Date(2025, 6, 1, 0, 0, 0, 0, time.UTC)
		require.True(t, rs.CreatedAt.Equal(wantStart))
		require.Nil(t, rs.StartedAt)
	})
}
