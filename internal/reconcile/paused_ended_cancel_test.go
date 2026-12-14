package reconcile

import (
	"errors"
	"testing"

	"github.com/open-rails/openrails/internal/db/models"
	"github.com/stretchr/testify/require"
)

func TestReadSchedulePaused(t *testing.T) {
	sub := &models.Subscription{Rail: models.RailNMI, RailSubscriptionID: "sched-1"}
	require.True(t, readSchedulePaused(sub, &PSPRead{
		Terms: &RemoteSubscription{RailSubscriptionID: "sched-1", Status: SubscriptionStatusActive, Paused: true},
	}))
	require.False(t, readSchedulePaused(sub, &PSPRead{
		Terms: &RemoteSubscription{RailSubscriptionID: "sched-1", Status: SubscriptionStatusActive, Paused: false},
	}))
	require.True(t, readSchedulePaused(sub, &PSPRead{
		Snapshot: &RemoteSnapshot{
			Provider: ProviderNMI,
			Subscriptions: []RemoteSubscription{
				{RailSubscriptionID: "sched-1", Status: SubscriptionStatusActive, Paused: true},
			},
		},
	}))
	require.False(t, readSchedulePaused(sub, &PSPRead{
		Snapshot: &RemoteSnapshot{
			Provider: ProviderNMI,
			Subscriptions: []RemoteSubscription{
				{RailSubscriptionID: "sched-1", Status: SubscriptionStatusActive, Paused: false},
			},
		},
	}))
	require.False(t, readSchedulePaused(sub, &PSPRead{
		Unheld: true,
		Terms:  &RemoteSubscription{RailSubscriptionID: "sched-1", Paused: true},
	}))
	require.False(t, readSchedulePaused(sub, &PSPRead{
		Err:   errors.New("boom"),
		Terms: &RemoteSubscription{RailSubscriptionID: "sched-1", Paused: true},
	}))
}
