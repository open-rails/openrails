package subscriptionlog

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/subscriptionderive"
)

func intPtr(v int) *int { return &v }

func TestApplyDerivedToModel_IdenticalRowNoDiff(t *testing.T) {
	now := time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC)
	started := now.Add(-30 * 24 * time.Hour)
	pStart := now.Add(-5 * 24 * time.Hour)
	pEnd := now.Add(25 * 24 * time.Hour)
	readAt := now.Add(-time.Hour)
	anchor := started
	priceID := uuid.New()
	prodID := uuid.New()
	pspID := uuid.New()
	subID := uuid.New()
	merchantID := uuid.New()
	custID := uuid.New()
	qty32 := int32(3)
	hours32 := int32(720)
	rs := "nmi_sub_1"

	// Non-UTC timezone + sub-microsecond nanoseconds must compare equal to Postgres microsecond UTC.
	pEndEDT := pEnd.In(time.FixedZone("EDT", -4*3600)).Add(400 * time.Nanosecond)
	readAtOlder := readAt.Add(-10 * time.Minute)

	cur := gen.BillingSubscription{
		ID:                            subID,
		MerchantID:                    merchantID,
		CustomerID:                    custID,
		PspID:                         pspID,
		Rail:                          string(models.RailNMI),
		CollectionPolicy:              string(models.CollectionPolicyEngine),
		RailSubscriptionID:            &rs,
		PriceID:                       &priceID,
		ProductID:                     prodID,
		Status:                        string(models.StatusActive),
		CancelAtPeriodEnd:             false,
		StartedAt:                     &started,
		CurrentPeriodStartsAt:         &pStart,
		CurrentPeriodEndsAt:           &pEnd,
		ProviderReadAt:                &readAt,
		Quantity:                      &qty32,
		CalendarAnchorAt:              &anchor,
		AccessDurationHoursSnapshot:   &hours32,
		ProviderAccessDefaultSnapshot: false,
		RowVersion:                    7,
	}

	derived := subscriptionderive.DerivedSubscription{
		SubscriptionID:                subID,
		MerchantID:                    merchantID,
		CustomerID:                    custID,
		PspID:                         pspID,
		Rail:                          models.RailNMI,
		CollectionPolicy:              models.CollectionPolicyEngine,
		RailSubscriptionID:            rs,
		PriceID:                       priceID,
		ProductID:                     prodID,
		Quantity:                      intPtr(3),
		CalendarAnchorAt:              &anchor,
		AccessDurationHoursSnapshot:   intPtr(720),
		ProviderAccessDefaultSnapshot: false,
		Status:                        models.StatusActive,
		CancelAtPeriodEnd:             false,
		StartedAt:                     &started,
		CurrentPeriodStartsAt:         &pStart,
		CurrentPeriodEndsAt:           &pEndEDT,
		ProviderReadAt:                &readAtOlder,
	}

	diff := applyDerivedToModel(cur, derived, now)
	require.False(t, diff.Changed())
	require.False(t, diff.CoreChanged)
	require.False(t, diff.ProviderReadChanged)
	require.False(t, diff.PendingChanged)
	require.False(t, diff.TermsChanged)
	require.Equal(t, int64(7), diff.UpdateParams.ExpectedVersion)
}

