package reconcile

import (
	"errors"
	"testing"

	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/modules/collection"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/stretchr/testify/require"
)

func TestDecisionAccessEndedReason(t *testing.T) {
	ptrReason := func(r models.EndReason) *models.EndReason { return &r }
	tests := []struct {
		name string
		sub  *models.Subscription
		d    Decision
		want subscriptions.SubscriptionEndReason
	}{
		{
			name: "paused provider schedule defaults to access_ended",
			sub:  &models.Subscription{EndReason: ptrReason(models.EndReasonProviderEnded)},
			d:    Decision{Certainty: collection.CertaintyProviderPaused},
			want: subscriptions.SubscriptionEndReasonAccessEnded,
		},
		{
			name: "merchant end reason never emits admin from reconcile decision",
			sub:  &models.Subscription{EndReason: ptrReason(models.EndReasonMerchant)},
			d:    Decision{},
			want: subscriptions.SubscriptionEndReasonAccessEnded,
		},
		{
			name: "resume cutoff maps to expired",
			sub:  &models.Subscription{EndReason: ptrReason(models.EndReasonUnpaidCutoff)},
			d:    Decision{Certainty: collection.CertaintyResumeCutoff},
			want: subscriptions.SubscriptionEndReasonExpired,
		},
		{
			name: "dunning exhausted maps to expired",
			sub:  &models.Subscription{EndReason: ptrReason(models.EndReasonDunningExhausted)},
			d:    Decision{},
			want: subscriptions.SubscriptionEndReasonExpired,
		},
		{
			name: "non-retryable decline maps to non_recoverable",
			sub:  &models.Subscription{},
			d:    Decision{Certainty: collection.CertaintyNonRetryableDecline},
			want: subscriptions.SubscriptionEndReasonNonRecoverable,
		},
		{
			name: "chargeback keeps chargeback",
			sub:  &models.Subscription{EndReason: ptrReason(models.EndReasonChargeback)},
			d:    Decision{},
			want: subscriptions.SubscriptionEndReasonChargeback,
		},
		{
			name: "refund keeps refund",
			sub:  &models.Subscription{EndReason: ptrReason(models.EndReasonRefund)},
			d:    Decision{},
			want: subscriptions.SubscriptionEndReasonRefund,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, decisionAccessEndedReason(tc.sub, tc.d))
		})
	}
}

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
