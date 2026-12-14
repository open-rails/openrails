package subscriptionderive

import (
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
)

func TestShadowDecodeFacts_Migration0009Payloads(t *testing.T) {
	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	started := now.Add(-30 * 24 * time.Hour)
	readAt := now.Add(-24 * time.Hour)
	periodEnd := now.Add(5 * 24 * time.Hour)
	priceID := uuid.New()
	prodID := uuid.New()

	openPayload, err := json.Marshal(map[string]any{
		"collection_policy":        "nmi_schedule",
		"price_id":                 priceID.String(),
		"product_id":               prodID.String(),
		"started_at":               started,
		"current_period_starts_at": started,
		"current_period_ends_at":   periodEnd,
		"rail_subscription_id":     "nmi-sub-1",
		"provider_read_at":         readAt,
	})
	require.NoError(t, err)

	endReason := "user"
	imm := false
	cancelAt := now.Add(-time.Hour)
	endedAt := now.Add(24 * time.Hour)
	cancelPayload, err := json.Marshal(map[string]any{
		"canceled_at":          cancelAt,
		"ended_at":             endedAt,
		"cancel_at_period_end": false,
	})
	require.NoError(t, err)

	facts := shadowDecodeFacts([]gen.ListSubscriptionFactsBySubscriptionIDsRow{
		{
			ID:          uuid.New(),
			FactType:    string(FactOpeningAgreement),
			EffectiveAt: started,
			ObservedAt:  started,
			Source:      "system",
			PriceID:     &priceID,
			ProductID:   &prodID,
			Payload:     openPayload,
		},
		{
			ID:          uuid.New(),
			FactType:    string(FactCancelRequested),
			EffectiveAt: cancelAt,
			ObservedAt:  cancelAt,
			Source:      "system",
			EndReason:   &endReason,
			Immediate:   &imm,
			Payload:     cancelPayload,
		},
	})

	// Expect opening_agreement + synthesized provider_read_settled + cancel_requested.
	require.Len(t, facts, 3)
	require.Equal(t, FactProviderReadSettled, facts[0].Type)
	require.NotNil(t, facts[0].ProviderRead)
	require.True(t, readAt.Equal(facts[0].ProviderRead.ReadAt))

	require.Equal(t, FactOpeningAgreement, facts[1].Type)
	require.NotNil(t, facts[1].Opening)
	require.Equal(t, models.CollectionPolicyNMISchedule, facts[1].Opening.CollectionPolicy)
	require.Equal(t, "nmi-sub-1", facts[1].Opening.RailSubscriptionID)

	require.Equal(t, FactCancelRequested, facts[2].Type)
	require.NotNil(t, facts[2].Cancel)
	require.Equal(t, models.EndReasonUser, facts[2].Cancel.Reason)
	require.False(t, facts[2].Cancel.Immediate)
	require.NotNil(t, facts[2].Cancel.CanceledAt)
	require.True(t, facts[2].Cancel.CanceledAt.Equal(cancelAt))
	require.NotNil(t, facts[2].Cancel.EndedAt)
	require.True(t, facts[2].Cancel.EndedAt.Equal(endedAt))
}

func TestShadowCompareSubscription_ToleranceAndSampleCap(t *testing.T) {
	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	start := now.Add(-10 * 24 * time.Hour)
	end := now.Add(20 * 24 * time.Hour)
	endPlus500ms := end.Add(500 * time.Millisecond)

	rep := &ParityReport{
		MerchantID:     uuid.New(),
		CheckedAt:      now,
		CategoryCounts: map[string]int{},
		Categories:     map[string]ParityCategorySummary{},
	}

	// Within 1s tolerance -> exact match.
	shadowCompareSubscription(rep, gen.BillingSubscription{
		ID:                    uuid.New(),
		Rail:                  "nmi",
		CollectionPolicy:      "engine",
		Status:                "active",
		CurrentPeriodStartsAt: &start,
		CurrentPeriodEndsAt:   &end,
	}, DerivedSubscription{
		Status:                models.StatusActive,
		CurrentPeriodStartsAt: &start,
		CurrentPeriodEndsAt:   &endPlus500ms,
	}, nil)
	require.Equal(t, 1, rep.Checked)
	require.Equal(t, 1, rep.Matched)
	require.Equal(t, 0, rep.Mismatched)

	// 12 status mismatches -> count=12, samples capped at 10.
	for i := 0; i < 12; i++ {
		var invErr error
		if i == 0 {
			invErr = errors.New("bad invariant")
		}
		shadowCompareSubscription(rep, gen.BillingSubscription{
			ID:               uuid.New(),
			Rail:             "nmi",
			CollectionPolicy: "nmi_schedule",
			Status:           "active",
		}, DerivedSubscription{
			Status: models.StatusPastDue,
		}, invErr)
	}
	require.Equal(t, 13, rep.Checked)
	require.Equal(t, 1, rep.Matched)
	require.Equal(t, 12, rep.Mismatched)
	require.Equal(t, 1, rep.InvariantErrors)
	require.Equal(t, 12, rep.CategoryCounts[ParityCategoryStatusDiff])
	require.Len(t, rep.Categories[ParityCategoryStatusDiff].Samples, shadowMaxSamples)
	require.Equal(t, 1, rep.CategoryCounts[ParityCategoryInvariantError])
}

func TestAppendSynthesizedPendingChange(t *testing.T) {
	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	priceID := uuid.New()
	sub := gen.BillingSubscription{
		ID:                 uuid.New(),
		PriceID:            &priceID,
		PendingFromPriceID: &priceID,
		PendingPriceID:     &priceID,
		PendingEffectiveAt: &now,
		PendingAt:          &now,
		UpdatedAt:          now,
	}

	got := appendSynthesizedPendingChange(sub, nil)
	require.Len(t, got, 1)
	require.Equal(t, FactScheduledChangeSet, got[0].Type)
	require.NotNil(t, got[0].ScheduledChange)
	require.Equal(t, priceID, got[0].ScheduledChange.PriceID)
	require.True(t, got[0].ScheduledChange.EffectiveAt.Equal(now))

	// A scheduled change applied at or after pending_at prevents re-synthesizing.
	applied := []Fact{{ID: uuid.New(), Type: FactScheduledChangeApplied, EffectiveAt: now.Add(time.Minute)}}
	gotApplied := appendSynthesizedPendingChange(sub, applied)
	require.Len(t, gotApplied, 1)
	require.Equal(t, FactScheduledChangeApplied, gotApplied[0].Type)
}