func TestApplyDerivedToModel_DetectsLifecycleAndMetadataDiffs(t *testing.T) {
	now := time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC)
	started := now.Add(-30 * 24 * time.Hour)
	pStart := now.Add(-5 * 24 * time.Hour)
	pEnd := now.Add(25 * 24 * time.Hour)
	priceID := uuid.New()
	newPriceID := uuid.New()
	prodID := uuid.New()
	pspID := uuid.New()
	subID := uuid.New()
	merchantID := uuid.New()
	custID := uuid.New()

	base := gen.BillingSubscription{
		ID:                    subID,
		MerchantID:            merchantID,
		CustomerID:            custID,
		PspID:                 pspID,
		Rail:                  string(models.RailNMI),
		CollectionPolicy:      string(models.CollectionPolicyNMISchedule),
		PriceID:               &priceID,
		ProductID:             prodID,
		Status:                string(models.StatusActive),
		StartedAt:             &started,
		CurrentPeriodStartsAt: &pStart,
		CurrentPeriodEndsAt:   &pEnd,
		RowVersion:            4,
	}

	baseDerived := subscriptionderive.DerivedSubscription{
		SubscriptionID:        subID,
		MerchantID:            merchantID,
		CustomerID:            custID,
		PspID:                 pspID,
		Rail:                  models.RailNMI,
		CollectionPolicy:      models.CollectionPolicyNMISchedule,
		PriceID:               priceID,
		ProductID:             prodID,
		Status:                models.StatusActive,
		StartedAt:             &started,
		CurrentPeriodStartsAt: &pStart,
		CurrentPeriodEndsAt:   &pEnd,
	}

	t.Run("status and end_reason change", func(t *testing.T) {
		d := baseDerived
		er := models.EndReasonDunningExhausted
		d.Status = models.StatusEnded
		d.CanceledAt = &now
		d.EndedAt = &now
		d.EndReason = &er

		diff := applyDerivedToModel(base, d, now)
		require.True(t, diff.Changed())
		require.True(t, diff.CoreChanged)
		require.Equal(t, string(models.StatusEnded), diff.UpdateParams.Status)
		require.NotNil(t, diff.UpdateParams.EndReason)
		require.Equal(t, string(models.EndReasonDunningExhausted), *diff.UpdateParams.EndReason)
		require.NotNil(t, diff.UpdateParams.EndedAt)
		require.True(t, now.Equal(*diff.UpdateParams.EndedAt))
	})

	t.Run("period end advances", func(t *testing.T) {
		d := baseDerived
		nextEnd := pEnd.Add(30 * 24 * time.Hour)
		d.CurrentPeriodStartsAt = &pEnd
		d.CurrentPeriodEndsAt = &nextEnd

		diff := applyDerivedToModel(base, d, now)
		require.True(t, diff.CoreChanged)
		require.NotNil(t, diff.UpdateParams.CurrentPeriodEndsAt)
		require.True(t, nextEnd.Equal(*diff.UpdateParams.CurrentPeriodEndsAt))
	})

	t.Run("provider_read_at advances without core change", func(t *testing.T) {
		d := baseDerived
		d.ProviderReadAt = &now

		diff := applyDerivedToModel(base, d, now)
		require.True(t, diff.Changed())
		require.False(t, diff.CoreChanged)
		require.True(t, diff.ProviderReadChanged)
		require.NotNil(t, diff.ProviderReadAt)
		require.True(t, now.Equal(*diff.ProviderReadAt))
	})

	t.Run("pending scheduled change added", func(t *testing.T) {
		d := baseDerived
		d.Pending = &models.ScheduledChange{
			FromPriceID: priceID,
			PriceID:     newPriceID,
			EffectiveAt: pEnd,
			CreatedAt:   now,
		}

		diff := applyDerivedToModel(base, d, now)
		require.True(t, diff.Changed())
		require.False(t, diff.CoreChanged)
		require.True(t, diff.PendingChanged)
	})

	t.Run("provider terms updated", func(t *testing.T) {
		d := baseDerived
		d.ProviderTerms = &models.ProviderTerms{
			Source:   "provider_record",
			PriceID:  priceID,
			Amount:   1999,
			Currency: "USD",
			Months:   1,
		}

		diff := applyDerivedToModel(base, d, now)
		require.True(t, diff.Changed())
		require.False(t, diff.CoreChanged)
		require.True(t, diff.TermsChanged)
	})

	t.Run("legacy row with terms does not spuriously diff when derived terms nil", func(t *testing.T) {
		cur := base
		src := "provider_record"
		cur.TermsSource = &src

		diff := applyDerivedToModel(cur, baseDerived, now)
		require.False(t, diff.Changed())
		require.False(t, diff.TermsChanged)
	})

	t.Run("explicit clear provenance clears payment method, quantity, and pending decision without scanning facts", func(t *testing.T) {
		pmID := uuid.New()
		qty := int32(5)
		cur := base
		cur.CollectionPolicy = string(models.CollectionPolicyEngine)
		cur.PaymentMethodID = &pmID
		cur.Quantity = &qty
		cur.PendingPriceID = &newPriceID

		d := baseDerived
		d.CollectionPolicy = models.CollectionPolicyEngine
		d.PaymentMethodCleared = true
		d.QuantityCleared = true
		d.PendingClearDecision = "applied"

		diff := applyDerivedToModel(cur, d, now)
		require.True(t, diff.CoreChanged)
		require.Nil(t, diff.UpdateParams.PaymentMethodID)
		require.Nil(t, diff.UpdateParams.Quantity)
		require.True(t, diff.PendingChanged)
		require.Equal(t, "applied", diff.PendingClearDecision)
	})
}

