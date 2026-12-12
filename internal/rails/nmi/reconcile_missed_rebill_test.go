package nmi

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/reconcile"
)

func TestNMIMissReasonNeverDeclaresPausedScheduleSkipped(t *testing.T) {
	t.Parallel()

	due := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	start := due.Add(-30 * 24 * time.Hour)
	futureNext := due.Add(30 * 24 * time.Hour)

	sub := &models.Subscription{
		Rail:                  models.RailNMI,
		RailSubscriptionID:    "sched_paused",
		CollectionPolicy:      models.CollectionPolicyNMISchedule,
		CurrentPeriodStartsAt: &start,
		CurrentPeriodEndsAt:   &due,
	}
	snap := &reconcile.RemoteSnapshot{
		Provider: reconcile.ProviderNMI,
		Subscriptions: []reconcile.RemoteSubscription{{
			RailSubscriptionID: "sched_paused",
			Status:             reconcile.SubscriptionStatusUnknown,
			Paused:             true,
			NextBillingAt:      &futureNext,
		}},
	}
	require.Equal(t, missProviderStalled, nmiMissReason(sub, snap, nil), "paused schedule with rolling next_billing_at must never trigger missProviderSkipped")
}
