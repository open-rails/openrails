package subscriptionlog

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/subscriptionderive"
)

func int32Ptr(v int32) *int32 { return &v }

func TestPlanActionReconciliation_TerminalFence(t *testing.T) {
	now := time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC)

	t.Run("succeeded provider_cancel blocks duplicate for same rail_subscription_id", func(t *testing.T) {
		existing := []subscriptionderive.ActionFact{
			{
				ID:                 uuid.New(),
				Kind:               subscriptionderive.IntentProviderCancel,
				IdempotencyKey:     "provider_cancel:old-key",
				Status:             "succeeded",
				Origin:             "system",
				RailSubscriptionID: "nmi_sub_123",
				CreatedAt:          now.Add(-time.Hour),
			},
		}
		desired := []subscriptionderive.DesiredIntent{
			{
				Kind:               subscriptionderive.IntentProviderCancel,
				IdempotencyKey:     "provider_cancel:new-key",
				RailSubscriptionID: "nmi_sub_123",
				Reason:             "dunning_exhausted",
			},
		}
		plan := PlanActionReconciliation(existing, desired)
		require.Empty(t, plan.ToEnqueue)
		require.Empty(t, plan.ToSupersede)
	})

	t.Run("succeeded provider_cancel for old schedule does not block new schedule", func(t *testing.T) {
		existing := []subscriptionderive.ActionFact{
			{
				ID:                 uuid.New(),
				Kind:               subscriptionderive.IntentProviderCancel,
				IdempotencyKey:     "provider_cancel:old-schedule",
				Status:             "succeeded",
				Origin:             "system",
				RailSubscriptionID: "nmi_sub_old",
				CreatedAt:          now.Add(-24 * time.Hour),
			},
		}
		desired := []subscriptionderive.DesiredIntent{
			{
				Kind:               subscriptionderive.IntentProviderCancel,
				IdempotencyKey:     "provider_cancel:new-schedule",
				RailSubscriptionID: "nmi_sub_new",
				Reason:             "user",
			},
		}
		plan := PlanActionReconciliation(existing, desired)
		require.Len(t, plan.ToEnqueue, 1)
		require.Equal(t, "provider_cancel:new-schedule", plan.ToEnqueue[0].IdempotencyKey)
		require.Empty(t, plan.ToSupersede)
	})

	t.Run("existing idempotency key in any status is never duplicated", func(t *testing.T) {
		for _, status := range []string{"pending", "in_flight", "failed_retryable", "unknown_needs_verify", "succeeded", "failed_terminal", "discarded"} {
			existing := []subscriptionderive.ActionFact{
				{
					ID:             uuid.New(),
					Kind:           subscriptionderive.IntentNMISchedulePause,
					IdempotencyKey: "nmi_schedule_pause:pause:sub:rs:1",
					Status:         status,
					Origin:         "system",
					CreatedAt:      now,
				},
			}
			desired := []subscriptionderive.DesiredIntent{
				{
					Kind:               subscriptionderive.IntentNMISchedulePause,
					IdempotencyKey:     "nmi_schedule_pause:pause:sub:rs:1",
					Pause:              true,
					RailSubscriptionID: "rs",
				},
			}
			plan := PlanActionReconciliation(existing, desired)
			require.Empty(t, plan.ToEnqueue, "status=%s should not duplicate", status)
			require.Empty(t, plan.ToSupersede, "status=%s should not supersede desired key", status)
		}
	})
}