func TestSkipFactDualEmitGuard(t *testing.T) {
	ctx := context.Background()
	require.False(t, shouldSkipFactDualEmit(ctx))

	projCtx := withSkipFactDualEmit(ctx)
	require.True(t, shouldSkipFactDualEmit(projCtx))

	// With skip flag active, emitOpeningFacts short-circuits immediately
	// without touching q or emitting any facts.
	now := time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC)
	sub := &gen.BillingSubscription{
		ID:         uuid.New(),
		MerchantID: uuid.New(),
		Status:     string(models.StatusEnded),
		CreatedAt:  now,
		UpdatedAt:  now,
	}
	require.NoError(t, emitOpeningFacts(projCtx, nil, sub, Attribution{Decision: "reproject"}, "checkout"))
}

func TestDeferredReprojectCollector(t *testing.T) {
	baseCtx := context.Background()
	sub1 := uuid.New()
	sub2 := uuid.New()

	// No collector attached -> RecordDeferredReproject returns false, Flush returns nil.
	require.False(t, RecordDeferredReproject(baseCtx, sub1))
	res, err := FlushDeferredReproject(baseCtx, nil, uuid.New(), time.Now().UTC())
	require.NoError(t, err)
	require.Nil(t, res)

	ctx := WithDeferredReproject(baseCtx)
	// Calling WithDeferredReproject again reuses the same collector.
	ctx2 := WithDeferredReproject(ctx)
	require.False(t, RecordDeferredReproject(ctx, uuid.Nil))
	require.True(t, RecordDeferredReproject(ctx, sub1))
	require.True(t, RecordDeferredReproject(ctx2, sub2))
	require.True(t, RecordDeferredReproject(ctx2, sub1))

	c, ok := ctx.Value(deferredReprojectKey{}).(*deferredReprojectCollector)
	require.True(t, ok)
	require.Len(t, c.subs, 2)

	// Flush with nil txdb fails explicitly when non-empty, after draining collector.
	_, err = FlushDeferredReproject(ctx, nil, uuid.New(), time.Now().UTC())
	require.Error(t, err)
	require.Empty(t, c.subs)

	// Subsequent empty flush returns nil without error.
	res, err = FlushDeferredReproject(ctx, nil, uuid.New(), time.Now().UTC())
	require.NoError(t, err)
	require.Nil(t, res)
}

func TestReprojectMerchantInTx_Validation(t *testing.T) {
	now := time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC)

	_, err := ReprojectMerchantInTx(context.Background(), nil, uuid.New(), now)
	require.Error(t, err)
	require.Contains(t, err.Error(), "transaction db handle")

	_, err = ReprojectMerchantInTx(context.Background(), nil, uuid.Nil, now)
	require.Error(t, err)
}

