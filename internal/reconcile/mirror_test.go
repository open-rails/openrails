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
		params, ok := buildProviderScheduleParams(mid, pspID, ProviderNMI, RemoteSubscription{
			RailSubscriptionID: "nmi_delayed",
			Status:             SubscriptionStatusActive,
			NextBillingAt:      &futureStart,
			StartedAt:          &futureStart,
			Raw:                raw,
		}, now, ObservationSourceProbe, nil)
		require.True(t, ok)
		require.Nil(t, params.StartedAt, "future delayed-start start_date must not populate provider_schedules.started_at")
		require.NotNil(t, params.NextBillingAt)
		require.True(t, params.NextBillingAt.Equal(futureStart))
		require.Contains(t, string(params.RawPayload), `"start_date":"2027-01-05"`)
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