func TestPlanActionReconciliation_InFlightFence(t *testing.T) {
	now := time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC)

	existing := []subscriptionderive.ActionFact{
		{
			ID:             uuid.New(),
			Kind:           subscriptionderive.IntentProviderCancel,
			IdempotencyKey: "provider_cancel:in-flight",
			Status:         "in_flight",
			Origin:         "system",
			CreatedAt:      now,
		},
		{
			ID:             uuid.New(),
			Kind:           subscriptionderive.IntentManualRebill,
			IdempotencyKey: "manual_rebill:unknown",
			Status:         "unknown_needs_verify",
			Origin:         "system",
			CreatedAt:      now,
		},
		{
			ID:             uuid.New(),
			Kind:           subscriptionderive.IntentNMISchedulePause,
			IdempotencyKey: "nmi_schedule_pause:in-flight",
			Status:         "in_flight",
			Origin:         "system",
			CreatedAt:      now,
		},
	}

	// Empty desired (e.g. recovered subscription) must still never touch in_flight or unknown_needs_verify.
	plan := PlanActionReconciliation(existing, nil)
	require.Empty(t, plan.ToSupersede)
	require.Empty(t, plan.ToEnqueue)

	// An unknown_needs_verify manual_rebill also blocks enqueueing a second concurrent manual_rebill.
	plan2 := PlanActionReconciliation(existing, []subscriptionderive.DesiredIntent{
		{
			Kind:           subscriptionderive.IntentManualRebill,
			IdempotencyKey: "manual_rebill:next-key",
		},
	})
	require.Empty(t, plan2.ToSupersede)
	require.Empty(t, plan2.ToEnqueue)
}

func TestPlanActionReconciliation_SupersedeStaleUnsubmittedSystemActions(t *testing.T) {
	now := time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC)
	staleRebillID := uuid.New()
	staleCancelID := uuid.New()
	stalePauseID := uuid.New()

	existing := []subscriptionderive.ActionFact{
		{
			ID:             staleRebillID,
			Kind:           subscriptionderive.IntentManualRebill,
			IdempotencyKey: "manual_rebill:stale-pending",
			Status:         "pending",
			Origin:         "system",
			SentAttempt:    nil,
			CreatedAt:      now.Add(-time.Hour),
		},
		{
			ID:             staleCancelID,
			Kind:           subscriptionderive.IntentProviderCancel,
			IdempotencyKey: "provider_cancel:stale-retryable",
			Status:         "failed_retryable",
			Origin:         "system",
			SentAttempt:    nil,
			CreatedAt:      now.Add(-time.Hour),
		},
		{
			ID:             stalePauseID,
			Kind:           subscriptionderive.IntentNMISchedulePause,
			IdempotencyKey: "nmi_schedule_pause:stale",
			Status:         "pending",
			Origin:         "system",
			SentAttempt:    nil,
			CreatedAt:      now.Add(-time.Hour),
		},
	}

	// Recovery clears all desired intents -> all three stale unsubmitted system actions are superseded.
	plan := PlanActionReconciliation(existing, nil)
	require.Empty(t, plan.ToEnqueue)
	require.Len(t, plan.ToSupersede, 3)
	require.Equal(t, staleRebillID, plan.ToSupersede[0].ID)
	require.Equal(t, staleCancelID, plan.ToSupersede[1].ID)
	require.Equal(t, stalePauseID, plan.ToSupersede[2].ID)

	// When a new manual_rebill key is desired, the stale unsubmitted system manual_rebill
	// is superseded AND the new one is enqueued.
	planReplace := PlanActionReconciliation(existing[:1], []subscriptionderive.DesiredIntent{
		{
			Kind:           subscriptionderive.IntentManualRebill,
			IdempotencyKey: "manual_rebill:new-key",
			Reason:         "nmi_dunning_retry",
		},
	})
	require.Len(t, planReplace.ToSupersede, 1)
	require.Equal(t, staleRebillID, planReplace.ToSupersede[0].ID)
	require.Len(t, planReplace.ToEnqueue, 1)
	require.Equal(t, "manual_rebill:new-key", planReplace.ToEnqueue[0].IdempotencyKey)
}

