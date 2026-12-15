package reconcile

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/modules/collection"
	"github.com/open-rails/openrails/internal/subscriptionderive"
)

func TestDerivePausedScheduleReconciliation(t *testing.T) {
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	day := 24 * time.Hour
	rollingNext := now.Add(90 * day)
	priorSale := now.Add(-60 * day)
	recentSale := now.Add(-10 * day)
	priorDecline := now.Add(-10 * day)

	pausedObs := func(hasTxnCov bool, windowSince *time.Time) subscriptionderive.ObservationFact {
		return subscriptionderive.ObservationFact{
			ID:                     uuid.New(),
			ObservedAt:             now,
			Status:                 subscriptionderive.ObsStatusActive,
			Paused:                 true,
			NextBillingAt:          &rollingNext,
			IntervalDays:           30,
			ExhaustiveRoster:       true,
			HasTransactionCoverage: hasTxnCov,
			TransactionWindowSince: windowSince,
			RailSubscriptionID:     "sub_paused",
		}
	}

	baseNMI := func(periodStart, periodEnd *time.Time) subscriptionderive.Input {
		created := now.Add(-90 * day)
		return subscriptionderive.Input{
			SubscriptionID:     uuid.New(),
			CustomerID:         uuid.New(),
			Rail:               models.RailNMI,
			CollectionPolicy:   models.CollectionPolicyNMISchedule,
			RailSubscriptionID: "sub_paused",
			CreatedAt:          created,
			Now:                now,
			Policy:             collection.DefaultPolicy,
			PriceCadence:       subscriptionderive.PriceCadence{CycleHours: 720},
			Controls:           subscriptionderive.MerchantControls{EvidenceFloor: now.Add(-day)},
			Facts: []subscriptionderive.Fact{
				{
					ID:          uuid.New(),
					Type:        subscriptionderive.FactOpeningAgreement,
					EffectiveAt: created,
					Opening: &subscriptionderive.OpeningAgreementPayload{
						CollectionPolicy:   models.CollectionPolicyNMISchedule,
						Rail:               models.RailNMI,
						RailSubscriptionID: "sub_paused",
						PeriodStart:        periodStart,
						PeriodEnd:          periodEnd,
					},
				},
				{
					ID:           uuid.New(),
					Type:         subscriptionderive.FactProviderReadSettled,
					EffectiveAt:  now,
					ProviderRead: &subscriptionderive.ProviderReadPayload{ReadAt: now, StartedAt: &created},
				},
			},
		}
	}

	t.Run("past_due_awaiting_method_paused_schedule_stays_untouched", func(t *testing.T) {
		start := now.Add(-40 * day)
		end := now.Add(-10 * day)
		in := baseNMI(&start, &end)
		in.Observations = []subscriptionderive.ObservationFact{pausedObs(true, nil)}
		in.Attempts = []subscriptionderive.AttemptFact{{
			ID: uuid.New(), TransactionID: "t_declined", AttemptedAt: priorDecline,
			Kind: "rebill", Outcome: "declined", Rail: "nmi", FailureCode: "223", FailureText: "Expired card",
		}}
		got := subscriptionderive.Derive(in)
		require.Equal(t, models.StatusPastDue, got.Status, "OpenRails dunning pause must stay untouched")
		require.NotNil(t, got.DunningState)
		require.Equal(t, models.DunningStateAwaitingMethod, *got.DunningState)
		require.False(t, got.CancelAtPeriodEnd)
	})

	t.Run("advised_card_paused_schedule_waits_then_enters_awaiting_method", func(t *testing.T) {
		start := now.Add(-15 * day)
		futureEnd := now.Add(15 * day)
		inBefore := baseNMI(&start, &futureEnd)
		inBefore.Observations = []subscriptionderive.ObservationFact{pausedObs(true, nil)}
		inBefore.Facts = append(inBefore.Facts, subscriptionderive.Fact{
			ID: uuid.New(), Type: subscriptionderive.FactCardAdviceObserved, EffectiveAt: start.Add(day),
			CardAdvice: &subscriptionderive.CardAdvicePayload{Reason: billing.DeclineInvalidAccount},
		})
		gotBefore := subscriptionderive.Derive(inBefore)
		require.Equal(t, models.StatusActive, gotBefore.Status)
		require.False(t, gotBefore.CancelAtPeriodEnd)

		pastStart := now.Add(-32 * day)
		pastEnd := now.Add(-2 * day)
		inAfter := baseNMI(&pastStart, &pastEnd)
		inAfter.Observations = []subscriptionderive.ObservationFact{pausedObs(true, nil)}
		inAfter.Facts = append(inAfter.Facts, subscriptionderive.Fact{
			ID: uuid.New(), Type: subscriptionderive.FactCardAdviceObserved, EffectiveAt: pastStart.Add(day),
			CardAdvice: &subscriptionderive.CardAdvicePayload{Reason: billing.DeclineInvalidAccount},
		})
		gotAfter := subscriptionderive.Derive(inAfter)
		require.Equal(t, models.StatusPastDue, gotAfter.Status, "advised card past rebill deadline must enter awaiting_method, not cancel")
		require.NotNil(t, gotAfter.DunningState)
		require.Equal(t, models.DunningStateAwaitingMethod, *gotAfter.DunningState)
	})

	t.Run("externally_paused_undated_with_paid_through_gt_now_schedules_period_end_cancel", func(t *testing.T) {
		in := baseNMI(nil, nil)
		in.Observations = []subscriptionderive.ObservationFact{pausedObs(true, nil)}
		in.Payments = []subscriptionderive.PaymentFact{{
			ID: uuid.New(), TransactionID: "t_recent", OccurredAt: recentSale, AmountCents: 2300, Currency: "USD", Succeeded: true,
		}}
		got := subscriptionderive.Derive(in)
		require.Equal(t, models.StatusActive, got.Status)
		require.True(t, got.CancelAtPeriodEnd)
		require.NotNil(t, got.EndReason)
		require.Equal(t, models.EndReasonProviderEnded, *got.EndReason)
		require.NotNil(t, got.CurrentPeriodStartsAt)
		require.True(t, got.CurrentPeriodStartsAt.Equal(recentSale))
		wantPaidThrough := recentSale.Add(30 * day)
		require.NotNil(t, got.CurrentPeriodEndsAt)
		require.True(t, got.CurrentPeriodEndsAt.Equal(wantPaidThrough), "must use paid_through %v, not rolling next_billing_at %v (got %v)", wantPaidThrough, rollingNext, got.CurrentPeriodEndsAt)
	})

	t.Run("externally_paused_dated_with_future_period_end_keeps_local_paid_through", func(t *testing.T) {
		start := now.Add(-15 * day)
		end := now.Add(15 * day)
		in := baseNMI(&start, &end)
		in.Observations = []subscriptionderive.ObservationFact{pausedObs(true, nil)}
		got := subscriptionderive.Derive(in)
		require.Equal(t, models.StatusActive, got.Status)
		require.True(t, got.CancelAtPeriodEnd)
		require.NotNil(t, got.CurrentPeriodEndsAt)
		require.True(t, got.CurrentPeriodEndsAt.Equal(end), "must keep local paid_through %v, never rolling %v", end, rollingNext)
	})

	t.Run("a_card_swap_readback_keeps_a_paused_schedule_eligible_to_resume", func(t *testing.T) {
		// A paid weekly schedule pauses at NMI before its first renewal. It
		// has no failed attempts or open dunning case for the swap to wake.
		start := now.Add(-day)
		end := start.Add(7 * day)
		in := baseNMI(&start, &end)
		in.PriceCadence = subscriptionderive.PriceCadence{CycleHours: 7 * 24}
		readback := pausedObs(false, nil)
		readback.ID = uuid.MustParse("00000000-0000-0000-0000-000000000001")
		readback.Source = "action"
		readback.IntervalDays = 7
		readback.ExhaustiveRoster = false
		readback.NextBillingAt = nil
		in.Observations = []subscriptionderive.ObservationFact{readback}
		newCard := uuid.New()
		in.Now = now.Add(time.Microsecond)
		in.Facts = append(in.Facts, subscriptionderive.Fact{
			ID: uuid.New(), Type: subscriptionderive.FactPaymentMethodUpdated, EffectiveAt: in.Now,
			PaymentMethod: &subscriptionderive.PaymentMethodPayload{
				PaymentMethodID: &newCard, Replaced: true, ScheduleReadbackID: readback.ID,
			},
		})

		got := subscriptionderive.Derive(in)
		require.Equal(t, models.StatusActive, got.Status)
		require.False(t, got.CancelAtPeriodEnd)
		require.Nil(t, got.Dunning)
		require.NoError(t, subscriptionderive.ValidateDerivedInvariants(got))
		require.Len(t, got.DesiredIntents, 1)
		require.Equal(t, subscriptionderive.IntentNMISchedulePause, got.DesiredIntents[0].Kind)
		require.False(t, got.DesiredIntents[0].Pause)

		for _, source := range []string{"webhook", "probe", "action"} {
			other := readback
			other.ID = uuid.MustParse("00000000-0000-0000-0000-000000000002")
			other.Source = source
			in.Observations = []subscriptionderive.ObservationFact{readback, other}
			got := subscriptionderive.Derive(in)
			require.Equal(t, models.StatusActive, got.Status, source)
			require.True(t, got.CancelAtPeriodEnd, source)
			require.NotNil(t, got.EndReason, source)
			require.Equal(t, models.EndReasonProviderEnded, *got.EndReason, source)
			require.Len(t, got.DesiredIntents, 1, source)
			require.Equal(t, subscriptionderive.IntentProviderCancel, got.DesiredIntents[0].Kind, source)
		}
	})

	t.Run("externally_paused_already_cancel_at_period_end_waits_for_period_end", func(t *testing.T) {
		start := now.Add(-15 * day)
		end := now.Add(15 * day)
		cAt := now.Add(-5 * day)
		in := baseNMI(&start, &end)
		in.Facts = append(in.Facts, subscriptionderive.Fact{
			ID: uuid.New(), Type: subscriptionderive.FactCancelRequested, EffectiveAt: cAt,
			Cancel: &subscriptionderive.CancelRequestPayload{Reason: models.EndReasonUser, Immediate: false, CanceledAt: &cAt},
		})
		in.Observations = []subscriptionderive.ObservationFact{pausedObs(true, nil)}
		got := subscriptionderive.Derive(in)
		require.Equal(t, models.StatusActive, got.Status)
		require.True(t, got.CancelAtPeriodEnd)
		require.NotNil(t, got.CanceledAt)
		require.True(t, got.CanceledAt.Equal(cAt))
	})

	t.Run("externally_paused_undated_with_paid_through_lte_now_ends", func(t *testing.T) {
		in := baseNMI(nil, nil)
		in.Observations = []subscriptionderive.ObservationFact{pausedObs(true, nil)}
		in.Payments = []subscriptionderive.PaymentFact{{
			ID: uuid.New(), TransactionID: "t_approved", OccurredAt: priorSale, AmountCents: 2300, Currency: "USD", Succeeded: true,
		}}
		got := subscriptionderive.Derive(in)
		require.Equal(t, models.StatusEnded, got.Status)
		require.NotNil(t, got.EndReason)
		require.Equal(t, models.EndReasonProviderEnded, *got.EndReason)
		require.NotNil(t, got.EndedAt)
		require.True(t, got.EndedAt.Equal(priorSale.Add(30*day)))
	})

	t.Run("externally_paused_with_old_sale_and_decline_ends_without_dunning_or_resume", func(t *testing.T) {
		in := baseNMI(nil, nil)
		in.Observations = []subscriptionderive.ObservationFact{pausedObs(true, nil)}
		in.Payments = []subscriptionderive.PaymentFact{{
			ID: uuid.New(), TransactionID: "t_approved", OccurredAt: priorSale, AmountCents: 2300, Currency: "USD", Succeeded: true,
		}}
		in.Attempts = []subscriptionderive.AttemptFact{{
			ID: uuid.New(), TransactionID: "t_declined", AttemptedAt: priorDecline, Kind: "rebill", Outcome: "declined", Rail: "nmi", FailureCode: "200",
		}}
		got := subscriptionderive.Derive(in)
		require.Equal(t, models.StatusEnded, got.Status)
		require.NotNil(t, got.EndedAt)
		require.True(t, got.EndedAt.Equal(priorSale.Add(30*day)))
	})

	t.Run("externally_paused_dated_past_period_end_ends", func(t *testing.T) {
		start := now.Add(-40 * day)
		end := now.Add(-10 * day)
		in := baseNMI(&start, &end)
		in.Observations = []subscriptionderive.ObservationFact{pausedObs(true, nil)}
		got := subscriptionderive.Derive(in)
		require.Equal(t, models.StatusEnded, got.Status)
		require.NotNil(t, got.EndedAt)
		require.True(t, got.EndedAt.Equal(end))
	})

	t.Run("externally_paused_never_paid_with_txn_coverage_ends", func(t *testing.T) {
		in := baseNMI(nil, nil)
		in.Observations = []subscriptionderive.ObservationFact{pausedObs(true, nil)}
		got := subscriptionderive.Derive(in)
		require.Equal(t, models.StatusEnded, got.Status)
		require.NotNil(t, got.EndReason)
		require.Equal(t, models.EndReasonProviderEnded, *got.EndReason)
	})

	t.Run("externally_paused_refunded_recent_sale_does_not_keep_paid_time", func(t *testing.T) {
		in := baseNMI(nil, nil)
		in.Observations = []subscriptionderive.ObservationFact{pausedObs(true, nil)}
		in.Payments = []subscriptionderive.PaymentFact{{
			ID: uuid.New(), TransactionID: "t_sale", OccurredAt: recentSale, AmountCents: 2300, Currency: "USD", Succeeded: true, Reversed: true,
		}}
		got := subscriptionderive.Derive(in)
		require.Equal(t, models.StatusEnded, got.Status)
		require.False(t, got.CancelAtPeriodEnd)
	})

	t.Run("externally_paused_without_txn_coverage_waits_for_history_or_verify", func(t *testing.T) {
		inNoCov := baseNMI(nil, nil)
		inNoCov.Observations = []subscriptionderive.ObservationFact{pausedObs(false, nil)}
		gotNoCov := subscriptionderive.Derive(inNoCov)
		require.Equal(t, models.StatusActive, gotNoCov.Status)
		require.True(t, gotNoCov.UnverifiedRisk)

		narrowSince := now.Add(-day)
		inNarrow := baseNMI(nil, nil)
		inNarrow.Observations = []subscriptionderive.ObservationFact{pausedObs(true, &narrowSince)}
		gotNarrow := subscriptionderive.Derive(inNarrow)
		require.Equal(t, models.StatusActive, gotNarrow.Status, "24h window cannot rule out a 30d paid period")
		require.True(t, gotNarrow.UnverifiedRisk)

		wideSince := now.Add(-35 * day)
		inWide := baseNMI(nil, nil)
		inWide.Observations = []subscriptionderive.ObservationFact{pausedObs(true, &wideSince)}
		gotWide := subscriptionderive.Derive(inWide)
		require.Equal(t, models.StatusEnded, gotWide.Status, "35d window covers full 30d cycle")
	})

	t.Run("stripe_paused_schedule_stays_paused_untouched", func(t *testing.T) {
		created := now.Add(-30 * day)
		in := subscriptionderive.Input{
			SubscriptionID:     uuid.New(),
			CustomerID:         uuid.New(),
			Rail:               models.RailStripe,
			CollectionPolicy:   models.CollectionPolicyProvider,
			RailSubscriptionID: "sub_stripe_paused",
			CreatedAt:          created,
			Now:                now,
			Policy:             collection.DefaultPolicy,
			Facts: []subscriptionderive.Fact{{
				ID: uuid.New(), Type: subscriptionderive.FactOpeningAgreement, EffectiveAt: created,
				Opening: &subscriptionderive.OpeningAgreementPayload{
					CollectionPolicy: models.CollectionPolicyProvider, Rail: models.RailStripe, RailSubscriptionID: "sub_stripe_paused",
				},
			}},
			Observations: []subscriptionderive.ObservationFact{{
				ID: uuid.New(), ObservedAt: now, Status: subscriptionderive.ObsStatusActive, Paused: true, ExhaustiveRoster: true, HasTransactionCoverage: true, RailSubscriptionID: "sub_stripe_paused",
			}},
		}
		got := subscriptionderive.Derive(in)
		require.Equal(t, models.StatusActive, got.Status)
		require.False(t, got.CancelAtPeriodEnd)
	})
}
