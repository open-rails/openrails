package handlers

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/causalgraph"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/subscriptionderive"
)

func TestExplainCausalNodeConversion(t *testing.T) {
	in := causalgraph.Explanation{
		Node:      "derived_subscription",
		Kind:      "derived",
		Summary:   "status=active",
		EvalCount: 1,
		Parents: []causalgraph.Explanation{
			{
				Node:      "lifecycle",
				Kind:      "derived",
				Summary:   "active until 2026-12-31",
				EvalCount: 2,
				Parents: []causalgraph.Explanation{
					{
						Node:      "payments",
						Kind:      "input",
						Summary:   "1 succeeded payment",
						EvalCount: 1,
					},
				},
			},
			{
				Node:      "facts",
				Kind:      "input",
				Summary:   "opening_agreement",
				EvalCount: 1,
			},
		},
	}

	got := causalExplanationNodeFromGraph(in)
	require.Equal(t, billing.CausalExplanationNode{
		Node:      "derived_subscription",
		Kind:      "derived",
		Summary:   "status=active",
		EvalCount: 1,
		Parents: []billing.CausalExplanationNode{
			{
				Node:      "lifecycle",
				Kind:      "derived",
				Summary:   "active until 2026-12-31",
				EvalCount: 2,
				Parents: []billing.CausalExplanationNode{
					{
						Node:      "payments",
						Kind:      "input",
						Summary:   "1 succeeded payment",
						EvalCount: 1,
					},
				},
			},
			{
				Node:      "facts",
				Kind:      "input",
				Summary:   "opening_agreement",
				EvalCount: 1,
			},
		},
	}, got)
}

func TestExplainBuildSubscriptionExplanationInSync(t *testing.T) {
	subUUID := uuid.New()
	subID := billing.SubscriptionID(subUUID)
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	periodStart := now.Add(-24 * time.Hour)
	periodEnd := now.Add(29 * 24 * time.Hour)
	canceledAt := now.Add(-time.Hour)
	dueAt := now.Add(2 * time.Hour)
	userReason := models.EndReasonUser
	merchantReason := models.EndReasonMerchant
	userReasonStr := string(userReason)
	retrying := models.DunningStateRetrying

	exp := causalgraph.Explanation{
		Node:      "derived_subscription",
		Kind:      "derived",
		Summary:   "status=active",
		EvalCount: 1,
	}

	t.Run("matching active subscription is in sync", func(t *testing.T) {
		stored := gen.BillingSubscription{
			ID:                subUUID,
			Status:            string(models.StatusActive),
			CancelAtPeriodEnd: false,
		}
		derived := subscriptionderive.DerivedSubscription{
			SubscriptionID:        subUUID,
			Status:                models.StatusActive,
			CurrentPeriodStartsAt: &periodStart,
			CurrentPeriodEndsAt:   &periodEnd,
			DesiredIntents: []subscriptionderive.DesiredIntent{
				{
					Kind:           subscriptionderive.IntentPSPReadProbe,
					IdempotencyKey: "probe:1",
					DueAt:          &dueAt,
					Reason:         "refresh schedule",
				},
			},
		}

		resp := buildSubscriptionExplanation(subID, now, stored, derived, exp)
		require.True(t, resp.InSync)
		require.Empty(t, resp.InvariantError)
		require.Equal(t, billing.SubscriptionActive, resp.StoredStatus)
		require.Equal(t, billing.SubscriptionActive, resp.DerivedStatus)
		require.Equal(t, exp.Format(), resp.FormattedTree)
		require.Len(t, resp.DesiredIntents, 1)
		require.Equal(t, "psp_read_probe", resp.DesiredIntents[0].Kind)
		require.Equal(t, "probe:1", resp.DesiredIntents[0].IdempotencyKey)
		require.NotNil(t, resp.DesiredIntents[0].DueAt)
		require.True(t, dueAt.Equal(*resp.DesiredIntents[0].DueAt))
		require.Equal(t, "refresh schedule", resp.DesiredIntents[0].Reason)
	})

	t.Run("status mismatch marks out of sync", func(t *testing.T) {
		stored := gen.BillingSubscription{
			ID:     subUUID,
			Status: string(models.StatusActive),
		}
		derived := subscriptionderive.DerivedSubscription{
			SubscriptionID:      subUUID,
			Status:              models.StatusPastDue,
			DunningState:        &retrying,
			CurrentPeriodEndsAt: &periodEnd,
		}

		resp := buildSubscriptionExplanation(subID, now, stored, derived, exp)
		require.False(t, resp.InSync)
		require.Empty(t, resp.InvariantError)
		require.NotNil(t, resp.DunningState)
		require.Equal(t, billing.DunningStateRetrying, *resp.DunningState)
	})

	t.Run("cancel_at_period_end mismatch marks out of sync", func(t *testing.T) {
		stored := gen.BillingSubscription{
			ID:                subUUID,
			Status:            string(models.StatusActive),
			CancelAtPeriodEnd: false,
			EndReason:         &userReasonStr,
		}
		derived := subscriptionderive.DerivedSubscription{
			SubscriptionID:      subUUID,
			Status:              models.StatusActive,
			CancelAtPeriodEnd:   true,
			CanceledAt:          &canceledAt,
			EndReason:           &userReason,
			CurrentPeriodEndsAt: &periodEnd,
		}

		resp := buildSubscriptionExplanation(subID, now, stored, derived, exp)
		require.False(t, resp.InSync)
		require.Empty(t, resp.InvariantError)
	})

	t.Run("end_reason mismatch marks out of sync", func(t *testing.T) {
		stored := gen.BillingSubscription{
			ID:                subUUID,
			Status:            string(models.StatusActive),
			CancelAtPeriodEnd: true,
			EndReason:         &userReasonStr,
		}
		derived := subscriptionderive.DerivedSubscription{
			SubscriptionID:      subUUID,
			Status:              models.StatusActive,
			CancelAtPeriodEnd:   true,
			CanceledAt:          &canceledAt,
			EndReason:           &merchantReason,
			CurrentPeriodEndsAt: &periodEnd,
		}

		resp := buildSubscriptionExplanation(subID, now, stored, derived, exp)
		require.False(t, resp.InSync)
		require.Empty(t, resp.InvariantError)
	})

	t.Run("invariant error marks out of sync and populates invariant_error", func(t *testing.T) {
		stored := gen.BillingSubscription{
			ID:     subUUID,
			Status: string(models.StatusPastDue),
		}
		derived := subscriptionderive.DerivedSubscription{
			SubscriptionID: subUUID,
			Status:         models.StatusPastDue,
			// Missing CurrentPeriodEndsAt violates subscriptions_past_due_has_period_end_check.
		}

		resp := buildSubscriptionExplanation(subID, now, stored, derived, exp)
		require.False(t, resp.InSync)
		require.Contains(t, resp.InvariantError, "subscriptions_past_due_has_period_end_check")
		require.NotNil(t, resp.DesiredIntents)
		require.Empty(t, resp.DesiredIntents)
	})
}
