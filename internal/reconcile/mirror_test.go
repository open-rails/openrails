package reconcile

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestBuildProviderScheduleParamsNMIFutureStartDate(t *testing.T) {
	mid, pspID := uuid.New(), uuid.New()
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	futureStart := time.Date(2027, 1, 5, 0, 0, 0, 0, time.UTC)
	pastStart := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)

	t.Run("future NMI start_date from raw or StartedAt is not stored as started_at", func(t *testing.T) {
		raw := json.RawMessage(`{"source":"nmi_recurring_v5","subscription":{"id":"nmi_delayed","start_date":"2027-01-05","next_billing_date":"2027-01-05"}}`)
		params, obsStartedAt, ok := buildProviderScheduleMirror(mid, pspID, ProviderNMI, RemoteSubscription{
			RailSubscriptionID: "nmi_delayed",
			Status:             SubscriptionStatusActive,
			NextBillingAt:      &futureStart,
			StartedAt:          &futureStart,
			Raw:                raw,
		}, now, ObservationSourceProbe, nil)
		require.True(t, ok)
		require.Nil(t, params.StartedAt, "future delayed-start start_date must not populate provider_schedules.started_at")
		require.NotNil(t, obsStartedAt)
		require.True(t, obsStartedAt.Equal(futureStart))
		obs := scheduleObservationFromUpsert(params, obsStartedAt, false)
		require.NotNil(t, obs.StartedAt)
		require.True(t, obs.StartedAt.Equal(futureStart))
		require.NotNil(t, params.NextBillingAt)
		require.True(t, params.NextBillingAt.Equal(futureStart))
	})

	t.Run("future NMI compact start_date from raw is preserved on observation only", func(t *testing.T) {
		raw := json.RawMessage(`{"source":"nmi_query","subscription":{"id":"nmi_compact","start_date":"20270105","next_billing_date":"20270105"}}`)
		params, obsStartedAt, ok := buildProviderScheduleMirror(mid, pspID, ProviderNMI, RemoteSubscription{
			RailSubscriptionID: "nmi_compact",
			Status:             SubscriptionStatusActive,
			NextBillingAt:      &futureStart,
			Raw:                raw,
		}, now, ObservationSourceProbe, nil)
		require.True(t, ok)
		require.Nil(t, params.StartedAt)
		require.NotNil(t, obsStartedAt)
		require.True(t, obsStartedAt.Equal(futureStart))
		obs := scheduleObservationFromUpsert(params, obsStartedAt, false)
		require.NotNil(t, obs.StartedAt)
		require.True(t, obs.StartedAt.Equal(futureStart))
	})

	t.Run("past NMI start_date from raw is preserved as started_at", func(t *testing.T) {
		raw := json.RawMessage(`{"source":"nmi_recurring_v5","subscription":{"id":"nmi_past","start_date":"2026-10-01","next_billing_date":"2027-01-01"}}`)
		params, ok := buildProviderScheduleParams(mid, pspID, ProviderNMI, RemoteSubscription{
			RailSubscriptionID: "nmi_past",
			Status:             SubscriptionStatusActive,
			NextBillingAt:      &futureStart,
			Raw:                raw,
		}, now, ObservationSourceRoster, nil)
		require.True(t, ok)
		require.NotNil(t, params.StartedAt)
		require.True(t, params.StartedAt.Equal(pastStart))
	})
}
