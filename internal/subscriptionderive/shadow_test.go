package subscriptionderive

import (
	"encoding/json"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/decline"
	"github.com/open-rails/openrails/internal/modules/collection"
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

func TestShadowDecodeFacts_ProviderReadCoverageAndNoticeDisputed(t *testing.T) {
	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	since := now.Add(-30 * 24 * time.Hour)

	prPayload, err := json.Marshal(map[string]any{
		"read_at":                  now,
		"started_at":               since,
		"has_transaction_coverage": true,
		"transaction_window_since": since,
	})
	require.NoError(t, err)

	ndPayload, err := json.Marshal(map[string]any{
		"end_reason": "user",
		"reason":     "member requested cancel via portal",
	})
	require.NoError(t, err)

	facts := shadowDecodeFacts([]gen.ListSubscriptionFactsBySubscriptionIDsRow{
		{
			ID:          uuid.New(),
			FactType:    string(FactProviderReadSettled),
			EffectiveAt: now,
			ObservedAt:  now,
			Source:      "probe",
			Payload:     prPayload,
		},
		{
			ID:          uuid.New(),
			FactType:    string(FactNoticeDisputed),
			EffectiveAt: now.Add(time.Minute),
			ObservedAt:  now.Add(time.Minute),
			Source:      "webhook",
			Payload:     ndPayload,
		},
	})
	require.Len(t, facts, 2)
	require.NotNil(t, facts[0].ProviderRead)
	require.True(t, facts[0].ProviderRead.HasTransactionCoverage)
	require.NotNil(t, facts[0].ProviderRead.TransactionWindowSince)
	require.True(t, facts[0].ProviderRead.TransactionWindowSince.Equal(since))

	require.NotNil(t, facts[1].NoticeDisputed)
	require.Equal(t, models.EndReasonUser, facts[1].NoticeDisputed.EndReason)
	require.Equal(t, "member requested cancel via portal", facts[1].NoticeDisputed.Reason)
}

func TestShadowDecodeFacts_StartOnlyProviderRead(t *testing.T) {
	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	started := now.Add(-60 * 24 * time.Hour)
	readAt := now.Add(-2 * 24 * time.Hour)

	openPayload, err := json.Marshal(map[string]any{
		"collection_policy": "provider",
		"provider_read_at":  readAt,
	})
	require.NoError(t, err)

	startOnlyPayload, err := json.Marshal(map[string]any{
		"started_at": started,
		"start_only": true,
	})
	require.NoError(t, err)

	facts := shadowDecodeFacts([]gen.ListSubscriptionFactsBySubscriptionIDsRow{
		{
			ID:          uuid.New(),
			FactType:    string(FactOpeningAgreement),
			EffectiveAt: readAt,
			ObservedAt:  readAt,
			Source:      "system",
			Payload:     openPayload,
		},
		{
			ID:          uuid.New(),
			FactType:    string(FactProviderReadSettled),
			EffectiveAt: started,
			ObservedAt:  now,
			Source:      "provider",
			Payload:     startOnlyPayload,
		},
	})

	// Expect synthesized provider_read_settled (from opening_agreement), opening_agreement, and start_only fact.
	require.Len(t, facts, 3)
	require.Equal(t, FactProviderReadSettled, facts[0].Type)
	require.False(t, facts[0].ProviderRead.StartOnly)
	require.True(t, facts[0].ProviderRead.ReadAt.Equal(readAt))

	require.Equal(t, FactProviderReadSettled, facts[2].Type)
	require.NotNil(t, facts[2].ProviderRead)
	require.True(t, facts[2].ProviderRead.StartOnly)
	require.NotNil(t, facts[2].ProviderRead.StartedAt)
	require.True(t, facts[2].ProviderRead.StartedAt.Equal(started))
}

func TestShadowDecodeObservations_StripeUnpaidIsExpired(t *testing.T) {
	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	unpaid := "unpaid"
	pastDue := "past_due"

	got := shadowDecodeObservations([]gen.ListProviderScheduleObservationsByKeysRow{
		{
			ID:                 uuid.New(),
			Rail:               string(models.RailStripe),
			RailSubscriptionID: "sub_unpaid",
			Status:             "past_due",
			RawStatus:          &unpaid,
			ObservedAt:         now,
			ObservationSource:  "probe",
		},
		{
			ID:                 uuid.New(),
			Rail:               string(models.RailStripe),
			RailSubscriptionID: "sub_past_due",
			Status:             "past_due",
			RawStatus:          &pastDue,
			ObservedAt:         now,
			ObservationSource:  "probe",
		},
		{
			ID:                 uuid.New(),
			Rail:               string(models.RailNMI),
			RailSubscriptionID: "nmi_unpaid",
			Status:             "past_due",
			RawStatus:          &unpaid,
			ObservedAt:         now,
			ObservationSource:  "probe",
		},
	}, shadowPSPFreshness{})

	require.Len(t, got, 3)
	require.Equal(t, ObsStatusExpired, got[0].Status)
	require.Equal(t, ObsStatusPastDue, got[1].Status)
	require.Equal(t, ObsStatusPastDue, got[2].Status)
}

func TestShadowDecodeInvoices_SourceKind(t *testing.T) {
	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	srcKind := "provider_pre_schedule"
	got := shadowDecodeInvoices([]gen.ListSubscriptionInvoicesForDerivationRow{
		{
			ID:         uuid.New(),
			Origin:     "subscription",
			SourceKind: &srcKind,
			Status:     "paid",
			Currency:   "USD",
			Total:      1999,
			CreatedAt:  now,
		},
	}, nil)
	require.Len(t, got, 1)
	require.Equal(t, "provider_pre_schedule", got[0].SourceKind)
}

func TestShadowDecodeAttempts_PreservesClassifiedMetadataAndCustomerRetry(t *testing.T) {
	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	act := string(decline.Retry)
	cause := string(billing.DeclineCauseCustomer)
	reason := string(billing.DeclineInsufficientFunds)
	respCode := "202"
	netAdvice := "24"

	got := shadowDecodeAttempts([]gen.ListSubscriptionAttemptsForDerivationRow{
		{
			ID:                uuid.New(),
			Rail:              string(models.RailNMI),
			Kind:              "customer_retry",
			Owner:             "openrails",
			Source:            "checkout",
			Outcome:           "declined",
			Action:            &act,
			DeclineCause:      &cause,
			Reason:            &reason,
			ResponseCode:      &respCode,
			NetworkAdviceCode: &netAdvice,
			AttemptedAt:       now,
		},
	})
	require.Len(t, got, 1)
	require.True(t, got[0].CustomerAttempt)
	require.NotNil(t, got[0].Classified)
	require.Equal(t, decline.Retry, got[0].Classified.Action)
	require.Equal(t, billing.DeclineInsufficientFunds, got[0].Classified.Reason)
	require.Equal(t, decline.Mapped, got[0].Classified.Coverage)
	require.Equal(t, "202", got[0].Classified.Code)
	require.Greater(t, got[0].Classified.RetryAfter, time.Duration(0))
	require.Equal(t, got[0].Classified.RetryAfter, got[0].RetryAfter)
}

func TestShadowBuildInput_PreservesProviderAccessDefaultSnapshot(t *testing.T) {
	now := time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC)
	started := now.Add(-30 * 24 * time.Hour)
	subID := uuid.New()
	merchantID := uuid.New()
	custID := uuid.New()
	pspID := uuid.New()
	prodID := uuid.New()
	railSubID := "ccbill-sub-noprice"

	t.Run("PriceID nil preserves ProviderAccessDefaultSnapshot when FactImportDeclared omits snapshot fields", func(t *testing.T) {
		importPayload, err := json.Marshal(map[string]any{
			"collection_policy":    "provider",
			"rail":                 "ccbill",
			"rail_subscription_id": railSubID,
			"product_id":           prodID.String(),
			"status":               "active",
			"started_at":           started,
		})
		require.NoError(t, err)

		sub := gen.BillingSubscription{
			ID:                            subID,
			MerchantID:                    merchantID,
			CustomerID:                    custID,
			PspID:                         pspID,
			Rail:                          string(models.RailCCBill),
			CollectionPolicy:              string(models.CollectionPolicyProvider),
			RailSubscriptionID:            &railSubID,
			PriceID:                       nil,
			ProductID:                     prodID,
			AccessDurationHoursSnapshot:   nil,
			ProviderAccessDefaultSnapshot: true,
			Status:                        string(models.StatusActive),
			StartedAt:                     &started,
			CreatedAt:                     started,
			UpdatedAt:                     started,
		}
		factRows := []gen.ListSubscriptionFactsBySubscriptionIDsRow{
			{
				ID:             uuid.New(),
				SubscriptionID: subID,
				FactType:       string(FactImportDeclared),
				EffectiveAt:    started,
				ObservedAt:     started,
				Source:         "import",
				ProductID:      &prodID,
				Payload:        importPayload,
			},
		}

		in := shadowBuildInput(sub, now, collection.DefaultPolicy, MerchantControls{}, shadowPSPFreshness{}, map[uuid.UUID]PriceCadence{}, factRows, nil, nil, nil, nil, nil, nil, nil)
		require.Equal(t, prodID, in.PriceCadence.ProductID)
		require.True(t, in.PriceCadence.ProviderAccessDefault)
		require.Nil(t, in.PriceCadence.AccessDurationHours)

		derived := Derive(in)
		require.NoError(t, ValidateDerivedInvariants(derived))
		require.Equal(t, prodID, derived.ProductID)
		require.True(t, derived.ProviderAccessDefaultSnapshot)
		require.Nil(t, derived.AccessDurationHoursSnapshot)
	})

	t.Run("PriceID present pulls cadence from priceCache while preserving subscription access snapshot when FactImportDeclared omits it", func(t *testing.T) {
		priceID := uuid.New()
		subHours := int32(720)
		cacheHours := 1440

		importPayload, err := json.Marshal(map[string]any{
			"collection_policy":    "provider",
			"rail":                 "ccbill",
			"rail_subscription_id": railSubID,
			"price_id":             priceID.String(),
			"product_id":           prodID.String(),
			"status":               "active",
			"started_at":           started,
		})
		require.NoError(t, err)

		sub := gen.BillingSubscription{
			ID:                            subID,
			MerchantID:                    merchantID,
			CustomerID:                    custID,
			PspID:                         pspID,
			Rail:                          string(models.RailCCBill),
			CollectionPolicy:              string(models.CollectionPolicyProvider),
			RailSubscriptionID:            &railSubID,
			PriceID:                       &priceID,
			ProductID:                     prodID,
			AccessDurationHoursSnapshot:   &subHours,
			ProviderAccessDefaultSnapshot: false,
			Status:                        string(models.StatusActive),
			StartedAt:                     &started,
			CreatedAt:                     started,
			UpdatedAt:                     started,
		}
		priceCache := map[uuid.UUID]PriceCadence{
			priceID: {
				PriceID:               priceID,
				ProductID:             prodID,
				CycleMonths:           1,
				AccessDurationHours:   &cacheHours,
				ProviderAccessDefault: true,
			},
		}
		factRows := []gen.ListSubscriptionFactsBySubscriptionIDsRow{
			{
				ID:             uuid.New(),
				SubscriptionID: subID,
				FactType:       string(FactImportDeclared),
				EffectiveAt:    started,
				ObservedAt:     started,
				Source:         "import",
				PriceID:        &priceID,
				ProductID:      &prodID,
				Payload:        importPayload,
			},
		}

		in := shadowBuildInput(sub, now, collection.DefaultPolicy, MerchantControls{}, shadowPSPFreshness{}, priceCache, factRows, nil, nil, nil, nil, nil, nil, nil)
		require.Equal(t, priceID, in.PriceCadence.PriceID)
		require.Equal(t, 1, in.PriceCadence.CycleMonths)
		require.False(t, in.PriceCadence.ProviderAccessDefault)
		require.NotNil(t, in.PriceCadence.AccessDurationHours)
		require.Equal(t, 720, *in.PriceCadence.AccessDurationHours)

		derived := Derive(in)
		require.NoError(t, ValidateDerivedInvariants(derived))
		require.False(t, derived.ProviderAccessDefaultSnapshot)
		require.NotNil(t, derived.AccessDurationHoursSnapshot)
		require.Equal(t, 720, *derived.AccessDurationHoursSnapshot)
	})

	t.Run("FactImportDeclared snapshot fields decode and drive derivation", func(t *testing.T) {
		importPayload, err := json.Marshal(map[string]any{
			"collection_policy":                "provider",
			"rail":                             "ccbill",
			"rail_subscription_id":             railSubID,
			"product_id":                       prodID.String(),
			"access_duration_hours_snapshot":   nil,
			"provider_access_default_snapshot": true,
			"status":                           "active",
			"started_at":                       started,
		})
		require.NoError(t, err)

		sub := gen.BillingSubscription{
			ID:                            subID,
			MerchantID:                    merchantID,
			CustomerID:                    custID,
			PspID:                         pspID,
			Rail:                          string(models.RailCCBill),
			CollectionPolicy:              string(models.CollectionPolicyProvider),
			RailSubscriptionID:            &railSubID,
			PriceID:                       nil,
			ProductID:                     prodID,
			AccessDurationHoursSnapshot:   nil,
			ProviderAccessDefaultSnapshot: false, // stale row value healed by fact log
			Status:                        string(models.StatusActive),
			StartedAt:                     &started,
			CreatedAt:                     started,
			UpdatedAt:                     started,
		}
		factRows := []gen.ListSubscriptionFactsBySubscriptionIDsRow{
			{
				ID:             uuid.New(),
				SubscriptionID: subID,
				FactType:       string(FactImportDeclared),
				EffectiveAt:    started,
				ObservedAt:     started,
				Source:         "import",
				ProductID:      &prodID,
				Payload:        importPayload,
			},
		}

		in := shadowBuildInput(sub, now, collection.DefaultPolicy, MerchantControls{}, shadowPSPFreshness{}, map[uuid.UUID]PriceCadence{}, factRows, nil, nil, nil, nil, nil, nil, nil)
		require.Len(t, in.Facts, 1)
		require.NotNil(t, in.Facts[0].ImportDecl)
		require.NotNil(t, in.Facts[0].ImportDecl.ProviderAccessDefaultSnapshot)
		require.True(t, *in.Facts[0].ImportDecl.ProviderAccessDefaultSnapshot)

		derived := Derive(in)
		require.NoError(t, ValidateDerivedInvariants(derived))
		require.True(t, derived.ProviderAccessDefaultSnapshot)
		require.Nil(t, derived.AccessDurationHoursSnapshot)
	})
}

