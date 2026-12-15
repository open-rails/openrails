package subscriptions

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/internal/db/models"
)

func TestEngineRenewalDueSkipsConsolidated(t *testing.T) {
	now := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
	periodEnd := now.Add(-time.Minute)

	standalone := &models.Subscription{
		CollectionPolicy:     models.CollectionPolicyEngine,
		ConsolidateWithUsage: false,
		Status:               models.StatusActive,
		CurrentPeriodEndsAt:  &periodEnd,
	}
	require.True(t, EngineRenewalDue(standalone, now))

	consolidated := &models.Subscription{
		CollectionPolicy:     models.CollectionPolicyEngine,
		ConsolidateWithUsage: true,
		Status:               models.StatusActive,
		CurrentPeriodEndsAt:  &periodEnd,
	}
	require.False(t, EngineRenewalDue(consolidated, now), "consolidated engine subscriptions must be excluded from standalone renewal collection")
}