func TestReprojectOptions_SkipVerificationAndPreserveRestored(t *testing.T) {
	def := resolveReprojectConfig(nil)
	require.True(t, def.reconcileActions)
	require.False(t, def.skipVerification)
	require.False(t, def.preserveRestoredState)
	require.True(t, shouldLoadDunningPolicy(def))

	cfg := resolveReprojectConfig([]ReprojectOption{
		WithSkipActions(),
		WithSkipVerification(),
		WithPreserveRestoredState(),
	})
	require.False(t, cfg.reconcileActions)
	require.True(t, cfg.skipVerification)
	require.True(t, cfg.preserveRestoredState)
	require.False(t, shouldLoadDunningPolicy(cfg))

	inNormal := subscriptionderive.Input{
		Controls: subscriptionderive.MerchantControls{PSPStale: true},
	}
	normalizeReprojectInput(&inNormal, def)
	require.True(t, inNormal.Controls.PSPStale)

	inRestore := subscriptionderive.Input{
		Controls: subscriptionderive.MerchantControls{PSPStale: true},
	}
	normalizeReprojectInput(&inRestore, cfg)
	require.False(t, inRestore.Controls.PSPStale)
}

func TestPreserveRestoredLifecycle(t *testing.T) {
	now := time.Date(2026, 7, 10, 12, 0, 0, 0, time.UTC)
	started := now.Add(-40 * 24 * time.Hour)
	pStart := now.Add(-10 * 24 * time.Hour)
	pEnd := now.Add(-2 * 24 * time.Hour)
	futureEnd := now.Add(20 * 24 * time.Hour)
	endedAt := now.Add(-1 * 24 * time.Hour)
	priceID := uuid.New()
	prodID := uuid.New()
	pspID := uuid.New()
	subID := uuid.New()
	merchantID := uuid.New()
	custID := uuid.New()

	t.Run("provider-billed ended via observation survives freshly stale restored PSP", func(t *testing.T) {
		rs := "sub_stripe_1"
		er := string(models.EndReasonProviderEnded)
		cur := gen.BillingSubscription{
			ID:                    subID,
			MerchantID:            merchantID,
			CustomerID:            custID,
			PspID:                 pspID,
			Rail:                  string(models.RailStripe),
			CollectionPolicy:      string(models.CollectionPolicyProvider),
			RailSubscriptionID:    &rs,
			PriceID:               &priceID,
			ProductID:             prodID,
			Status:                string(models.StatusEnded),
			StartedAt:             &started,
			CurrentPeriodStartsAt: &pStart,
			CurrentPeriodEndsAt:   &pEnd,
			ProviderReadAt:        &endedAt,
			CanceledAt:            &endedAt,
			EndedAt:               &endedAt,
			EndReason:             &er,
			UpdatedAt:             endedAt,
		}
		in := subscriptionderive.Input{
			SubscriptionID:     subID,
			MerchantID:         merchantID,
			CustomerID:         custID,
			PspID:              pspID,
			Rail:               models.RailStripe,
			CollectionPolicy:   models.CollectionPolicyProvider,
			RailSubscriptionID: rs,
			CreatedAt:          started,
			Now:                now,
			Controls: subscriptionderive.MerchantControls{
				PSPStale: true,
			},
			Facts: []subscriptionderive.Fact{
				{
					ID:          uuid.New(),
					Type:        subscriptionderive.FactOpeningAgreement,
					EffectiveAt: started,
					ObservedAt:  started,
					Source:      "provider",
					Opening: &subscriptionderive.OpeningAgreementPayload{
						CollectionPolicy:   models.CollectionPolicyProvider,
						Rail:               models.RailStripe,
						RailSubscriptionID: rs,
						PriceID:            priceID,
						ProductID:          prodID,
						PeriodStart:        &pStart,
						PeriodEnd:          &pEnd,
					},
				},
			},
			Observations: []subscriptionderive.ObservationFact{
				{
					ID:         uuid.New(),
					ObservedAt: endedAt,
					Status:     subscriptionderive.ObsStatusCanceled,
					CanceledAt: &endedAt,
					EndReason:  models.EndReasonProviderEnded,
					Source:     "webhook",
				},
			},
		}

		// Without restore mode, PSPStale holds the terminal observation.
		heldDerived, _ := subscriptionderive.DeriveWithExplanation(in)
		require.Equal(t, models.StatusActive, heldDerived.Status)

		// With restore mode, PSPStale is cleared and derivation converges cleanly with zero diff.
		cfg := resolveReprojectConfig([]ReprojectOption{WithPreserveRestoredState()})
		normalizeReprojectInput(&in, cfg)
		derived, _ := subscriptionderive.DeriveWithExplanation(in)
		preserveRestoredLifecycle(cur, in, &derived)
		require.NoError(t, subscriptionderive.ValidateDerivedInvariants(derived))
		require.Equal(t, models.StatusEnded, derived.Status)
		diff := applyDerivedToModel(cur, derived, now)
		require.False(t, diff.Changed())
	})

	t.Run("ended dunning_exhausted preserved when payment_attempts excluded", func(t *testing.T) {
		er := string(models.EndReasonDunningExhausted)
		cur := gen.BillingSubscription{
			ID:                    subID,
			MerchantID:            merchantID,
			CustomerID:            custID,
			PspID:                 pspID,
			Rail:                  string(models.RailNMI),
			CollectionPolicy:      string(models.CollectionPolicyEngine),
			PriceID:               &priceID,
			ProductID:             prodID,
			Status:                string(models.StatusEnded),
			StartedAt:             &started,
			CurrentPeriodStartsAt: &pStart,
			CurrentPeriodEndsAt:   &pEnd,
			CanceledAt:            &endedAt,
			EndedAt:               &endedAt,
			EndReason:             &er,
			UpdatedAt:             endedAt,
		}
		in := subscriptionderive.Input{
			SubscriptionID:   subID,
			MerchantID:       merchantID,
			CustomerID:       custID,
			PspID:            pspID,
			Rail:             models.RailNMI,
			CollectionPolicy: models.CollectionPolicyEngine,
			CreatedAt:        started,
			Now:              now,
			Facts: []subscriptionderive.Fact{
				{
					ID:          uuid.New(),
					Type:        subscriptionderive.FactOpeningAgreement,
					EffectiveAt: started,
					ObservedAt:  started,
					Source:      "system",
					Opening: &subscriptionderive.OpeningAgreementPayload{
						CollectionPolicy: models.CollectionPolicyEngine,
						Rail:             models.RailNMI,
						PriceID:          priceID,
						ProductID:        prodID,
						PeriodStart:      &pStart,
						PeriodEnd:        &pEnd,
					},
				},
			},
		}

		derived, _ := subscriptionderive.DeriveWithExplanation(in)
		require.Equal(t, models.StatusActive, derived.Status)

		preserveRestoredLifecycle(cur, in, &derived)
		require.NoError(t, subscriptionderive.ValidateDerivedInvariants(derived))
		require.Equal(t, models.StatusEnded, derived.Status)
		require.NotNil(t, derived.EndReason)
		require.Equal(t, models.EndReasonDunningExhausted, *derived.EndReason)
		require.NotNil(t, derived.EndedAt)
		require.True(t, endedAt.Equal(*derived.EndedAt))
		diff := applyDerivedToModel(cur, derived, now)
		require.False(t, diff.Changed())
	})

	t.Run("past_due preserved when payment_attempts excluded and no newer payment", func(t *testing.T) {
		cur := gen.BillingSubscription{
			ID:                    subID,
			MerchantID:            merchantID,
			CustomerID:            custID,
			PspID:                 pspID,
			Rail:                  string(models.RailNMI),
			CollectionPolicy:      string(models.CollectionPolicyEngine),
			PriceID:               &priceID,
			ProductID:             prodID,
			Status:                string(models.StatusPastDue),
			StartedAt:             &started,
			CurrentPeriodStartsAt: &pStart,
			CurrentPeriodEndsAt:   &pEnd,
			UpdatedAt:             pEnd,
		}
		in := subscriptionderive.Input{
			SubscriptionID:   subID,
			MerchantID:       merchantID,
			CustomerID:       custID,
			PspID:            pspID,
			Rail:             models.RailNMI,
			CollectionPolicy: models.CollectionPolicyEngine,
			CreatedAt:        started,
			Now:              now,
			Facts: []subscriptionderive.Fact{
				{
					ID:          uuid.New(),
					Type:        subscriptionderive.FactOpeningAgreement,
					EffectiveAt: started,
					ObservedAt:  started,
					Source:      "system",
					Opening: &subscriptionderive.OpeningAgreementPayload{
						CollectionPolicy: models.CollectionPolicyEngine,
						Rail:             models.RailNMI,
						PriceID:          priceID,
						ProductID:        prodID,
						PeriodStart:      &pStart,
						PeriodEnd:        &pEnd,
					},
				},
			},
		}

		derived, _ := subscriptionderive.DeriveWithExplanation(in)
		require.Equal(t, models.StatusActive, derived.Status)

		preserveRestoredLifecycle(cur, in, &derived)
		require.NoError(t, subscriptionderive.ValidateDerivedInvariants(derived))
		require.Equal(t, models.StatusPastDue, derived.Status)
		diff := applyDerivedToModel(cur, derived, now)
		require.False(t, diff.Changed())
	})

	t.Run("past_due recovers to active when newer paid period exists", func(t *testing.T) {
		cur := gen.BillingSubscription{
			ID:                    subID,
			MerchantID:            merchantID,
			CustomerID:            custID,
			PspID:                 pspID,
			Rail:                  string(models.RailNMI),
			CollectionPolicy:      string(models.CollectionPolicyEngine),
			PriceID:               &priceID,
			ProductID:             prodID,
			Status:                string(models.StatusPastDue),
			StartedAt:             &started,
			CurrentPeriodStartsAt: &pStart,
			CurrentPeriodEndsAt:   &pEnd,
			UpdatedAt:             pEnd,
		}
		derived := subscriptionderive.DerivedSubscription{
			SubscriptionID:        subID,
			MerchantID:            merchantID,
			CustomerID:            custID,
			PspID:                 pspID,
			Rail:                  models.RailNMI,
			CollectionPolicy:      models.CollectionPolicyEngine,
			PriceID:               priceID,
			ProductID:             prodID,
			Status:                models.StatusActive,
			StartedAt:             &started,
			CurrentPeriodStartsAt: &pEnd,
			CurrentPeriodEndsAt:   &futureEnd,
		}
		preserveRestoredLifecycle(cur, subscriptionderive.Input{Now: now}, &derived)
		require.NoError(t, subscriptionderive.ValidateDerivedInvariants(derived))
		require.Equal(t, models.StatusActive, derived.Status)
	})
}