func TestPlanActionReconciliation_SentAttemptAndOriginFences(t *testing.T) {
	now := time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC)

	existing := []subscriptionderive.ActionFact{
		{
			ID:             uuid.New(),
			Kind:           subscriptionderive.IntentManualRebill,
			IdempotencyKey: "manual_rebill:sent",
			Status:         "failed_retryable",
			Origin:         "system",
			SentAttempt:    int32Ptr(1),
			CreatedAt:      now,
		},
		{
			ID:             uuid.New(),
			Kind:           subscriptionderive.IntentProviderCancel,
			IdempotencyKey: "provider_cancel:admin",
			Status:         "pending",
			Origin:         "admin",
			SentAttempt:    nil,
			CreatedAt:      now,
		},
		{
			ID:             uuid.New(),
			Kind:           subscriptionderive.IntentProviderCancel,
			IdempotencyKey: "provider_cancel:user",
			Status:         "pending",
			Origin:         "user",
			SentAttempt:    nil,
			CreatedAt:      now,
		},
		{
			ID:             uuid.New(),
			Kind:           subscriptionderive.IntentNMISchedulePause,
			IdempotencyKey: "nmi_schedule_pause:submitted",
			Status:         "pending",
			Origin:         "system",
			SentAttempt:    nil,
			Submitted:      true,
			CreatedAt:      now,
		},
	}

	// None of these may be auto-superseded.
	plan := PlanActionReconciliation(existing, nil)
	require.Empty(t, plan.ToSupersede)
	require.Empty(t, plan.ToEnqueue)
}

func TestPlanActionReconciliation_DeduplicatesDesiredAndIgnoresUnmanaged(t *testing.T) {
	existing := []subscriptionderive.ActionFact{
		{
			ID:             uuid.New(),
			Kind:           subscriptionderive.IntentSubscriptionCollection,
			IdempotencyKey: "subscription_collection:unmanaged",
			Status:         "pending",
			Origin:         "system",
		},
	}
	desired := []subscriptionderive.DesiredIntent{
		{
			Kind:               subscriptionderive.IntentNMISchedulePause,
			IdempotencyKey:     "nmi_schedule_pause:dup",
			Pause:              true,
			RailSubscriptionID: "rs_1",
		},
		{
			Kind:               subscriptionderive.IntentNMISchedulePause,
			IdempotencyKey:     "nmi_schedule_pause:dup",
			Pause:              true,
			RailSubscriptionID: "rs_1",
		},
		{
			Kind:           subscriptionderive.IntentPSPReadProbe,
			IdempotencyKey: "psp_read_probe:ignored",
		},
		{
			Kind:           subscriptionderive.IntentSolanaPull,
			IdempotencyKey: "solana_pull:ignored",
		},
	}

	plan := PlanActionReconciliation(existing, desired)
	require.Empty(t, plan.ToSupersede)
	require.Len(t, plan.ToEnqueue, 1)
	require.Equal(t, "nmi_schedule_pause:dup", plan.ToEnqueue[0].IdempotencyKey)
}

func TestBuildReconcileEnqueueParams_Payloads(t *testing.T) {
	now := time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC)
	due := now.Add(2 * time.Hour)
	subID := uuid.New()
	merchantID := uuid.New()
	custID := uuid.New()
	pspID := uuid.New()
	rs := "sub_stripe_1"

	sub := gen.BillingSubscription{
		ID:                 subID,
		MerchantID:         merchantID,
		CustomerID:         custID,
		PspID:              pspID,
		Rail:               string(models.RailStripe),
		RailSubscriptionID: &rs,
	}
	derived := subscriptionderive.DerivedSubscription{
		Status:            models.StatusActive,
		CancelAtPeriodEnd: true,
	}

	p, err := buildReconcileEnqueueParams(sub, derived, subscriptionderive.DesiredIntent{
		Kind:               subscriptionderive.IntentProviderCancel,
		IdempotencyKey:     "provider_cancel:k1",
		DueAt:              &due,
		Reason:             "user",
		RailSubscriptionID: rs,
	}, now)
	require.NoError(t, err)
	require.Equal(t, "system", p.Origin)
	require.Equal(t, "stripe", p.Rail)
	require.True(t, due.Equal(p.NextAttemptAt))

	var body map[string]any
	require.NoError(t, json.Unmarshal(p.Payload, &body))
	require.Equal(t, rs, body["rail_subscription_id"])
	require.Equal(t, true, body["reversible"])
}
