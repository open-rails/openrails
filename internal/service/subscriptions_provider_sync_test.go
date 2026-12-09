package service

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
)

func TestDeriveProviderScheduleSync(t *testing.T) {
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	tBefore := now.Add(-2 * time.Hour)
	tEarlier := now.Add(-48 * time.Hour)
	tPastEnd := now.Add(-6 * time.Hour)
	tFuture := now.Add(14 * 24 * time.Hour)

	strPtr := func(s string) *string { return &s }
	timePtr := func(ts time.Time) *time.Time { return &ts }

	t.Run("engine-only subscription without mirror omits provider_schedule", func(t *testing.T) {
		got := deriveProviderScheduleSync(gen.ListSubscriptionProviderSyncStateRow{
			SubscriptionID:     uuid.New(),
			CollectionPolicy:   string(billing.CollectionPolicyEngine),
			SubscriptionStatus: string(billing.SubscriptionActive),
		}, now)
		require.Nil(t, got)
	})

	t.Run("verified subscription with fresh probe observation", func(t *testing.T) {
		got := deriveProviderScheduleSync(gen.ListSubscriptionProviderSyncStateRow{
			SubscriptionID:            uuid.New(),
			CollectionPolicy:          string(billing.CollectionPolicyProvider),
			SubscriptionStatus:        string(billing.SubscriptionActive),
			ProviderReadAt:            timePtr(tBefore),
			CurrentPeriodEndsAt:       timePtr(tFuture),
			ScheduleStatus:            strPtr("active"),
			ScheduleObservedAt:        timePtr(tBefore),
			ScheduleObservationSource: strPtr("probe"),
			ScheduleNextBillingAt:     timePtr(tFuture),
		}, now)
		require.NotNil(t, got)
		require.Equal(t, billing.ProviderScheduleSyncVerified, got.SyncStatus)
		require.Equal(t, "active", got.Status)
		require.NotNil(t, got.ObservedAt)
		require.True(t, got.ObservedAt.Equal(tBefore))
		require.NotNil(t, got.NextBillingAt)
		require.True(t, got.NextBillingAt.Equal(tFuture))
	})

	t.Run("verified subscription keeps latest observation timestamp", func(t *testing.T) {
		got := deriveProviderScheduleSync(gen.ListSubscriptionProviderSyncStateRow{
			SubscriptionID:            uuid.New(),
			CollectionPolicy:          string(billing.CollectionPolicyNMISchedule),
			SubscriptionStatus:        string(billing.SubscriptionActive),
			ProviderReadAt:            timePtr(tEarlier),
			CurrentPeriodEndsAt:       timePtr(tFuture),
			ScheduleStatus:            strPtr("active"),
			ScheduleObservedAt:        timePtr(tBefore),
			ScheduleObservationSource: strPtr("roster"),
		}, now)
		require.NotNil(t, got)
		require.Equal(t, billing.ProviderScheduleSyncVerified, got.SyncStatus)
		require.NotNil(t, got.ObservedAt)
		require.True(t, got.ObservedAt.Equal(tBefore))
	})

	t.Run("roster-only observation without individual provider read is unverified", func(t *testing.T) {
		got := deriveProviderScheduleSync(gen.ListSubscriptionProviderSyncStateRow{
			SubscriptionID:            uuid.New(),
			CollectionPolicy:          string(billing.CollectionPolicyProvider),
			SubscriptionStatus:        string(billing.SubscriptionActive),
			ProviderReadAt:            nil,
			CurrentPeriodEndsAt:       timePtr(tFuture),
			ScheduleStatus:            strPtr("active"),
			ScheduleObservedAt:        timePtr(tBefore),
			ScheduleObservationSource: strPtr("roster"),
			ScheduleNextBillingAt:     timePtr(tFuture),
		}, now)
		require.NotNil(t, got)
		require.Equal(t, billing.ProviderScheduleSyncUnverified, got.SyncStatus)
		require.Equal(t, "active", got.Status)
		require.NotNil(t, got.ObservedAt)
		require.True(t, got.ObservedAt.Equal(tBefore))
	})

	t.Run("queued unverified psp_reads row marks subscription unverified", func(t *testing.T) {
		got := deriveProviderScheduleSync(gen.ListSubscriptionProviderSyncStateRow{
			SubscriptionID:            uuid.New(),
			CollectionPolicy:          string(billing.CollectionPolicyProvider),
			SubscriptionStatus:        string(billing.SubscriptionActive),
			ProviderReadAt:            timePtr(tBefore),
			CurrentPeriodEndsAt:       timePtr(tFuture),
			ScheduleStatus:            strPtr("active"),
			ScheduleObservedAt:        timePtr(tBefore),
			ScheduleObservationSource: strPtr("probe"),
			ReadReasons:               []string{"unverified"},
		}, now)
		require.NotNil(t, got)
		require.Equal(t, billing.ProviderScheduleSyncUnverified, got.SyncStatus)
	})

	t.Run("stale PSP episode marks subscription unconfirmed", func(t *testing.T) {
		got := deriveProviderScheduleSync(gen.ListSubscriptionProviderSyncStateRow{
			SubscriptionID:            uuid.New(),
			CollectionPolicy:          string(billing.CollectionPolicyProvider),
			SubscriptionStatus:        string(billing.SubscriptionActive),
			ProviderReadAt:            timePtr(tBefore),
			CurrentPeriodEndsAt:       timePtr(tFuture),
			ScheduleStatus:            strPtr("active"),
			ScheduleObservedAt:        timePtr(tBefore),
			ScheduleObservationSource: strPtr("probe"),
			PspStale:                  true,
		}, now)
		require.NotNil(t, got)
		require.Equal(t, billing.ProviderScheduleSyncUnconfirmed, got.SyncStatus)
		require.Equal(t, "active", got.Status)
	})

	t.Run("non-unverified pending psp_reads row marks subscription unconfirmed", func(t *testing.T) {
		got := deriveProviderScheduleSync(gen.ListSubscriptionProviderSyncStateRow{
			SubscriptionID:            uuid.New(),
			CollectionPolicy:          string(billing.CollectionPolicyProvider),
			SubscriptionStatus:        string(billing.SubscriptionActive),
			ProviderReadAt:            timePtr(tBefore),
			CurrentPeriodEndsAt:       timePtr(tFuture),
			ScheduleStatus:            strPtr("active"),
			ScheduleObservedAt:        timePtr(tBefore),
			ScheduleObservationSource: strPtr("probe"),
			ReadReasons:               []string{"unverified", "requested"},
		}, now)
		require.NotNil(t, got)
		require.Equal(t, billing.ProviderScheduleSyncUnconfirmed, got.SyncStatus)
	})

	t.Run("never observed at provider marks subscription unconfirmed", func(t *testing.T) {
		got := deriveProviderScheduleSync(gen.ListSubscriptionProviderSyncStateRow{
			SubscriptionID:      uuid.New(),
			CollectionPolicy:    string(billing.CollectionPolicyProvider),
			SubscriptionStatus:  string(billing.SubscriptionActive),
			CurrentPeriodEndsAt: timePtr(tFuture),
		}, now)
		require.NotNil(t, got)
		require.Equal(t, billing.ProviderScheduleSyncUnconfirmed, got.SyncStatus)
		require.Empty(t, got.Status)
		require.Nil(t, got.ObservedAt)
		require.Nil(t, got.NextBillingAt)
	})

	t.Run("live subscription past renewal boundary without fresh observation is unconfirmed", func(t *testing.T) {
		got := deriveProviderScheduleSync(gen.ListSubscriptionProviderSyncStateRow{
			SubscriptionID:            uuid.New(),
			CollectionPolicy:          string(billing.CollectionPolicyProvider),
			SubscriptionStatus:        string(billing.SubscriptionActive),
			ProviderReadAt:            timePtr(tEarlier),
			CurrentPeriodEndsAt:       timePtr(tPastEnd),
			ScheduleStatus:            strPtr("active"),
			ScheduleObservedAt:        timePtr(tEarlier),
			ScheduleObservationSource: strPtr("probe"),
		}, now)
		require.NotNil(t, got)
		require.Equal(t, billing.ProviderScheduleSyncUnconfirmed, got.SyncStatus)
	})

	t.Run("live subscription observed after past period end stays verified", func(t *testing.T) {
		got := deriveProviderScheduleSync(gen.ListSubscriptionProviderSyncStateRow{
			SubscriptionID:            uuid.New(),
			CollectionPolicy:          string(billing.CollectionPolicyProvider),
			SubscriptionStatus:        string(billing.SubscriptionPastDue),
			ProviderReadAt:            timePtr(tBefore),
			CurrentPeriodEndsAt:       timePtr(tPastEnd),
			ScheduleStatus:            strPtr("past_due"),
			ScheduleObservedAt:        timePtr(tBefore),
			ScheduleObservationSource: strPtr("probe"),
		}, now)
		require.NotNil(t, got)
		require.Equal(t, billing.ProviderScheduleSyncVerified, got.SyncStatus)
		require.Equal(t, "past_due", got.Status)
	})

	t.Run("ended subscription with past period end stays verified when observed", func(t *testing.T) {
		got := deriveProviderScheduleSync(gen.ListSubscriptionProviderSyncStateRow{
			SubscriptionID:            uuid.New(),
			CollectionPolicy:          string(billing.CollectionPolicyProvider),
			SubscriptionStatus:        string(billing.SubscriptionEnded),
			ProviderReadAt:            timePtr(tEarlier),
			CurrentPeriodEndsAt:       timePtr(tPastEnd),
			ScheduleStatus:            strPtr("canceled"),
			ScheduleObservedAt:        timePtr(tEarlier),
			ScheduleObservationSource: strPtr("action"),
		}, now)
		require.NotNil(t, got)
		require.Equal(t, billing.ProviderScheduleSyncVerified, got.SyncStatus)
		require.Equal(t, "canceled", got.Status)
	})
}