func TestActiveSubscriptionIDsAndAccumulateReprojectSummary(t *testing.T) {
	now := time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC)
	id1 := uuid.New()
	id2 := uuid.New()
	id3 := uuid.New()

	ids := activeSubscriptionIDs([]gen.BillingSubscription{
		{ID: id1},
		{ID: id2, DeletedAt: &now},
		{ID: id3},
	})
	require.Equal(t, []uuid.UUID{id1, id3}, ids)

	summary := &ReprojectMerchantSummary{}
	accumulateReprojectSummary(summary, []ReprojectResult{
		{SubscriptionID: id1, Changed: true, Actions: ReconcileActionsResult{Enqueued: 2, Superseded: 1}},
		{SubscriptionID: id2, InvariantErr: errors.New("bad invariant"), Changed: true, Actions: ReconcileActionsResult{Enqueued: 5}},
		{SubscriptionID: id3, Changed: false, Actions: ReconcileActionsResult{Superseded: 3}},
	})
	require.Equal(t, 3, summary.Checked)
	require.Equal(t, 1, summary.Changed)
	require.Equal(t, 1, summary.InvariantErrors)
	require.Equal(t, 2, summary.ActionsEnqueued)
	require.Equal(t, 4, summary.ActionsSuperseded)
}

func TestShouldQueueVerification(t *testing.T) {
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	periodEnd := now.Add(30 * 24 * time.Hour)
	railSubID := "ccbill-sub-1"

	baseRow := gen.BillingSubscription{
		CollectionPolicy:   string(models.CollectionPolicyProvider),
		RailSubscriptionID: &railSubID,
	}

	// Unread import with no paid period still queues verification.
	require.True(t, shouldQueueVerification(baseRow, subscriptionderive.DerivedSubscription{
		Status: models.StatusActive,
		DesiredIntents: []subscriptionderive.DesiredIntent{
			{Kind: subscriptionderive.IntentPSPReadProbe, Reason: "unread_import"},
		},
	}))

	// Unread import that already has a paid period and no UnverifiedRisk must NOT re-queue 'unverified'.
	paidRow := baseRow
	paidRow.CurrentPeriodEndsAt = &periodEnd
	require.False(t, shouldQueueVerification(paidRow, subscriptionderive.DerivedSubscription{
		Status:              models.StatusActive,
		CurrentPeriodEndsAt: &periodEnd,
		DesiredIntents: []subscriptionderive.DesiredIntent{
			{Kind: subscriptionderive.IntentPSPReadProbe, Reason: "unread_import"},
		},
	}))

	// Explicit UnverifiedRisk always queues verification even when paid through.
	require.True(t, shouldQueueVerification(paidRow, subscriptionderive.DerivedSubscription{
		Status:              models.StatusPastDue,
		CurrentPeriodEndsAt: &periodEnd,
		UnverifiedRisk:      true,
	}))

	// Engine subscriptions never queue provider verification.
	engineRow := baseRow
	engineRow.CollectionPolicy = string(models.CollectionPolicyEngine)
	require.False(t, shouldQueueVerification(engineRow, subscriptionderive.DerivedSubscription{
		Status:         models.StatusActive,
		UnverifiedRisk: true,
	}))
}