func TestShadowSynthesizeMissingFacts_ReasonOnlyCancelDoesNotReviveEndedSub(t *testing.T) {
	now := time.Date(2026, 5, 5, 12, 0, 0, 0, time.UTC)
	started := time.Date(2026, 4, 1, 10, 0, 0, 0, time.UTC)
	canceledAt := time.Date(2026, 4, 15, 0, 0, 0, 0, time.UTC)
	chargebackAt := time.Date(2026, 4, 20, 14, 0, 0, 0, time.UTC)
	endedAt := time.Date(2026, 4, 30, 23, 59, 59, 0, time.UTC)

	subID := uuid.New()
	prodID := uuid.New()
	priceID := uuid.New()
	pspID := uuid.New()
	merchantID := uuid.New()
	custID := uuid.New()
	railSubID := "0555666777"
	unknownReason := string(models.EndReasonUnknown)
	userReason := string(models.EndReasonUser)
	cbReason := string(models.EndReasonChargeback)
	immFalse := false

	userPayload, err := json.Marshal(map[string]any{
		"reason":      userReason,
		"immediate":   false,
		"reason_only": true,
		"canceled_at": canceledAt,
	})
	require.NoError(t, err)
	cbPayload, err := json.Marshal(map[string]any{
		"reason":      cbReason,
		"immediate":   false,
		"reason_only": true,
		"canceled_at": chargebackAt,
	})
	require.NoError(t, err)

	// Step 1: Legacy ended sub (no opening/cancel fact) receives a reason_only user cancel recovery.
	sub1 := gen.BillingSubscription{
		ID:                            subID,
		MerchantID:                    merchantID,
		CustomerID:                    custID,
		PspID:                         pspID,
		Rail:                          string(models.RailCCBill),
		CollectionPolicy:              string(models.CollectionPolicyProvider),
		RailSubscriptionID:            &railSubID,
		PriceID:                       &priceID,
		ProductID:                     prodID,
		Status:                        string(models.StatusEnded),
		EndReason:                     &unknownReason,
		StartedAt:                     &started,
		EndedAt:                       &endedAt,
		ProviderAccessDefaultSnapshot: true,
		CreatedAt:                     started,
		UpdatedAt:                     now,
	}
	facts1 := []gen.ListSubscriptionFactsBySubscriptionIDsRow{{
		ID:             uuid.New(),
		SubscriptionID: subID,
		FactType:       string(FactCancelRequested),
		EffectiveAt:    now,
		ObservedAt:     now,
		Source:         "provider",
		EndReason:      &userReason,
		Immediate:      &immFalse,
		Payload:        userPayload,
	}}
	in1 := shadowBuildInput(sub1, now, collection.DefaultPolicy, MerchantControls{}, shadowPSPFreshness{}, map[uuid.UUID]PriceCadence{}, facts1, nil, nil, nil, nil, nil, nil, nil)
	d1 := Derive(in1)
	require.NoError(t, ValidateDerivedInvariants(d1))
	require.Equal(t, models.StatusEnded, d1.Status, "reason_only cancel recovery must never revive a pre-fact-log ended subscription")
	require.NotNil(t, d1.EndReason)
	require.Equal(t, models.EndReasonUser, *d1.EndReason)
	require.NotNil(t, d1.CanceledAt)
	require.True(t, d1.CanceledAt.UTC().Equal(canceledAt))
	require.NotNil(t, d1.EndedAt)
	require.True(t, d1.EndedAt.UTC().Equal(endedAt))

	// Step 2: Subsequent chargeback recovery (Apr 20) after EndedAt > CanceledAt (Apr 30 > Apr 15)
	// must not clamp EndedAt back to Apr 15 or clamp CanceledAt to Apr 15.
	sub2 := sub1
	sub2.EndReason = &userReason
	sub2.CanceledAt = &canceledAt
	facts2 := append(facts1, gen.ListSubscriptionFactsBySubscriptionIDsRow{
		ID:             uuid.New(),
		SubscriptionID: subID,
		FactType:       string(FactCancelRequested),
		EffectiveAt:    now.Add(time.Microsecond),
		ObservedAt:     now,
		Source:         "provider",
		EndReason:      &cbReason,
		Immediate:      &immFalse,
		Payload:        cbPayload,
	})
	in2 := shadowBuildInput(sub2, now, collection.DefaultPolicy, MerchantControls{}, shadowPSPFreshness{}, map[uuid.UUID]PriceCadence{}, facts2, nil, nil, nil, nil, nil, nil, nil)
	d2 := Derive(in2)
	require.NoError(t, ValidateDerivedInvariants(d2))
	require.Equal(t, models.StatusEnded, d2.Status)
	require.NotNil(t, d2.EndReason)
	require.Equal(t, models.EndReasonChargeback, *d2.EndReason)
	require.NotNil(t, d2.CanceledAt)
	require.True(t, d2.CanceledAt.UTC().Equal(chargebackAt), "expected chargeback canceled_at %s, got %s", chargebackAt, d2.CanceledAt.UTC())
	require.NotNil(t, d2.EndedAt)
	require.True(t, d2.EndedAt.UTC().Equal(endedAt), "expected ended_at preserved at %s, got %s", endedAt, d2.EndedAt.UTC())
}

func TestShadowDecodeActionsNormalizesAuthorizationInstants(t *testing.T) {
	at := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	local := time.FixedZone("UTC+01", 3600)
	row := gen.ListSubscriptionActionsForDerivationRow{
		AuthorizationDueAt: at, AuthorizationDeferredAt: at.Add(time.Hour), AuthorizationRetryAt: at.Add(24 * time.Hour),
	}
	utc := shadowDecodeActions([]gen.ListSubscriptionActionsForDerivationRow{row})
	row.AuthorizationDueAt = row.AuthorizationDueAt.In(local)
	row.AuthorizationDeferredAt = row.AuthorizationDeferredAt.In(local)
	row.AuthorizationRetryAt = row.AuthorizationRetryAt.In(local)
	localActions := shadowDecodeActions([]gen.ListSubscriptionActionsForDerivationRow{row})
	require.True(t, reflect.DeepEqual(utc, localActions))
}