func TestReprojectMerchantSummary_FieldCounts(t *testing.T) {
	now := time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC)
	started := now.Add(-30 * 24 * time.Hour)
	pStart := now.Add(-5 * 24 * time.Hour)
	pEnd := now.Add(25 * 24 * time.Hour)
	priceID := uuid.New()
	newPriceID := uuid.New()
	prodID := uuid.New()
	pspID := uuid.New()
	subID := uuid.New()
	merchantID := uuid.New()
	custID := uuid.New()

	base := gen.BillingSubscription{
		ID:                    subID,
		MerchantID:            merchantID,
		CustomerID:            custID,
		PspID:                 pspID,
		Rail:                  string(models.RailNMI),
		CollectionPolicy:      string(models.CollectionPolicyNMISchedule),
		PriceID:               &priceID,
		ProductID:             prodID,
		Status:                string(models.StatusActive),
		StartedAt:             &started,
		CurrentPeriodStartsAt: &pStart,
		CurrentPeriodEndsAt:   &pEnd,
	}
	baseDerived := subscriptionderive.DerivedSubscription{
		SubscriptionID:        subID,
		MerchantID:            merchantID,
		CustomerID:            custID,
		PspID:                 pspID,
		Rail:                  models.RailNMI,
		CollectionPolicy:      models.CollectionPolicyNMISchedule,
		PriceID:               priceID,
		ProductID:             prodID,
		Status:                models.StatusActive,
		StartedAt:             &started,
		CurrentPeriodStartsAt: &pStart,
		CurrentPeriodEndsAt:   &pEnd,
	}

	// Identical row has empty ChangedFields and omits field_counts from JSON.
	noDiff := applyDerivedToModel(base, baseDerived, now)
	require.False(t, noDiff.Changed())
	require.Empty(t, noDiff.ChangedFields)

	emptySummary := &ReprojectMerchantSummary{MerchantID: merchantID, CheckedAt: now, DryRun: true}
	accumulateReprojectSummary(emptySummary, []ReprojectResult{{SubscriptionID: subID, Changed: false}})
	rawEmpty, err := json.Marshal(emptySummary)
	require.NoError(t, err)
	require.NotContains(t, string(rawEmpty), "field_counts")

	// Exercise all 11 diagnostic categories.
	d1 := baseDerived
	er := models.EndReasonUser
	newStart := started.Add(-24 * time.Hour)
	nextEnd := pEnd.Add(30 * 24 * time.Hour)
	d1.Status = models.StatusEnded
	d1.EndReason = &er
	d1.StartedAt = &newStart
	d1.CurrentPeriodEndsAt = &nextEnd
	d1.CanceledAt = &now
	d1.EndedAt = &now
	d1.ProviderAccessDefaultSnapshot = true
	d1.ProviderReadAt = &now
	d1.ProviderTerms = &models.ProviderTerms{
		Source:   "provider_record",
		PriceID:  priceID,
		Amount:   1999,
		Currency: "USD",
		Months:   1,
	}
	d1.Pending = &models.ScheduledChange{
		FromPriceID: priceID,
		PriceID:     newPriceID,
		EffectiveAt: pEnd,
		CreatedAt:   now,
	}
	d1.CollectionPolicy = models.CollectionPolicyEngine
	d1.Quantity = intPtr(2)

	diff1 := applyDerivedToModel(base, d1, now)
	require.True(t, diff1.Changed())
	require.ElementsMatch(t, []string{
		"status",
		"period",
		"started_at",
		"canceled_at",
		"ended_at",
		"access_snapshot",
		"provider_read_at",
		"terms",
		"pending",
		"takeover",
		"other",
	}, diff1.ChangedFields)

	// A second subscription with only access_snapshot diff increments access_snapshot to 2.
	d2 := baseDerived
	d2.ProviderAccessDefaultSnapshot = true
	diff2 := applyDerivedToModel(base, d2, now)
	require.Equal(t, []string{"access_snapshot"}, diff2.ChangedFields)

	summary := &ReprojectMerchantSummary{MerchantID: merchantID, CheckedAt: now, DryRun: true}
	accumulateReprojectSummary(summary, []ReprojectResult{
		{SubscriptionID: subID, Changed: diff1.Changed(), ChangedFields: diff1.ChangedFields},
		{SubscriptionID: uuid.New(), Changed: diff2.Changed(), ChangedFields: diff2.ChangedFields},
		{SubscriptionID: uuid.New(), InvariantErr: errors.New("bad"), Changed: true, ChangedFields: []string{"status"}},
	})
	require.Equal(t, 3, summary.Checked)
	require.Equal(t, 2, summary.Changed)
	require.Equal(t, 1, summary.InvariantErrors)
	require.Equal(t, map[string]int{
		"status":           1,
		"period":           1,
		"started_at":       1,
		"canceled_at":      1,
		"ended_at":         1,
		"access_snapshot":  2,
		"provider_read_at": 1,
		"terms":            1,
		"pending":          1,
		"takeover":         1,
		"other":            1,
	}, summary.FieldCounts)

	raw, err := json.Marshal(summary)
	require.NoError(t, err)
	require.Contains(t, string(raw), `"field_counts"`)
}
