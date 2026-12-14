package subscriptionderive

import (
	"encoding/json"
	"math/rand"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/causalgraph"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/decline"
	"github.com/open-rails/openrails/internal/modules/collection"
)

func tPtr(t time.Time) *time.Time                { u := t.UTC(); return &u }
func iPtr(v int) *int                            { return &v }
func uPtr(id uuid.UUID) *uuid.UUID               { return &id }
func erPtr(r models.EndReason) *models.EndReason { return &r }

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	require.NoError(t, err)
	return b
}

func fixedUUID(seed byte) uuid.UUID {
	var id uuid.UUID
	for i := range id {
		id[i] = seed + byte(i)
	}
	id[6] = (id[6] & 0x0f) | 0x40
	id[8] = (id[8] & 0x3f) | 0x80
	return id
}

func baseInput(policy models.CollectionPolicy, rail models.Rail, now time.Time) Input {
	railSubID := "sub_123"
	if policy == models.CollectionPolicyEngine && rail != models.RailSolana {
		railSubID = ""
	}
	return Input{
		SubscriptionID:     fixedUUID(1),
		MerchantID:         fixedUUID(2),
		CustomerID:         fixedUUID(3),
		PspID:              fixedUUID(4),
		Rail:               rail,
		CollectionPolicy:   policy,
		RailSubscriptionID: railSubID,
		CreatedAt:          now.Add(-60 * 24 * time.Hour),
		Now:                now,
		Policy:             collection.DefaultPolicy,
		PriceCadence: PriceCadence{
			PriceID:     fixedUUID(10),
			ProductID:   fixedUUID(11),
			CycleHours:  30 * 24,
			CycleMonths: 0,
		},
		Controls: MerchantControls{
			TerminalCancelsArmed: true,
		},
	}
}

// TestNMIPrematureNextBillingRegressionAll6Permutations verifies the exact
// 7d488a4e6d regression: NMI started Nov 13, paid Nov 13, declined Dec 13, and
// NMI bumped next_billing_at to Jan 12. All 3! = 6 arrival permutations and
// arbitrary ObservedAt shifts must produce byte-identical output.
func TestNMIPrematureNextBillingRegressionAll6Permutations(t *testing.T) {
	nov13 := time.Date(2026, 11, 13, 12, 0, 0, 0, time.UTC)
	dec13 := nov13.Add(30 * 24 * time.Hour)
	jan12 := dec13.Add(30 * 24 * time.Hour)
	now := dec13.Add(2 * time.Hour)

	payment := PaymentFact{
		ID:            fixedUUID(20),
		TransactionID: "nmi_tx_nov13",
		OccurredAt:    nov13,
		AmountCents:   1999,
		Currency:      "USD",
		Succeeded:     true,
	}
	scheduleObs := ObservationFact{
		ID:            fixedUUID(21),
		ObservedAt:    dec13.Add(10 * time.Minute),
		Status:        ObsStatusActive,
		StartedAt:     tPtr(nov13),
		NextBillingAt: tPtr(jan12),
		IntervalDays:  30,
		Source:        "nmi_query",
	}
	declineAtt := AttemptFact{
		ID:          fixedUUID(22),
		AttemptedAt: dec13.Add(5 * time.Minute),
		Kind:        "charge",
		Outcome:     "declined",
		Rail:        string(models.RailNMI),
		FailureCode: "200",
	}

	// All 6 permutations of adding {Payment, ScheduleObs, DeclineAttempt}
	// plus shifting Fact.ObservedAt on an unrelated fact to verify zero dependence.
	perms := [][]string{
		{"P", "O", "D"},
		{"P", "D", "O"},
		{"O", "P", "D"},
		{"O", "D", "P"},
		{"D", "P", "O"},
		{"D", "O", "P"},
	}

	var baselineBytes []byte
	var baseline DerivedSubscription

	for idx, perm := range perms {
		in := baseInput(models.CollectionPolicyNMISchedule, models.RailNMI, now)
		in.Facts = []Fact{
			{
				ID:          fixedUUID(30),
				Type:        FactScheduleBound,
				EffectiveAt: nov13,
				ObservedAt:  nov13.Add(time.Duration(idx+1) * time.Hour),
				ScheduleBound: &ScheduleBoundPayload{
					RailSubscriptionID: "nmi_sched_7d48",
					PspID:              in.PspID,
				},
			},
		}
		for _, item := range perm {
			switch item {
			case "P":
				in.Payments = append(in.Payments, payment)
			case "O":
				in.Observations = append(in.Observations, scheduleObs)
			case "D":
				in.Attempts = append(in.Attempts, declineAtt)
			}
		}

		got := Derive(in)
		require.NoError(t, ValidateDerivedInvariants(got), "perm %v", perm)
		require.Equal(t, models.StatusPastDue, got.Status, "perm %v", perm)
		require.NotNil(t, got.DunningState)
		require.Equal(t, models.DunningStateRetrying, *got.DunningState)
		require.NotNil(t, got.CurrentPeriodStartsAt)
		require.True(t, got.CurrentPeriodStartsAt.Equal(nov13), "expected start Nov 13, got %v", got.CurrentPeriodStartsAt)
		require.NotNil(t, got.CurrentPeriodEndsAt)
		require.True(t, got.CurrentPeriodEndsAt.Equal(dec13), "expected end Dec 13, got %v", got.CurrentPeriodEndsAt)
		require.NotNil(t, got.UnpaidCycleDue)
		require.True(t, got.UnpaidCycleDue.Equal(dec13))
		require.NotNil(t, got.Dunning)
		require.Equal(t, 1, got.Dunning.Declines)
		require.True(t, hasIntentKind(got.DesiredIntents, IntentManualRebill))

		b := mustJSON(t, got)
		if idx == 0 {
			baselineBytes = b
			baseline = got
		} else {
			require.Equal(t, string(baselineBytes), string(b), "perm %v differed from baseline", perm)
			require.Equal(t, baseline, got) //openrails:testequal all timestamps are UTC literals from fixed fixtures
		}
	}
}

func TestNMINeverPaidDelayedStartDecline(t *testing.T) {
	dec13 := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)
	jan12 := dec13.Add(30 * 24 * time.Hour)
	now := dec13.Add(3 * time.Hour)

	in := baseInput(models.CollectionPolicyNMISchedule, models.RailNMI, now)
	in.Observations = []ObservationFact{
		{
			ID:            fixedUUID(40),
			ObservedAt:    dec13.Add(1 * time.Hour),
			Status:        ObsStatusActive,
			StartedAt:     tPtr(dec13),
			NextBillingAt: tPtr(jan12),
			IntervalDays:  30,
			Source:        "nmi_query",
		},
	}
	in.Attempts = []AttemptFact{
		{
			ID:             fixedUUID(41),
			AttemptedAt:    dec13.Add(5 * time.Minute),
			Kind:           "charge",
			Outcome:        "declined",
			Rail:           string(models.RailNMI),
			FailureCode:    "200",
			PeriodStartsAt: tPtr(dec13),
			PeriodEndsAt:   tPtr(jan12),
		},
	}

	got := Derive(in)
	require.NoError(t, ValidateDerivedInvariants(got))
	require.Equal(t, models.StatusPastDue, got.Status)
	require.Nil(t, got.CurrentPeriodStartsAt)
	require.NotNil(t, got.CurrentPeriodEndsAt)
	require.True(t, got.CurrentPeriodEndsAt.Equal(dec13))
	require.NotNil(t, got.DunningState)
	require.Equal(t, models.DunningStateRetrying, *got.DunningState)
}

func TestNMIDelayedStartBeforeFirstBillAndLongCycle(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	startDate := time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)

	t.Run("delayed_start_zero_payments_zero_declines", func(t *testing.T) {
		in := baseInput(models.CollectionPolicyNMISchedule, models.RailNMI, now)
		in.Observations = []ObservationFact{
			{
				ID:            fixedUUID(42),
				ObservedAt:    now,
				Status:        ObsStatusActive,
				StartedAt:     tPtr(startDate),
				NextBillingAt: tPtr(startDate),
				IntervalDays:  30,
				Source:        "nmi_query",
			},
		}
		got := Derive(in)
		require.NoError(t, ValidateDerivedInvariants(got))
		require.Equal(t, models.StatusActive, got.Status)
		require.NotNil(t, got.CurrentPeriodEndsAt)
		require.True(t, got.CurrentPeriodEndsAt.Equal(startDate))
	})

	t.Run("long_cycle_with_history_cursor_covered", func(t *testing.T) {
		next := time.Date(2027, 6, 1, 0, 0, 0, 0, time.UTC)
		cycleStart := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
		in := baseInput(models.CollectionPolicyNMISchedule, models.RailNMI, now)
		in.PriceCadence = PriceCadence{PriceID: fixedUUID(10), ProductID: fixedUUID(11), CycleMonths: 12}
		in.Controls.HistoryCursor = tPtr(cycleStart.Add(-24 * time.Hour))
		in.Observations = []ObservationFact{
			{
				ID:             fixedUUID(43),
				ObservedAt:     now,
				Status:         ObsStatusActive,
				NextBillingAt:  tPtr(next),
				IntervalMonths: 12,
				Source:         "nmi_query",
			},
		}
		got := Derive(in)
		require.NoError(t, ValidateDerivedInvariants(got))
		require.Equal(t, models.StatusActive, got.Status)
		require.NotNil(t, got.CurrentPeriodStartsAt)
		require.True(t, got.CurrentPeriodStartsAt.Equal(cycleStart))
		require.NotNil(t, got.CurrentPeriodEndsAt)
		require.True(t, got.CurrentPeriodEndsAt.Equal(next))
	})

	t.Run("next_billing_at_alone_never_grants_paid_span", func(t *testing.T) {
		in := baseInput(models.CollectionPolicyNMISchedule, models.RailNMI, now)
		in.Observations = []ObservationFact{
			{
				ID:            fixedUUID(44),
				ObservedAt:    now,
				Status:        ObsStatusActive,
				StartedAt:     tPtr(now.Add(-15 * 24 * time.Hour)),
				NextBillingAt: tPtr(now.Add(15 * 24 * time.Hour)),
				IntervalDays:  30,
				Source:        "nmi_query",
			},
		}
		got := Derive(in)
		require.NoError(t, ValidateDerivedInvariants(got))
		require.Nil(t, got.CurrentPeriodEndsAt, "NMI next_billing_at alone must never create a PaidSpan")
	})
}

func TestNMI6MonthResumeCutoffAnd72hCutoff(t *testing.T) {
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)

	t.Run("six_month_resume_cutoff_ends_unpaid", func(t *testing.T) {
		oldPaid := time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC)
		oldDue := oldPaid.Add(30 * 24 * time.Hour)
		in := baseInput(models.CollectionPolicyNMISchedule, models.RailNMI, now)
		in.Payments = []PaymentFact{
			{ID: fixedUUID(50), TransactionID: "tx_apr", OccurredAt: oldPaid, AmountCents: 1999, Currency: "USD", Succeeded: true},
		}
		in.Attempts = []AttemptFact{
			{ID: fixedUUID(51), AttemptedAt: oldDue.Add(time.Hour), Kind: "charge", Outcome: "declined", Rail: string(models.RailNMI), FailureCode: "200"},
		}
		in.Observations = []ObservationFact{
			{ID: fixedUUID(52), ObservedAt: now, Status: ObsStatusActive, NextBillingAt: tPtr(now.Add(10 * 24 * time.Hour)), IntervalDays: 30},
		}

		got := Derive(in)
		require.NoError(t, ValidateDerivedInvariants(got))
		require.Equal(t, models.StatusEnded, got.Status)
		require.NotNil(t, got.EndReason)
		require.Equal(t, models.EndReasonUnpaidCutoff, *got.EndReason)
		require.True(t, hasIntentKind(got.DesiredIntents, IntentProviderCancel))
	})

	t.Run("within_72h_cutoff_suppresses_manual_rebill_and_waits_provider", func(t *testing.T) {
		nov13 := time.Date(2026, 11, 13, 12, 0, 0, 0, time.UTC)
		dec13 := nov13.Add(30 * 24 * time.Hour)
		jan12 := dec13.Add(30 * 24 * time.Hour)
		nearNext := jan12.Add(-48 * time.Hour)

		in := baseInput(models.CollectionPolicyNMISchedule, models.RailNMI, nearNext)
		in.Payments = []PaymentFact{
			{ID: fixedUUID(53), TransactionID: "tx_nov13", OccurredAt: nov13, AmountCents: 1999, Currency: "USD", Succeeded: true},
		}
		in.Attempts = []AttemptFact{
			{ID: fixedUUID(54), AttemptedAt: dec13.Add(time.Hour), Kind: "charge", Outcome: "declined", Rail: string(models.RailNMI), FailureCode: "200"},
		}
		in.Observations = []ObservationFact{
			{ID: fixedUUID(55), ObservedAt: nearNext, Status: ObsStatusActive, NextBillingAt: tPtr(jan12), IntervalDays: 30},
		}

		got := Derive(in)
		require.NoError(t, ValidateDerivedInvariants(got))
		require.Equal(t, models.StatusPastDue, got.Status)
		require.NotNil(t, got.Dunning)
		require.Equal(t, collection.WaitProvider, got.Dunning.Wait)
		require.Nil(t, got.Dunning.NextAttemptAt)
		require.False(t, hasIntentKind(got.DesiredIntents, IntentManualRebill))
	})

	t.Run("verified_pass_over_returns_active_while_unverified_waits_provider", func(t *testing.T) {
		nov13 := time.Date(2026, 11, 13, 12, 0, 0, 0, time.UTC)
		dec13 := nov13.Add(30 * 24 * time.Hour)
		jan12 := dec13.Add(30 * 24 * time.Hour)
		nearNext := jan12.Add(-24 * time.Hour)

		// Verified: prior cycle paid on Nov 13, single cycle decline on Dec 13.
		inOK := baseInput(models.CollectionPolicyNMISchedule, models.RailNMI, nearNext)
		inOK.Payments = []PaymentFact{
			{ID: fixedUUID(56), TransactionID: "tx_nov13", OccurredAt: nov13, AmountCents: 1999, Currency: "USD", Succeeded: true},
		}
		inOK.Attempts = []AttemptFact{
			{ID: fixedUUID(57), AttemptedAt: dec13.Add(time.Hour), Kind: "charge", Outcome: "declined", Rail: string(models.RailNMI), FailureCode: "200"},
		}
		inOK.Facts = []Fact{
			{ID: fixedUUID(58), Type: FactNMIPassOver, EffectiveAt: nearNext, PassOver: &NMIPassOverPayload{FromDue: dec13, NextBillingAt: jan12}},
		}
		gotOK := Derive(inOK)
		require.NoError(t, ValidateDerivedInvariants(gotOK))
		require.Equal(t, models.StatusActive, gotOK.Status)
		require.True(t, gotOK.CurrentPeriodEndsAt.Equal(jan12))

		// Unverified: never paid prior cycle -> must stay past_due WaitProvider!
		inBad := baseInput(models.CollectionPolicyNMISchedule, models.RailNMI, nearNext)
		inBad.Attempts = []AttemptFact{
			{ID: fixedUUID(59), AttemptedAt: dec13.Add(time.Hour), Kind: "charge", Outcome: "declined", Rail: string(models.RailNMI), FailureCode: "200", PeriodStartsAt: tPtr(dec13)},
		}
		inBad.Facts = []Fact{
			{ID: fixedUUID(60), Type: FactNMIPassOver, EffectiveAt: nearNext, PassOver: &NMIPassOverPayload{FromDue: dec13, NextBillingAt: jan12}},
		}
		gotBad := Derive(inBad)
		require.NoError(t, ValidateDerivedInvariants(gotBad))
		require.Equal(t, models.StatusPastDue, gotBad.Status)
		require.Equal(t, collection.WaitProvider, gotBad.Dunning.Wait)
	})
}

func TestNMIExternalPauseVsAwaitingMethodAndTakeover(t *testing.T) {
	nov13 := time.Date(2026, 11, 13, 12, 0, 0, 0, time.UTC)
	dec13 := nov13.Add(30 * 24 * time.Hour)

	t.Run("external_pause_with_remaining_paid_time", func(t *testing.T) {
		now := nov13.Add(10 * 24 * time.Hour)
		in := baseInput(models.CollectionPolicyNMISchedule, models.RailNMI, now)
		in.Payments = []PaymentFact{
			{ID: fixedUUID(61), TransactionID: "tx_1", OccurredAt: nov13, AmountCents: 1999, Currency: "USD", Succeeded: true},
		}
		in.Observations = []ObservationFact{
			{ID: fixedUUID(62), ObservedAt: now, Status: ObsStatusActive, Paused: true, NextBillingAt: tPtr(dec13), IntervalDays: 30},
		}
		got := Derive(in)
		require.NoError(t, ValidateDerivedInvariants(got))
		require.Equal(t, models.StatusActive, got.Status)
		require.True(t, got.CancelAtPeriodEnd)
		require.Equal(t, models.EndReasonProviderEnded, *got.EndReason)
		require.True(t, hasIntentKind(got.DesiredIntents, IntentProviderCancel))
	})

	t.Run("openrails_awaiting_method_pause_and_resume_on_card_replace", func(t *testing.T) {
		now := dec13.Add(2 * time.Hour)
		in := baseInput(models.CollectionPolicyNMISchedule, models.RailNMI, now)
		in.Payments = []PaymentFact{
			{ID: fixedUUID(63), TransactionID: "tx_1", OccurredAt: nov13, AmountCents: 1999, Currency: "USD", Succeeded: true},
		}
		// NMI code "223" = expired card -> FixPaymentMethod -> awaiting_method.
		in.Attempts = []AttemptFact{
			{ID: fixedUUID(64), AttemptedAt: dec13.Add(10 * time.Minute), Kind: "charge", Outcome: "declined", Rail: string(models.RailNMI), FailureCode: "223"},
		}
		in.Observations = []ObservationFact{
			{ID: fixedUUID(65), ObservedAt: dec13.Add(20 * time.Minute), Status: ObsStatusActive, Paused: false, NextBillingAt: tPtr(dec13.Add(30 * 24 * time.Hour)), IntervalDays: 30},
		}
		got := Derive(in)
		require.NoError(t, ValidateDerivedInvariants(got))
		require.Equal(t, models.StatusPastDue, got.Status)
		require.Equal(t, models.DunningStateAwaitingMethod, *got.DunningState)
		pauseIntent := findIntent(got.DesiredIntents, IntentNMISchedulePause)
		require.NotNil(t, pauseIntent)
		require.True(t, pauseIntent.Pause)

		// Now NMI confirms schedule is paused -> MUST stay awaiting_method (NOT canceled!).
		in.Observations = append(in.Observations, ObservationFact{
			ID: fixedUUID(66), ObservedAt: dec13.Add(1 * time.Hour), Status: ObsStatusActive, Paused: true, NextBillingAt: tPtr(dec13.Add(30 * 24 * time.Hour)), IntervalDays: 30,
		})
		gotPaused := Derive(in)
		require.NoError(t, ValidateDerivedInvariants(gotPaused))
		require.Equal(t, models.StatusPastDue, gotPaused.Status)
		require.Equal(t, models.DunningStateAwaitingMethod, *gotPaused.DunningState)
		require.False(t, gotPaused.CancelAtPeriodEnd)

		// Customer replaces card -> wakes dunning AND emits nmi_schedule_pause(Pause: false)!
		newPM := fixedUUID(67)
		in.Facts = append(in.Facts, Fact{
			ID:            fixedUUID(68),
			Type:          FactPaymentMethodUpdated,
			EffectiveAt:   dec13.Add(90 * time.Minute),
			PaymentMethod: &PaymentMethodPayload{PaymentMethodID: &newPM, Replaced: true},
		})
		gotResumed := Derive(in)
		require.NoError(t, ValidateDerivedInvariants(gotResumed))
		require.Equal(t, models.StatusPastDue, gotResumed.Status)
		require.Equal(t, models.DunningStateRetrying, *gotResumed.DunningState)
		resumeIntent := findIntent(gotResumed.DesiredIntents, IntentNMISchedulePause)
		require.NotNil(t, resumeIntent)
		require.False(t, resumeIntent.Pause)
		require.True(t, hasIntentKind(gotResumed.DesiredIntents, IntentManualRebill))
	})

	t.Run("takeover_completed_moves_to_engine_and_suppresses_old_nmi_dead_obs", func(t *testing.T) {
		now := dec13.Add(time.Hour)
		pm := fixedUUID(69)
		in := baseInput(models.CollectionPolicyNMISchedule, models.RailNMI, now)
		in.RailSubscriptionID = "old_nmi_sched"
		in.Payments = []PaymentFact{
			{ID: fixedUUID(70), TransactionID: "tx_1", OccurredAt: nov13, AmountCents: 1999, Currency: "USD", Succeeded: true},
		}
		in.Facts = []Fact{
			{
				ID:          fixedUUID(71),
				Type:        FactTakeoverCompleted,
				EffectiveAt: nov13.Add(15 * 24 * time.Hour),
				Takeover: &TakeoverPayload{
					OldRailSubscriptionID: "old_nmi_sched",
					NewCollectionPolicy:   models.CollectionPolicyEngine,
					PaymentMethodID:       &pm,
				},
			},
		}
		// Old NMI schedule was deleted during takeover and reports canceled/absent.
		in.Observations = []ObservationFact{
			{ID: fixedUUID(72), ObservedAt: nov13.Add(16 * 24 * time.Hour), Status: ObsStatusCanceled, RailSubscriptionID: "old_nmi_sched", ExhaustiveRoster: true},
		}

		got := Derive(in)
		require.NoError(t, ValidateDerivedInvariants(got))
		require.Equal(t, models.CollectionPolicyEngine, got.CollectionPolicy)
		require.Empty(t, got.RailSubscriptionID)
		require.Equal(t, models.StatusActive, got.Status)
		require.True(t, hasIntentKind(got.DesiredIntents, IntentSubscriptionCollection))
	})
}

func TestEngineLifecycleScenarios(t *testing.T) {
	jan1 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	feb1 := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
	mar1 := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)

	t.Run("checkout_zero_dollar_credit_renewal_upgrade_and_scheduled_change", func(t *testing.T) {
		p1, prod1 := fixedUUID(10), fixedUUID(11)
		p2, prod2 := fixedUUID(12), fixedUUID(13)
		p3, prod3 := fixedUUID(14), fixedUUID(15)
		now := feb1.Add(24 * time.Hour)

		in := baseInput(models.CollectionPolicyEngine, models.RailNMI, now)
		in.PriceCadences = map[uuid.UUID]PriceCadence{
			p1: {PriceID: p1, ProductID: prod1, CycleMonths: 1},
			p2: {PriceID: p2, ProductID: prod2, CycleMonths: 1},
			p3: {PriceID: p3, ProductID: prod3, CycleMonths: 1},
		}
		in.Facts = []Fact{
			{
				ID: fixedUUID(80), Type: FactOpeningAgreement, EffectiveAt: jan1,
				Opening: &OpeningAgreementPayload{
					CollectionPolicy: models.CollectionPolicyEngine,
					Rail:             models.RailNMI,
					PriceID:          p1, ProductID: prod1,
					PeriodStart: tPtr(jan1), PeriodEnd: tPtr(feb1),
					CalendarAnchorAt: tPtr(jan1),
				},
			},
			{
				ID: fixedUUID(81), Type: FactPlanChanged, EffectiveAt: jan1.Add(10 * 24 * time.Hour),
				PlanChange: &PlanChangePayload{
					PriceID: p2, ProductID: prod2, Quantity: iPtr(3), Prorated: true,
					PeriodStart: tPtr(jan1.Add(10 * 24 * time.Hour)), PeriodEnd: tPtr(feb1),
				},
			},
			{
				ID: fixedUUID(82), Type: FactScheduledChangeSet, EffectiveAt: jan1.Add(20 * 24 * time.Hour),
				ScheduledChange: &ScheduledChangePayload{
					FromPriceID: p2, PriceID: p3, ProductID: prod3, Quantity: iPtr(5),
					EffectiveAt: feb1, CreatedAt: jan1.Add(20 * 24 * time.Hour),
				},
			},
			{
				ID: fixedUUID(83), Type: FactScheduledChangeApplied, EffectiveAt: feb1,
				ScheduledChange: &ScheduledChangePayload{
					PriceID: p3, ProductID: prod3, Quantity: iPtr(5),
				},
			},
		}
		// $0 / full prepaid credit renewal invoice covering [Feb 1, Mar 1).
		in.Invoices = []InvoiceFact{
			{
				ID: fixedUUID(84), Status: "paid", Origin: "subscription", BillKind: "renewal",
				PeriodStartsAt: tPtr(feb1), PeriodEndsAt: tPtr(mar1), PaidAt: tPtr(feb1),
				AmountCents: 0, PrepaidCreditCents: 4999, Currency: "USD", PriceID: p3, ProductID: prod3,
			},
		}

		got := Derive(in)
		require.NoError(t, ValidateDerivedInvariants(got))
		require.Equal(t, models.StatusActive, got.Status)
		require.Equal(t, p3, got.PriceID)
		require.Equal(t, prod3, got.ProductID)
		require.Equal(t, 5, *got.Quantity)
		require.Nil(t, got.Pending)
		require.True(t, got.CurrentPeriodStartsAt.Equal(feb1))
		require.True(t, got.CurrentPeriodEndsAt.Equal(mar1))
	})

	t.Run("dunning_retry_card_replaced_and_recovery", func(t *testing.T) {
		now := feb1.Add(5 * 24 * time.Hour)
		in := baseInput(models.CollectionPolicyEngine, models.RailNMI, now)
		in.Facts = []Fact{
			{
				ID: fixedUUID(85), Type: FactOpeningAgreement, EffectiveAt: jan1,
				Opening: &OpeningAgreementPayload{
					CollectionPolicy: models.CollectionPolicyEngine, Rail: models.RailNMI,
					PriceID: fixedUUID(10), ProductID: fixedUUID(11),
					PeriodStart: tPtr(jan1), PeriodEnd: tPtr(feb1),
				},
			},
		}
		// 5 consecutive declines (monthly tier max = 5) -> exhausted, then card replaced -> wakes up with Declines=4!
		for i := 0; i < 5; i++ {
			in.Attempts = append(in.Attempts, AttemptFact{
				ID:          fixedUUID(byte(90 + i)),
				AttemptedAt: feb1.Add(time.Duration(i*12+1) * time.Hour),
				Kind:        "charge",
				Outcome:     "declined",
				Rail:        string(models.RailNMI),
				FailureCode: "200",
			})
		}
		// Before card replacement: exhausted -> ended.
		gotExhausted := Derive(in)
		require.NoError(t, ValidateDerivedInvariants(gotExhausted))
		require.Equal(t, models.StatusEnded, gotExhausted.Status)
		require.Equal(t, models.EndReasonDunningExhausted, *gotExhausted.EndReason)

		// Card replaced after exhaustion wakes up dunning with Declines = MaxFailures - 1 (4).
		pmNew := fixedUUID(98)
		in.Facts = append(in.Facts, Fact{
			ID: fixedUUID(99), Type: FactPaymentMethodUpdated, EffectiveAt: feb1.Add(4 * 24 * time.Hour),
			PaymentMethod: &PaymentMethodPayload{PaymentMethodID: &pmNew, Replaced: true},
		})
		gotWoken := Derive(in)
		require.NoError(t, ValidateDerivedInvariants(gotWoken))
		require.Equal(t, models.StatusPastDue, gotWoken.Status)
		require.Equal(t, 4, gotWoken.Dunning.Declines)
		require.True(t, hasIntentKind(gotWoken.DesiredIntents, IntentSubscriptionCollection))

		// Subsequent recovery payment restores active!
		in.Payments = append(in.Payments, PaymentFact{
			ID: fixedUUID(100), TransactionID: "tx_rec", OccurredAt: feb1.Add(4*24*time.Hour + time.Hour),
			AmountCents: 1999, Currency: "USD", Succeeded: true,
			PeriodStartsAt: tPtr(feb1), PeriodEndsAt: tPtr(mar1),
		})
		gotRecovered := Derive(in)
		require.NoError(t, ValidateDerivedInvariants(gotRecovered))
		require.Equal(t, models.StatusActive, gotRecovered.Status)
		require.True(t, gotRecovered.CurrentPeriodEndsAt.Equal(mar1))
		require.Nil(t, gotRecovered.DunningState)
	})

	t.Run("terminal_hold_when_disarmed_or_psp_stale", func(t *testing.T) {
		now := feb1.Add(2 * time.Hour)
		in := baseInput(models.CollectionPolicyEngine, models.RailNMI, now)
		in.Controls.TerminalCancelsArmed = false
		in.Controls.TerminalHoldControl = "arming"
		in.Facts = []Fact{
			{
				ID: fixedUUID(101), Type: FactOpeningAgreement, EffectiveAt: jan1,
				Opening: &OpeningAgreementPayload{
					CollectionPolicy: models.CollectionPolicyEngine, Rail: models.RailNMI,
					PriceID: fixedUUID(10), ProductID: fixedUUID(11),
					PeriodStart: tPtr(jan1), PeriodEnd: tPtr(feb1),
				},
			},
		}
		// Non-recoverable decline (stolen card -> NonRecoverable).
		in.Attempts = []AttemptFact{
			{
				ID: fixedUUID(102), AttemptedAt: feb1.Add(time.Hour),
				Kind: "charge", Outcome: "declined", Rail: string(models.RailNMI),
				Classified: &decline.Result{Action: decline.NonRecoverable, Reason: billing.DeclineStolenCard},
			},
		}
		got := Derive(in)
		require.NoError(t, ValidateDerivedInvariants(got))
		require.Equal(t, models.StatusPastDue, got.Status)
		require.NotNil(t, got.TerminalHold)
		require.True(t, got.TerminalHold.Held)
		require.Equal(t, "arming", got.TerminalHold.Control)
		require.Equal(t, collection.WaitHeld, got.Dunning.Wait)
		require.Nil(t, got.Dunning.NextAttemptAt)

		// Armed but PSPStale -> also held!
		in.Controls.TerminalCancelsArmed = true
		in.Controls.PSPStale = true
		gotStale := Derive(in)
		require.NoError(t, ValidateDerivedInvariants(gotStale))
		require.Equal(t, models.StatusPastDue, gotStale.Status)
		require.NotNil(t, gotStale.TerminalHold)
		require.True(t, gotStale.TerminalHold.Stale)
	})

	t.Run("period_end_cancel_auto_finalizes_and_keep_canceled", func(t *testing.T) {
		in := baseInput(models.CollectionPolicyEngine, models.RailNMI, jan1.Add(20*24*time.Hour))
		in.Facts = []Fact{
			{
				ID: fixedUUID(103), Type: FactOpeningAgreement, EffectiveAt: jan1,
				Opening: &OpeningAgreementPayload{
					CollectionPolicy: models.CollectionPolicyEngine, Rail: models.RailNMI,
					PriceID: fixedUUID(10), ProductID: fixedUUID(11),
					PeriodStart: tPtr(jan1), PeriodEnd: tPtr(feb1),
				},
			},
			{
				ID: fixedUUID(104), Type: FactCancelRequested, EffectiveAt: jan1.Add(15 * 24 * time.Hour),
				Cancel: &CancelRequestPayload{Reason: models.EndReasonUser, Immediate: false},
			},
		}
		// While Now < PaidThrough -> active + cancel_at_period_end.
		gotLive := Derive(in)
		require.NoError(t, ValidateDerivedInvariants(gotLive))
		require.Equal(t, models.StatusActive, gotLive.Status)
		require.True(t, gotLive.CancelAtPeriodEnd)
		require.Nil(t, gotLive.EndedAt)

		// Once Now >= PaidThrough -> auto-finalizes to ended with EndedAt = PaidThrough.
		in.Now = feb1.Add(time.Minute)
		gotEnded := Derive(in)
		require.NoError(t, ValidateDerivedInvariants(gotEnded))
		require.Equal(t, models.StatusEnded, gotEnded.Status)
		require.False(t, gotEnded.CancelAtPeriodEnd)
		require.True(t, gotEnded.EndedAt.Equal(feb1))

		// KeepCanceled: in-flight engine payment extends PaidThrough & EndedAt while keeping cancel intact!
		in.Now = feb1.Add(10 * 24 * time.Hour)
		in.Payments = []PaymentFact{
			{
				ID: fixedUUID(105), TransactionID: "tx_inflight", OccurredAt: jan1.Add(29 * 24 * time.Hour),
				AmountCents: 1999, Currency: "USD", Succeeded: true,
				PeriodStartsAt: tPtr(feb1), PeriodEndsAt: tPtr(mar1), KeepCanceled: true,
			},
		}
		gotKeep := Derive(in)
		require.NoError(t, ValidateDerivedInvariants(gotKeep))
		require.Equal(t, models.StatusActive, gotKeep.Status)
		require.True(t, gotKeep.CancelAtPeriodEnd)
		require.True(t, gotKeep.CurrentPeriodEndsAt.Equal(mar1))
		require.Empty(t, gotKeep.ChargeAfterCancelIDs)
	})

	t.Run("immediate_revoke_chargeback_reinstate_and_charge_after_cancel", func(t *testing.T) {
		in := baseInput(models.CollectionPolicyEngine, models.RailNMI, feb1.Add(5*24*time.Hour))
		in.Facts = []Fact{
			{
				ID: fixedUUID(106), Type: FactOpeningAgreement, EffectiveAt: jan1,
				Opening: &OpeningAgreementPayload{
					CollectionPolicy: models.CollectionPolicyEngine, Rail: models.RailNMI,
					PriceID: fixedUUID(10), ProductID: fixedUUID(11),
					PeriodStart: tPtr(jan1), PeriodEnd: tPtr(feb1),
				},
			},
		}
		// Chargeback on Jan 15 immediately revokes and truncates PaidThrough.
		cbAt := jan1.Add(15 * 24 * time.Hour)
		in.Disputes = []DisputeFact{
			{ID: fixedUUID(107), OccurredAt: cbAt, Status: "opened"},
		}
		// Stray payment on Feb 1 MUST NOT revive chargeback -> ChargeAfterCancelIDs!
		strayID := fixedUUID(108)
		in.Payments = []PaymentFact{
			{ID: strayID, TransactionID: "tx_stray", OccurredAt: feb1, AmountCents: 1999, Currency: "USD", Succeeded: true, PeriodStartsAt: tPtr(feb1), PeriodEndsAt: tPtr(mar1)},
		}
		gotCB := Derive(in)
		require.NoError(t, ValidateDerivedInvariants(gotCB))
		require.Equal(t, models.StatusEnded, gotCB.Status)
		require.Equal(t, models.EndReasonChargeback, *gotCB.EndReason)
		require.True(t, gotCB.EndedAt.Equal(cbAt))
		require.True(t, gotCB.CurrentPeriodEndsAt.Equal(cbAt))
		require.Equal(t, []uuid.UUID{strayID}, gotCB.ChargeAfterCancelIDs)

		// Won dispute + explicit Reinstate revives to active with reinstated period!
		in.Facts = append(in.Facts, Fact{
			ID: fixedUUID(109), Type: FactReinstateRequested, EffectiveAt: feb1.Add(2 * 24 * time.Hour),
			Reinstate: &ReinstatePayload{PeriodStart: feb1, PeriodEnd: mar1},
		})
		gotReinstated := Derive(in)
		require.NoError(t, ValidateDerivedInvariants(gotReinstated))
		require.Equal(t, models.StatusActive, gotReinstated.Status)
		require.Nil(t, gotReinstated.EndReason)
		require.True(t, gotReinstated.CurrentPeriodStartsAt.Equal(feb1))
		require.True(t, gotReinstated.CurrentPeriodEndsAt.Equal(mar1))
	})
}

func TestCCBillAndStripeProviderSuites(t *testing.T) {
	jan1 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	jan31 := jan1.Add(30 * 24 * time.Hour)
	mar2 := jan31.Add(30 * 24 * time.Hour)

	t.Run("ccbill_activemembers_cancel_keeps_paid_time_datalink_ooo_and_reactivation", func(t *testing.T) {
		now := jan31.Add(5 * 24 * time.Hour)
		in := baseInput(models.CollectionPolicyProvider, models.RailCCBill, now)
		in.Payments = []PaymentFact{
			{ID: fixedUUID(110), TransactionID: "cc_1", OccurredAt: jan1, AmountCents: 2999, Currency: "USD", Succeeded: true},
			{ID: fixedUUID(111), TransactionID: "cc_2", OccurredAt: jan31, AmountCents: 2999, Currency: "USD", Succeeded: true},
		}
		in.Observations = []ObservationFact{
			{
				ID: fixedUUID(112), ObservedAt: jan1.Add(24 * time.Hour),
				Status: ObsStatusActive, NextBillingAt: tPtr(jan31), Source: "ccbill_activemembers",
			},
			{
				ID: fixedUUID(113), ObservedAt: now,
				Status: ObsStatusCanceled, CanceledAt: tPtr(jan31.Add(2 * 24 * time.Hour)),
				NextBillingAt: tPtr(mar2), KeepsPaidTime: true, EndReason: models.EndReasonUser,
				Source: "ccbill_datalink",
			},
		}

		got := Derive(in)
		require.NoError(t, ValidateDerivedInvariants(got))
		require.Equal(t, models.StatusEnded, got.Status)
		require.Equal(t, models.EndReasonUser, *got.EndReason)
		require.True(t, got.EndedAt.Equal(mar2), "CCBill keeps_paid_time must set EndedAt = max(CanceledAt, PaidThrough)")

		// Reverse input slice order -> byte-identical.
		inRev := in
		inRev.Payments = []PaymentFact{in.Payments[1], in.Payments[0]}
		inRev.Observations = []ObservationFact{in.Observations[1], in.Observations[0]}
		require.Equal(t, string(mustJSON(t, got)), string(mustJSON(t, Derive(inRev))))

		// CCBill reactivation inside paid period via FactResumeRequested -> active!
		inResume := in
		inResume.Facts = []Fact{
			{ID: fixedUUID(114), Type: FactResumeRequested, EffectiveAt: jan31.Add(4 * 24 * time.Hour)},
		}
		gotResumed := Derive(inResume)
		require.NoError(t, ValidateDerivedInvariants(gotResumed))
		require.Equal(t, models.StatusActive, gotResumed.Status)
		require.Nil(t, gotResumed.EndReason)

		// CCBill reactivation via later rebill payment -> revives EndReasonUser on provider policy!
		apr1 := mar2.Add(30 * 24 * time.Hour)
		inRebill := in
		inRebill.Now = mar2.Add(2 * time.Hour)
		inRebill.Payments = append(inRebill.Payments, PaymentFact{
			ID: fixedUUID(115), TransactionID: "cc_3", OccurredAt: mar2, AmountCents: 2999, Currency: "USD", Succeeded: true,
		})
		gotRebilled := Derive(inRebill)
		require.NoError(t, ValidateDerivedInvariants(gotRebilled))
		require.Equal(t, models.StatusActive, gotRebilled.Status)
		require.True(t, gotRebilled.CurrentPeriodEndsAt.Equal(apr1))
	})

	t.Run("stripe_active_to_past_due_to_canceled_and_portal_resume", func(t *testing.T) {
		feb1 := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
		mar1 := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)

		in := baseInput(models.CollectionPolicyProvider, models.RailStripe, feb1.Add(2*time.Hour))
		in.PriceCadence = PriceCadence{PriceID: fixedUUID(10), ProductID: fixedUUID(11), CycleMonths: 1}
		in.Observations = []ObservationFact{
			{ID: fixedUUID(120), ObservedAt: jan1, Status: ObsStatusActive, PeriodStartsAt: tPtr(jan1), NextBillingAt: tPtr(feb1), Source: "stripe_api"},
			{ID: fixedUUID(121), ObservedAt: feb1.Add(time.Hour), Status: ObsStatusPastDue, PeriodStartsAt: tPtr(feb1), NextBillingAt: tPtr(mar1), Source: "stripe_api"},
		}
		gotPastDue := Derive(in)
		require.NoError(t, ValidateDerivedInvariants(gotPastDue))
		require.Equal(t, models.StatusPastDue, gotPastDue.Status)
		require.True(t, gotPastDue.CurrentPeriodEndsAt.Equal(feb1), "Stripe past_due must cap paid span at PeriodStartsAt")
		require.Equal(t, models.DunningStateRetrying, *gotPastDue.DunningState)
		require.False(t, hasIntentKind(gotPastDue.DesiredIntents, IntentSubscriptionCollection))

		// Stripe cancels subscription -> ended.
		in.Observations = append(in.Observations, ObservationFact{
			ID: fixedUUID(122), ObservedAt: feb1.Add(10 * 24 * time.Hour), Status: ObsStatusCanceled, Source: "stripe_api",
		})
		in.Now = feb1.Add(11 * 24 * time.Hour)
		gotCanceled := Derive(in)
		require.NoError(t, ValidateDerivedInvariants(gotCanceled))
		require.Equal(t, models.StatusEnded, gotCanceled.Status)
		require.Equal(t, models.EndReasonProviderEnded, *gotCanceled.EndReason)

		// Portal resume of period-end cancel while active.
		inPortal := baseInput(models.CollectionPolicyProvider, models.RailStripe, jan1.Add(15*24*time.Hour))
		inPortal.Observations = []ObservationFact{
			{ID: fixedUUID(123), ObservedAt: jan1, Status: ObsStatusActive, PeriodStartsAt: tPtr(jan1), NextBillingAt: tPtr(feb1), Source: "stripe_api"},
		}
		inPortal.Facts = []Fact{
			{ID: fixedUUID(124), Type: FactCancelRequested, EffectiveAt: jan1.Add(10 * 24 * time.Hour), Cancel: &CancelRequestPayload{Reason: models.EndReasonUser}},
			{ID: fixedUUID(125), Type: FactResumeRequested, EffectiveAt: jan1.Add(12 * 24 * time.Hour)},
		}
		gotPortal := Derive(inPortal)
		require.NoError(t, ValidateDerivedInvariants(gotPortal))
		require.Equal(t, models.StatusActive, gotPortal.Status)
		require.False(t, gotPortal.CancelAtPeriodEnd)
	})
}

func TestClockOnlyOverdueEvidenceFloorAndExecutedActionSuppression(t *testing.T) {
	jan1 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	jan31 := jan1.Add(30 * 24 * time.Hour)

	t.Run("clock_only_overdue_stays_active_and_emits_probe", func(t *testing.T) {
		now := jan31.Add(72 * time.Hour)
		in := baseInput(models.CollectionPolicyNMISchedule, models.RailNMI, now)
		in.Payments = []PaymentFact{
			{ID: fixedUUID(130), TransactionID: "tx_1", OccurredAt: jan1, AmountCents: 1999, Currency: "USD", Succeeded: true},
		}
		in.Observations = []ObservationFact{
			{ID: fixedUUID(131), ObservedAt: jan1.Add(time.Hour), Status: ObsStatusActive, NextBillingAt: tPtr(jan31), IntervalDays: 30},
		}
		got := Derive(in)
		require.NoError(t, ValidateDerivedInvariants(got))
		require.Equal(t, models.StatusActive, got.Status)
		require.True(t, got.UnverifiedRisk)
		require.True(t, hasIntentKind(got.DesiredIntents, IntentPSPReadProbe))
	})

	t.Run("evidence_floor_blocks_pre_first_pull_cancel", func(t *testing.T) {
		now := jan31.Add(24 * time.Hour)
		in := baseInput(models.CollectionPolicyNMISchedule, models.RailNMI, now)
		in.Controls.EvidenceFloor = jan31
		in.Payments = []PaymentFact{
			{ID: fixedUUID(132), TransactionID: "tx_1", OccurredAt: jan1, AmountCents: 1999, Currency: "USD", Succeeded: true},
		}
		in.Observations = []ObservationFact{
			{ID: fixedUUID(133), ObservedAt: jan1.Add(5 * 24 * time.Hour), Status: ObsStatusCanceled, ExhaustiveRoster: true},
		}
		got := Derive(in)
		require.NoError(t, ValidateDerivedInvariants(got))
		require.Equal(t, models.StatusActive, got.Status)
		require.True(t, got.UnverifiedRisk)
		require.True(t, got.EvidenceFloored)
	})

	t.Run("executed_provider_cancel_action_suppresses_re_emission_and_clears_deletion_scheduled", func(t *testing.T) {
		now := jan1.Add(10 * 24 * time.Hour)
		in := baseInput(models.CollectionPolicyNMISchedule, models.RailNMI, now)
		in.Payments = []PaymentFact{
			{ID: fixedUUID(134), TransactionID: "tx_1", OccurredAt: jan1, AmountCents: 1999, Currency: "USD", Succeeded: true},
		}
		in.Facts = []Fact{
			{ID: fixedUUID(135), Type: FactCancelRequested, EffectiveAt: now.Add(-time.Hour), Cancel: &CancelRequestPayload{Reason: models.EndReasonUser, Immediate: true}},
		}
		gotBefore := Derive(in)
		require.NoError(t, ValidateDerivedInvariants(gotBefore))
		cancelIntent := findIntent(gotBefore.DesiredIntents, IntentProviderCancel)
		require.NotNil(t, cancelIntent)
		require.NotNil(t, gotBefore.DeletionScheduledAt)

		// Record succeeded execution -> intent suppressed & DeletionScheduledAt cleared.
		in.Actions = []ActionFact{
			{ID: fixedUUID(136), Kind: IntentProviderCancel, IdempotencyKey: cancelIntent.IdempotencyKey, Status: "succeeded", CreatedAt: now},
		}
		gotAfter := Derive(in)
		require.NoError(t, ValidateDerivedInvariants(gotAfter))
		require.Nil(t, findIntent(gotAfter.DesiredIntents, IntentProviderCancel))
		require.Nil(t, gotAfter.DeletionScheduledAt)
	})

	t.Run("unread_import_provisional_period_drops_once_provider_read_settled", func(t *testing.T) {
		now := jan1.Add(15 * 24 * time.Hour)
		in := baseInput(models.CollectionPolicyNMISchedule, models.RailNMI, now)
		in.Facts = []Fact{
			{
				ID: fixedUUID(137), Type: FactImportDeclared, EffectiveAt: jan1,
				ImportDecl: &ImportDeclaredPayload{
					CollectionPolicy: models.CollectionPolicyNMISchedule, Rail: models.RailNMI,
					RailSubscriptionID: "sub_imp", PeriodStart: tPtr(jan1), PeriodEnd: tPtr(jan31),
				},
			},
		}
		gotUnread := Derive(in)
		require.NoError(t, ValidateDerivedInvariants(gotUnread))
		require.NotNil(t, gotUnread.CurrentPeriodEndsAt)
		require.True(t, gotUnread.CurrentPeriodEndsAt.Equal(jan31))

		// Once ProviderReadAt is set with no payment evidence, provisional import period drops.
		in.Facts = append(in.Facts, Fact{
			ID: fixedUUID(138), Type: FactProviderReadSettled, EffectiveAt: now,
			ProviderRead: &ProviderReadPayload{ReadAt: now},
		})
		gotRead := Derive(in)
		require.NoError(t, ValidateDerivedInvariants(gotRead))
		require.Nil(t, gotRead.CurrentPeriodEndsAt)
		require.NotNil(t, gotRead.StartedAt, "StartedAt must be non-nil whenever ProviderReadAt is set")
	})
}

// TestRandomizedPermutationFuzz runs 250 random shuffles across complex
// multi-fact scenarios covering all 3 collection policies (NMI, Engine, Stripe,
// CCBill), randomizing every slice order and every Fact.ObservedAt, asserting
// 100% byte-identical output and ValidateDerivedInvariants == nil on every run.
func TestRandomizedPermutationFuzz(t *testing.T) {
	rng := rand.New(rand.NewSource(42))
	base := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)

	scenarios := []struct {
		name string
		in   Input
	}{
		{
			name: "nmi_complex_dunning_card_replace_and_obs",
			in: func() Input {
				in := baseInput(models.CollectionPolicyNMISchedule, models.RailNMI, base.Add(35*24*time.Hour))
				pm1, pm2 := fixedUUID(200), fixedUUID(201)
				in.Facts = []Fact{
					{ID: fixedUUID(202), Type: FactScheduleBound, EffectiveAt: base, ScheduleBound: &ScheduleBoundPayload{RailSubscriptionID: "nmi_fuzz_1", PspID: in.PspID}},
					{ID: fixedUUID(203), Type: FactProviderTermsObserved, EffectiveAt: base.Add(time.Hour), Terms: &ProviderTermsPayload{Source: "nmi", PriceID: fixedUUID(10), Amount: 1999, Currency: "USD", Hours: 30 * 24}},
					{ID: fixedUUID(204), Type: FactPaymentMethodUpdated, EffectiveAt: base.Add(33 * 24 * time.Hour), PaymentMethod: &PaymentMethodPayload{PaymentMethodID: &pm2, Replaced: true}},
					{ID: fixedUUID(205), Type: FactCardAdviceObserved, EffectiveAt: base.Add(15 * 24 * time.Hour), CardAdvice: &CardAdvicePayload{Reason: ""}},
					{ID: fixedUUID(206), Type: FactPaymentMethodUpdated, EffectiveAt: base.Add(2 * time.Hour), PaymentMethod: &PaymentMethodPayload{PaymentMethodID: &pm1}},
				}
				in.Payments = []PaymentFact{
					{ID: fixedUUID(207), TransactionID: "tx_a", OccurredAt: base, AmountCents: 1999, Currency: "USD", Succeeded: true},
					{ID: fixedUUID(208), TransactionID: "tx_rev", OccurredAt: base.Add(10 * 24 * time.Hour), AmountCents: 1999, Currency: "USD", Succeeded: true, Reversed: true},
				}
				in.Attempts = []AttemptFact{
					{ID: fixedUUID(209), AttemptedAt: base.Add(30*24*time.Hour + time.Hour), Kind: "charge", Outcome: "declined", Rail: string(models.RailNMI), FailureCode: "200"},
					{ID: fixedUUID(210), AttemptedAt: base.Add(32*24*time.Hour + time.Hour), Kind: "charge", Outcome: "declined", Rail: string(models.RailNMI), FailureCode: "223"},
					{ID: fixedUUID(211), AttemptedAt: base.Add(34*24*time.Hour + time.Hour), Kind: "charge", Outcome: "declined", Rail: string(models.RailNMI), FailureCode: "200"},
					{ID: fixedUUID(212), AttemptedAt: base.Add(5 * 24 * time.Hour), Kind: "verify", Outcome: "declined", Rail: string(models.RailNMI), FailureCode: "200"},
				}
				in.Observations = []ObservationFact{
					{ID: fixedUUID(213), ObservedAt: base.Add(24 * time.Hour), Status: ObsStatusActive, StartedAt: tPtr(base), NextBillingAt: tPtr(base.Add(30 * 24 * time.Hour)), IntervalDays: 30},
					{ID: fixedUUID(214), ObservedAt: base.Add(31 * 24 * time.Hour), Status: ObsStatusActive, StartedAt: tPtr(base), NextBillingAt: tPtr(base.Add(60 * 24 * time.Hour)), IntervalDays: 30},
					{ID: fixedUUID(215), ObservedAt: base.Add(32*24*time.Hour + 2*time.Hour), Status: ObsStatusActive, Paused: true, StartedAt: tPtr(base), NextBillingAt: tPtr(base.Add(60 * 24 * time.Hour)), IntervalDays: 30},
				}
				return in
			}(),
		},
		{
			name: "engine_upgrade_cancel_resume_chargeback_reinstate",
			in: func() Input {
				p1, prod1 := fixedUUID(10), fixedUUID(11)
				p2, prod2 := fixedUUID(12), fixedUUID(13)
				in := baseInput(models.CollectionPolicyEngine, models.RailNMI, base.Add(40*24*time.Hour))
				in.PriceCadences = map[uuid.UUID]PriceCadence{
					p1: {PriceID: p1, ProductID: prod1, CycleHours: 30 * 24},
					p2: {PriceID: p2, ProductID: prod2, CycleHours: 30 * 24},
				}
				in.Facts = []Fact{
					{ID: fixedUUID(220), Type: FactOpeningAgreement, EffectiveAt: base, Opening: &OpeningAgreementPayload{CollectionPolicy: models.CollectionPolicyEngine, Rail: models.RailNMI, PriceID: p1, ProductID: prod1, PeriodStart: tPtr(base), PeriodEnd: tPtr(base.Add(30 * 24 * time.Hour))}},
					{ID: fixedUUID(221), Type: FactPlanChanged, EffectiveAt: base.Add(5 * 24 * time.Hour), PlanChange: &PlanChangePayload{PriceID: p2, ProductID: prod2, Quantity: iPtr(2)}},
					{ID: fixedUUID(222), Type: FactCancelRequested, EffectiveAt: base.Add(10 * 24 * time.Hour), Cancel: &CancelRequestPayload{Reason: models.EndReasonUser}},
					{ID: fixedUUID(223), Type: FactResumeRequested, EffectiveAt: base.Add(12 * 24 * time.Hour)},
					{ID: fixedUUID(224), Type: FactReinstateRequested, EffectiveAt: base.Add(25 * 24 * time.Hour), Reinstate: &ReinstatePayload{PeriodStart: base.Add(25 * 24 * time.Hour), PeriodEnd: base.Add(55 * 24 * time.Hour)}},
				}
				in.Disputes = []DisputeFact{
					{ID: fixedUUID(225), OccurredAt: base.Add(20 * 24 * time.Hour), Status: "opened"},
				}
				in.Invoices = []InvoiceFact{
					{ID: fixedUUID(226), Status: "paid", PeriodStartsAt: tPtr(base), PeriodEndsAt: tPtr(base.Add(30 * 24 * time.Hour)), PaidAt: tPtr(base), AmountCents: 1999, Currency: "USD"},
				}
				in.Payments = []PaymentFact{
					{ID: fixedUUID(227), TransactionID: "tx_e1", OccurredAt: base, AmountCents: 1999, Currency: "USD", Succeeded: true, PeriodStartsAt: tPtr(base), PeriodEndsAt: tPtr(base.Add(30 * 24 * time.Hour))},
					{ID: fixedUUID(228), TransactionID: "tx_e_post_cb", OccurredAt: base.Add(22 * 24 * time.Hour), AmountCents: 1999, Currency: "USD", Succeeded: true, PeriodStartsAt: tPtr(base.Add(22 * 24 * time.Hour)), PeriodEndsAt: tPtr(base.Add(52 * 24 * time.Hour))},
				}
				return in
			}(),
		},
		{
			name: "ccbill_rebill_cancel_datalink_and_reactivate",
			in: func() Input {
				in := baseInput(models.CollectionPolicyProvider, models.RailCCBill, base.Add(65*24*time.Hour))
				in.Payments = []PaymentFact{
					{ID: fixedUUID(230), TransactionID: "cc_f1", OccurredAt: base, AmountCents: 2999, Currency: "USD", Succeeded: true},
					{ID: fixedUUID(231), TransactionID: "cc_f2", OccurredAt: base.Add(30 * 24 * time.Hour), AmountCents: 2999, Currency: "USD", Succeeded: true},
					{ID: fixedUUID(232), TransactionID: "cc_f3", OccurredAt: base.Add(60 * 24 * time.Hour), AmountCents: 2999, Currency: "USD", Succeeded: true},
				}
				in.Observations = []ObservationFact{
					{ID: fixedUUID(233), ObservedAt: base.Add(5 * 24 * time.Hour), Status: ObsStatusActive, NextBillingAt: tPtr(base.Add(30 * 24 * time.Hour)), Source: "ccbill_activemembers"},
					{ID: fixedUUID(234), ObservedAt: base.Add(40 * 24 * time.Hour), Status: ObsStatusCanceled, CanceledAt: tPtr(base.Add(35 * 24 * time.Hour)), NextBillingAt: tPtr(base.Add(60 * 24 * time.Hour)), KeepsPaidTime: true, EndReason: models.EndReasonUser, Source: "ccbill_datalink"},
				}
				in.ImportBooks = []ImportBookFact{
					{ID: fixedUUID(235), DeclaredAt: base.Add(-24 * time.Hour), Status: models.StatusActive, StartedAt: tPtr(base), PeriodStartsAt: tPtr(base), PeriodEndsAt: tPtr(base.Add(30 * 24 * time.Hour))},
				}
				return in
			}(),
		},
	}

	const shufflesPerScenario = 100 // 3 * 100 = 300 randomized shuffles!
	for _, sc := range scenarios {
		t.Run(sc.name, func(t *testing.T) {
			baseline := Derive(sc.in)
			require.NoError(t, ValidateDerivedInvariants(baseline))
			baselineJSON := mustJSON(t, baseline)

			for iter := 0; iter < shufflesPerScenario; iter++ {
				shuffled := cloneAndShuffleInput(sc.in, rng)
				got := Derive(shuffled)
				require.NoError(t, ValidateDerivedInvariants(got), "iter %d failed invariant check", iter)
				require.Equal(t, string(baselineJSON), string(mustJSON(t, got)), "iter %d order-dependent mismatch", iter)
			}
		})
	}
}

func cloneAndShuffleInput(in Input, rng *rand.Rand) Input {
	cp := in
	cp.Facts = append([]Fact(nil), in.Facts...)
	cp.Observations = append([]ObservationFact(nil), in.Observations...)
	cp.Invoices = append([]InvoiceFact(nil), in.Invoices...)
	cp.Payments = append([]PaymentFact(nil), in.Payments...)
	cp.Attempts = append([]AttemptFact(nil), in.Attempts...)
	cp.Disputes = append([]DisputeFact(nil), in.Disputes...)
	cp.ImportBooks = append([]ImportBookFact(nil), in.ImportBooks...)
	cp.Actions = append([]ActionFact(nil), in.Actions...)

	// Randomize Fact.ObservedAt to prove ObservedAt never affects derivation.
	for i := range cp.Facts {
		cp.Facts[i].ObservedAt = cp.Facts[i].EffectiveAt.Add(time.Duration(rng.Intn(100000)) * time.Second)
	}

	rng.Shuffle(len(cp.Facts), func(i, j int) { cp.Facts[i], cp.Facts[j] = cp.Facts[j], cp.Facts[i] })
	rng.Shuffle(len(cp.Observations), func(i, j int) { cp.Observations[i], cp.Observations[j] = cp.Observations[j], cp.Observations[i] })
	rng.Shuffle(len(cp.Invoices), func(i, j int) { cp.Invoices[i], cp.Invoices[j] = cp.Invoices[j], cp.Invoices[i] })
	rng.Shuffle(len(cp.Payments), func(i, j int) { cp.Payments[i], cp.Payments[j] = cp.Payments[j], cp.Payments[i] })
	rng.Shuffle(len(cp.Attempts), func(i, j int) { cp.Attempts[i], cp.Attempts[j] = cp.Attempts[j], cp.Attempts[i] })
	rng.Shuffle(len(cp.Disputes), func(i, j int) { cp.Disputes[i], cp.Disputes[j] = cp.Disputes[j], cp.Disputes[i] })
	rng.Shuffle(len(cp.ImportBooks), func(i, j int) { cp.ImportBooks[i], cp.ImportBooks[j] = cp.ImportBooks[j], cp.ImportBooks[i] })
	rng.Shuffle(len(cp.Actions), func(i, j int) { cp.Actions[i], cp.Actions[j] = cp.Actions[j], cp.Actions[i] })
	return cp
}

func hasIntentKind(intents []DesiredIntent, kind DesiredIntentKind) bool {
	return findIntent(intents, kind) != nil
}

func findIntent(intents []DesiredIntent, kind DesiredIntentKind) *DesiredIntent {
	for i := range intents {
		if intents[i].Kind == kind {
			return &intents[i]
		}
	}
	return nil
}

func TestTransientLadderAdviceDeferralSolanaAndRevival(t *testing.T) {
	jan1 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	feb1 := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
	mar1 := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)

	t.Run("transient_and_issuer_deferred_advice", func(t *testing.T) {
		now := feb1.Add(3 * time.Hour)
		in := baseInput(models.CollectionPolicyEngine, models.RailNMI, now)
		in.Facts = []Fact{
			{
				ID: fixedUUID(140), Type: FactOpeningAgreement, EffectiveAt: jan1,
				Opening: &OpeningAgreementPayload{
					CollectionPolicy: models.CollectionPolicyEngine, Rail: models.RailNMI,
					PriceID: fixedUUID(10), ProductID: fixedUUID(11),
					PeriodStart: tPtr(jan1), PeriodEnd: tPtr(feb1),
				},
			},
		}
		in.Attempts = []AttemptFact{
			{
				ID: fixedUUID(141), AttemptedAt: feb1.Add(10 * time.Minute),
				Kind: "charge", Outcome: "declined", Rail: string(models.RailNMI),
				Classified: &decline.Result{Action: decline.Retry, Transient: true},
			},
			{
				ID: fixedUUID(142), AttemptedAt: feb1.Add(30 * time.Minute),
				Kind: "charge", Outcome: "declined", Rail: string(models.RailNMI),
				Classified: &decline.Result{Action: decline.Retry},
				RetryAfter: 40 * 24 * time.Hour, // pushes past next renewal -> WaitAdvice!
			},
		}
		got := Derive(in)
		require.NoError(t, ValidateDerivedInvariants(got))
		require.Equal(t, models.StatusPastDue, got.Status)
		require.Equal(t, models.DunningStateIssuerDeferred, *got.DunningState)
		require.Equal(t, collection.WaitAdvice, got.Dunning.Wait)
		require.Equal(t, 1, got.Dunning.TransientDeclines)
		require.Equal(t, 1, got.Dunning.Declines)
		require.False(t, hasIntentKind(got.DesiredIntents, IntentSubscriptionCollection))
	})

	t.Run("solana_engine_emits_solana_pull", func(t *testing.T) {
		now := feb1.Add(time.Hour)
		in := baseInput(models.CollectionPolicyEngine, models.RailSolana, now)
		in.RailSubscriptionID = "sol_pda_abc"
		in.Facts = []Fact{
			{
				ID: fixedUUID(143), Type: FactOpeningAgreement, EffectiveAt: jan1,
				Opening: &OpeningAgreementPayload{
					CollectionPolicy: models.CollectionPolicyEngine, Rail: models.RailSolana,
					RailSubscriptionID: "sol_pda_abc",
					PriceID:            fixedUUID(10), ProductID: fixedUUID(11),
					PeriodStart: tPtr(jan1), PeriodEnd: tPtr(feb1),
				},
			},
		}
		got := Derive(in)
		require.NoError(t, ValidateDerivedInvariants(got))
		require.Equal(t, models.StatusActive, got.Status)
		require.True(t, hasIntentKind(got.DesiredIntents, IntentSolanaPull))
	})

	t.Run("dunning_exhausted_revived_by_later_settled_payment", func(t *testing.T) {
		now := feb1.Add(20 * 24 * time.Hour)
		in := baseInput(models.CollectionPolicyEngine, models.RailNMI, now)
		in.Facts = []Fact{
			{
				ID: fixedUUID(144), Type: FactOpeningAgreement, EffectiveAt: jan1,
				Opening: &OpeningAgreementPayload{
					CollectionPolicy: models.CollectionPolicyEngine, Rail: models.RailNMI,
					PriceID: fixedUUID(10), ProductID: fixedUUID(11),
					PeriodStart: tPtr(jan1), PeriodEnd: tPtr(feb1),
				},
			},
			{
				ID: fixedUUID(145), Type: FactCancelRequested, EffectiveAt: feb1.Add(10 * 24 * time.Hour),
				Cancel: &CancelRequestPayload{Reason: models.EndReasonDunningExhausted},
			},
		}
		in.Payments = []PaymentFact{
			{
				ID: fixedUUID(146), TransactionID: "tx_revive", OccurredAt: feb1.Add(15 * 24 * time.Hour),
				AmountCents: 1999, Currency: "USD", Succeeded: true,
				PeriodStartsAt: tPtr(feb1), PeriodEndsAt: tPtr(mar1),
			},
		}
		got := Derive(in)
		require.NoError(t, ValidateDerivedInvariants(got))
		require.Equal(t, models.StatusActive, got.Status)
		require.Nil(t, got.EndReason)
		require.Empty(t, got.ChargeAfterCancelIDs)
		require.True(t, got.CurrentPeriodEndsAt.Equal(mar1))
	})

	t.Run("nmi_external_pause_expired_requires_txn_coverage", func(t *testing.T) {
		now := feb1.Add(10 * 24 * time.Hour)
		in := baseInput(models.CollectionPolicyNMISchedule, models.RailNMI, now)
		in.Payments = []PaymentFact{
			{ID: fixedUUID(147), TransactionID: "tx_old", OccurredAt: jan1, AmountCents: 1999, Currency: "USD", Succeeded: true},
		}
		// Without transaction coverage -> stays live with UnverifiedRisk!
		in.Observations = []ObservationFact{
			{ID: fixedUUID(148), ObservedAt: now, Status: ObsStatusActive, Paused: true, HasTransactionCoverage: false, IntervalDays: 30},
		}
		gotNoCov := Derive(in)
		require.NoError(t, ValidateDerivedInvariants(gotNoCov))
		require.Equal(t, models.StatusActive, gotNoCov.Status)
		require.True(t, gotNoCov.UnverifiedRisk)

		// With full transaction coverage -> ended provider_ended + provider_cancel!
		in.Observations[0].HasTransactionCoverage = true
		in.Observations[0].TransactionWindowSince = tPtr(jan1)
		gotCov := Derive(in)
		require.NoError(t, ValidateDerivedInvariants(gotCov))
		require.Equal(t, models.StatusEnded, gotCov.Status)
		require.Equal(t, models.EndReasonProviderEnded, *gotCov.EndReason)
		require.True(t, hasIntentKind(gotCov.DesiredIntents, IntentProviderCancel))
	})
}

func TestValidateDerivedInvariantsChecks(t *testing.T) {
	now := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	later := now.Add(24 * time.Hour)
	retrying := models.DunningStateRetrying

	cases := []struct {
		name string
		d    DerivedSubscription
		want string
	}{
		{
			name: "invalid_status",
			d:    DerivedSubscription{Status: "bogus"},
			want: "subscriptions_status_check",
		},
		{
			name: "cancel_at_period_end_with_ended_at",
			d: DerivedSubscription{
				Status:              models.StatusActive,
				CancelAtPeriodEnd:   true,
				CanceledAt:          &now,
				EndedAt:             &later,
				EndReason:           erPtr(models.EndReasonUser),
				CurrentPeriodEndsAt: &later,
			},
			want: "subscriptions_cancel_at_period_end_check",
		},
		{
			name: "ended_missing_end_reason",
			d:    DerivedSubscription{Status: models.StatusEnded, EndedAt: &now},
			want: "subscriptions_end_reason_check",
		},
		{
			name: "ended_with_provider_read_missing_ended_at",
			d: DerivedSubscription{
				Status:         models.StatusEnded,
				EndReason:      erPtr(models.EndReasonProviderEnded),
				ProviderReadAt: &now,
				StartedAt:      &now,
			},
			want: "subscriptions_canceled_ended_check",
		},
		{
			name: "ended_before_canceled",
			d: DerivedSubscription{
				Status:     models.StatusEnded,
				EndReason:  erPtr(models.EndReasonUser),
				CanceledAt: &later,
				EndedAt:    &now,
			},
			want: "subscriptions_ended_not_before_canceled_check",
		},
		{
			name: "past_due_missing_period_end",
			d:    DerivedSubscription{Status: models.StatusPastDue, DunningState: &retrying},
			want: "subscriptions_past_due_has_period_end_check",
		},
		{
			name: "valid_period_start_not_before_end",
			d: DerivedSubscription{
				Status:                models.StatusActive,
				CurrentPeriodStartsAt: &now,
				CurrentPeriodEndsAt:   &now,
			},
			want: "subscriptions_valid_period_check",
		},
		{
			name: "provider_read_without_started_at",
			d: DerivedSubscription{
				Status:         models.StatusActive,
				ProviderReadAt: &now,
			},
			want: "subscriptions_started_check",
		},
		{
			name: "deletion_scheduled_on_active_non_canceling",
			d: DerivedSubscription{
				Status:              models.StatusActive,
				DeletionScheduledAt: &later,
			},
			want: "subscriptions_stop_pending_canceled_check",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateDerivedInvariants(tc.d)
			require.Error(t, err)
			require.Contains(t, err.Error(), tc.want)
		})
	}
}

func nmiDeclineCaseInput() Input {
	nov13 := time.Date(2026, 11, 13, 12, 0, 0, 0, time.UTC)
	dec13 := nov13.Add(30 * 24 * time.Hour)
	jan12 := dec13.Add(30 * 24 * time.Hour)
	now := dec13.Add(2 * time.Hour)

	in := baseInput(models.CollectionPolicyNMISchedule, models.RailNMI, now)
	in.Facts = []Fact{
		{
			ID:          fixedUUID(30),
			Type:        FactScheduleBound,
			EffectiveAt: nov13,
			ScheduleBound: &ScheduleBoundPayload{
				RailSubscriptionID: "nmi_sched_7d48",
				PspID:              in.PspID,
			},
		},
	}
	in.Payments = []PaymentFact{
		{
			ID:            fixedUUID(20),
			TransactionID: "nmi_tx_nov13",
			OccurredAt:    nov13,
			AmountCents:   1999,
			Currency:      "USD",
			Succeeded:     true,
		},
	}
	in.Observations = []ObservationFact{
		{
			ID:            fixedUUID(21),
			ObservedAt:    dec13.Add(10 * time.Minute),
			Status:        ObsStatusActive,
			StartedAt:     tPtr(nov13),
			NextBillingAt: tPtr(jan12),
			IntervalDays:  30,
			Source:        "nmi_query",
		},
	}
	in.Attempts = []AttemptFact{
		{
			ID:          fixedUUID(22),
			AttemptedAt: dec13.Add(5 * time.Minute),
			Kind:        "charge",
			Outcome:     "declined",
			Rail:        string(models.RailNMI),
			FailureCode: "200",
		},
	}
	return in
}

func findParentExplanation(exp causalgraph.Explanation, name string) (causalgraph.Explanation, bool) {
	for _, p := range exp.Parents {
		if p.Node == name {
			return p, true
		}
	}
	return causalgraph.Explanation{}, false
}

func TestDeriveWithExplanationNMIDecline(t *testing.T) {
	in := nmiDeclineCaseInput()
	got, exp := DeriveWithExplanation(in)
	require.NoError(t, ValidateDerivedInvariants(got))
	require.Equal(t, Derive(in), got) //openrails:testequal all timestamps are UTC literals from fixed fixtures

	require.Equal(t, "desired_outbox", exp.Node)
	require.Equal(t, "derived", exp.Kind)
	require.Contains(t, exp.Summary, "manual_rebill")

	subExp, ok := findParentExplanation(exp, "subscription_state")
	require.True(t, ok, "desired_outbox must depend on subscription_state")
	require.Equal(t, "status=past_due end_reason=<none> unverified=false", subExp.Summary)

	dunExp, ok := findParentExplanation(subExp, "dunning_case")
	require.True(t, ok, "subscription_state must depend on dunning_case")
	require.Contains(t, dunExp.Summary, "state=retrying declines=1")

	cycExp, ok := findParentExplanation(dunExp, "cycle_ledger")
	require.True(t, ok, "dunning_case must depend on cycle_ledger")
	require.Equal(t, "paid_through=2026-12-13 start=2026-11-13 spans=1 unpaid_due=2026-12-13", cycExp.Summary)

	_, hasDirectCanonical := findParentExplanation(cycExp, "canonical_inputs")
	require.True(t, hasDirectCanonical, "cycle_ledger must list canonical_inputs as a direct parent")

	planExp, ok := findParentExplanation(cycExp, "plan_spine")
	require.True(t, ok, "cycle_ledger must depend on plan_spine")

	canExp, ok := findParentExplanation(planExp, "canonical_inputs")
	require.True(t, ok, "plan_spine must depend on canonical_inputs")

	attExp, ok := findParentExplanation(canExp, "attempts")
	require.True(t, ok, "canonical_inputs must depend on attempts")
	require.Contains(t, attExp.Summary, "declined=1")

	payExp, ok := findParentExplanation(canExp, "payments")
	require.True(t, ok, "canonical_inputs must depend on payments")
	require.Contains(t, payExp.Summary, "settled=1")

	obsExp, ok := findParentExplanation(canExp, "schedule_observations")
	require.True(t, ok, "canonical_inputs must depend on schedule_observations")
	require.Contains(t, obsExp.Summary, "latest=active")

	formatted := exp.Format()
	require.Contains(t, formatted, "desired_outbox")
	require.Contains(t, formatted, "subscription_state")
	require.Contains(t, formatted, "dunning_case")
	require.Contains(t, formatted, "cycle_ledger")
	require.Contains(t, formatted, "canonical_inputs")
	require.Contains(t, formatted, "schedule_observations")

	b := mustJSON(t, exp)
	require.Contains(t, string(b), `"node":"desired_outbox"`)
}

func TestSessionEarlyCutoffOnUnchangedNMIPoll(t *testing.T) {
	in := nmiDeclineCaseInput()
	sess := NewSession(in)

	res1 := sess.Result()
	require.NoError(t, ValidateDerivedInvariants(res1))
	require.Equal(t, models.StatusPastDue, res1.Status)
	counts1 := sess.EvalCounts()
	for node, n := range counts1 {
		require.Equal(t, 1, n, "initial eval count for %s", node)
	}

	// Append an unchanged NMI poll observation (later ObservedAt, identical schedule state).
	unchangedPoll := in.Observations[0]
	unchangedPoll.ID = fixedUUID(29)
	unchangedPoll.ObservedAt = unchangedPoll.ObservedAt.Add(30 * time.Minute)
	sess.UpdateObservations(append(slices.Clone(in.Observations), unchangedPoll))

	res2 := sess.Result()
	require.Equal(t, res1, res2) //openrails:testequal all timestamps are UTC literals from fixed fixtures

	counts2 := sess.EvalCounts()
	require.Equal(t, 2, counts2["canonical_inputs"], "canonical_inputs must recompute on new observation input")
	require.Equal(t, 1, counts2["plan_spine"], "plan_spine must cut off early on unchanged poll")
	require.Equal(t, 1, counts2["cycle_ledger"], "cycle_ledger must cut off early on unchanged poll")
	require.Equal(t, 1, counts2["dunning_case"], "dunning_case must cut off early on unchanged poll")
	require.Equal(t, 1, counts2["subscription_state"], "subscription_state must not recompute on unchanged poll")
	require.Equal(t, 1, counts2["desired_outbox"], "desired_outbox must not recompute on unchanged poll")

	// Adding a second decline attempt must propagate through dunning_case, subscription_state, and desired_outbox.
	secondDecline := in.Attempts[0]
	secondDecline.ID = fixedUUID(31)
	secondDecline.AttemptedAt = in.Attempts[0].AttemptedAt.Add(48 * time.Hour)
	sess.UpdateAttempts(append(slices.Clone(in.Attempts), secondDecline))

	res3 := sess.Result()
	require.NoError(t, ValidateDerivedInvariants(res3))
	require.Equal(t, models.StatusPastDue, res3.Status)
	require.NotNil(t, res3.Dunning)
	require.Equal(t, 2, res3.Dunning.Declines)

	counts3 := sess.EvalCounts()
	require.Equal(t, 3, counts3["canonical_inputs"])
	require.Equal(t, 2, counts3["dunning_case"])
	require.Equal(t, 2, counts3["subscription_state"])
	require.Equal(t, 2, counts3["desired_outbox"])
}

func TestGraphMermaid(t *testing.T) {
	m := GraphMermaid()
	t.Logf("\n%s", m)

	require.True(t, strings.HasPrefix(m, "flowchart TD\n"))
	for _, node := range []string{
		"canonical_inputs",
		"plan_spine",
		"cycle_ledger",
		"dunning_case",
		"subscription_state",
		"desired_outbox",
	} {
		require.Contains(t, m, node+`["`+node+`"]:::derived`)
	}
	for _, leaf := range []string{
		"identity",
		"facts",
		"schedule_observations",
		"invoices",
		"payments",
		"attempts",
		"disputes",
		"import_book",
		"actions",
		"policy",
		"evidence_floor",
		"history_cursor",
		"controls",
		"price_catalog",
		"now",
	} {
		require.Contains(t, m, leaf+`(["`+leaf+`"]):::input`)
	}
	for _, edge := range []string{
		"schedule_observations --> canonical_inputs",
		"payments --> canonical_inputs",
		"attempts --> canonical_inputs",
		"canonical_inputs --> plan_spine",
		"plan_spine --> cycle_ledger",
		"cycle_ledger --> dunning_case",
		"dunning_case --> subscription_state",
		"subscription_state --> desired_outbox",
	} {
		require.Contains(t, m, edge)
	}
}

func TestParityCalibrationFixes(t *testing.T) {
	t.Run("historical_cancel_honors_explicit_ended_at_while_live_cancel_keeps_paid_through", func(t *testing.T) {
		now := time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)
		canceledAt := time.Date(2021, 8, 1, 2, 53, 3, 0, time.UTC)
		endedAt := time.Date(2021, 8, 25, 0, 0, 0, 0, time.UTC)

		in := baseInput(models.CollectionPolicyProvider, models.RailCCBill, now)
		in.Facts = []Fact{
			{
				ID:          fixedUUID(230),
				Type:        FactOpeningAgreement,
				EffectiveAt: time.Date(2013, 1, 9, 6, 43, 22, 0, time.UTC),
				Opening: &OpeningAgreementPayload{
					CollectionPolicy: models.CollectionPolicyProvider,
					Rail:             models.RailCCBill,
					ProductID:        fixedUUID(11),
				},
			},
			{
				ID:          fixedUUID(231),
				Type:        FactCancelRequested,
				EffectiveAt: canceledAt,
				Cancel: &CancelRequestPayload{
					Reason:     models.EndReasonUser,
					Immediate:  false,
					CanceledAt: tPtr(canceledAt),
					EndedAt:    tPtr(endedAt),
				},
			},
		}

		got := Derive(in)
		require.NoError(t, ValidateDerivedInvariants(got))
		require.Equal(t, models.StatusEnded, got.Status)
		require.Equal(t, models.EndReasonUser, *got.EndReason)
		require.NotNil(t, got.CanceledAt)
		require.True(t, got.CanceledAt.Equal(canceledAt))
		require.NotNil(t, got.EndedAt)
		require.True(t, got.EndedAt.Equal(endedAt))

		// Explicit EndedAt earlier than CanceledAt must still clamp to CanceledAt.
		inEarlier := in
		earlierEnd := canceledAt.Add(-24 * time.Hour)
		inEarlier.Facts = slices.Clone(in.Facts)
		inEarlier.Facts[1].Cancel = &CancelRequestPayload{
			Reason:     models.EndReasonUser,
			Immediate:  false,
			CanceledAt: tPtr(canceledAt),
			EndedAt:    tPtr(earlierEnd),
		}
		gotEarlier := Derive(inEarlier)
		require.NoError(t, ValidateDerivedInvariants(gotEarlier))
		require.True(t, gotEarlier.EndedAt.Equal(canceledAt))
	})

	t.Run("opening_agreement_baseline_preserved_when_no_superseding_evidence", func(t *testing.T) {
		now := time.Date(2026, 12, 14, 1, 0, 0, 0, time.UTC)
		periodEnd := time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC)
		canceledAt := time.Date(2026, 12, 3, 22, 10, 26, 0, time.UTC)
		readAt := time.Date(2026, 12, 13, 23, 43, 46, 0, time.UTC)

		in := baseInput(models.CollectionPolicyProvider, models.RailCCBill, now)
		in.PriceCadence = PriceCadence{ProductID: fixedUUID(11)}
		in.Facts = []Fact{
			{
				ID:          fixedUUID(232),
				Type:        FactOpeningAgreement,
				EffectiveAt: time.Date(2019, 1, 3, 15, 57, 38, 0, time.UTC),
				Opening: &OpeningAgreementPayload{
					CollectionPolicy: models.CollectionPolicyProvider,
					Rail:             models.RailCCBill,
					ProductID:        fixedUUID(11),
					PeriodEnd:        tPtr(periodEnd),
				},
			},
			{
				ID:           fixedUUID(233),
				Type:         FactProviderReadSettled,
				EffectiveAt:  readAt,
				ProviderRead: &ProviderReadPayload{ReadAt: readAt},
			},
			{
				ID:          fixedUUID(234),
				Type:        FactCancelRequested,
				EffectiveAt: canceledAt,
				Cancel: &CancelRequestPayload{
					Reason:     models.EndReasonUser,
					Immediate:  false,
					CanceledAt: tPtr(canceledAt),
				},
			},
		}

		got := Derive(in)
		require.NoError(t, ValidateDerivedInvariants(got))
		require.Equal(t, models.StatusActive, got.Status)
		require.True(t, got.CancelAtPeriodEnd)
		require.Nil(t, got.EndedAt)
		require.NotNil(t, got.CurrentPeriodEndsAt)
		require.True(t, got.CurrentPeriodEndsAt.Equal(periodEnd))

		// A contradicting Stripe past_due observation must drop the opening_agreement baseline.
		stripeStart := now.Add(-2 * 24 * time.Hour)
		inStripe := baseInput(models.CollectionPolicyProvider, models.RailStripe, now)
		inStripe.Facts = []Fact{
			{
				ID:          fixedUUID(235),
				Type:        FactOpeningAgreement,
				EffectiveAt: now.Add(-30 * 24 * time.Hour),
				Opening: &OpeningAgreementPayload{
					CollectionPolicy: models.CollectionPolicyProvider,
					Rail:             models.RailStripe,
					PriceID:          fixedUUID(10),
					ProductID:        fixedUUID(11),
					PeriodEnd:        tPtr(now.Add(20 * 24 * time.Hour)),
				},
			},
		}
		inStripe.Observations = []ObservationFact{
			{
				ID:             fixedUUID(236),
				ObservedAt:     now.Add(-time.Hour),
				Status:         ObsStatusPastDue,
				PeriodStartsAt: tPtr(stripeStart),
				NextBillingAt:  tPtr(now.Add(28 * 24 * time.Hour)),
				Source:         "stripe_api",
			},
		}
		gotStripe := Derive(inStripe)
		require.NoError(t, ValidateDerivedInvariants(gotStripe))
		require.Equal(t, models.StatusPastDue, gotStripe.Status)
		require.True(t, gotStripe.CurrentPeriodEndsAt.Equal(stripeStart))
	})

	t.Run("ended_nmi_schedule_never_auto_revives_or_overwrites_end_reason", func(t *testing.T) {
		now := time.Date(2026, 12, 14, 1, 50, 0, 0, time.UTC)
		endedAt := time.Date(2025, 10, 21, 17, 44, 2, 0, time.UTC)
		postPayID := fixedUUID(240)

		// Sub-case A: ended (unknown) with post-end NMI payment + later paused & exhaustive absent obs.
		inPausedAbsent := baseInput(models.CollectionPolicyNMISchedule, models.RailNMI, now)
		inPausedAbsent.Facts = []Fact{
			{
				ID:          fixedUUID(238),
				Type:        FactOpeningAgreement,
				EffectiveAt: time.Date(2024, 7, 4, 19, 6, 1, 0, time.UTC),
				Opening: &OpeningAgreementPayload{
					CollectionPolicy: models.CollectionPolicyNMISchedule,
					Rail:             models.RailNMI,
					PriceID:          fixedUUID(10),
					ProductID:        fixedUUID(11),
				},
			},
			{
				ID:          fixedUUID(239),
				Type:        FactCancelRequested,
				EffectiveAt: endedAt,
				Cancel: &CancelRequestPayload{
					Reason:  models.EndReasonUnknown,
					EndedAt: tPtr(endedAt),
				},
			},
		}
		inPausedAbsent.Payments = []PaymentFact{
			{
				ID:            postPayID,
				TransactionID: "nmi_post_end",
				OccurredAt:    time.Date(2026, 3, 19, 9, 14, 49, 0, time.UTC),
				AmountCents:   2300,
				Currency:      "USD",
				Succeeded:     true,
			},
		}
		inPausedAbsent.Observations = []ObservationFact{
			{
				ID:         fixedUUID(241),
				ObservedAt: now.Add(-30 * time.Minute),
				Status:     ObsStatusActive,
				Paused:     true,
				Source:     "migration",
			},
			{
				ID:               fixedUUID(242),
				ObservedAt:       now.Add(-5 * time.Minute),
				Status:           ObsStatusAbsent,
				ExhaustiveRoster: true,
				Source:           "roster",
			},
		}

		gotA := Derive(inPausedAbsent)
		require.NoError(t, ValidateDerivedInvariants(gotA))
		require.Equal(t, models.StatusEnded, gotA.Status)
		require.NotNil(t, gotA.EndReason)
		require.Equal(t, models.EndReasonUnknown, *gotA.EndReason)
		require.True(t, gotA.EndedAt.Equal(endedAt))
		require.Equal(t, []uuid.UUID{postPayID}, gotA.ChargeAfterCancelIDs)

		// Sub-case B: ended (unknown) with post-end NMI payment + active NMI schedule (still_billing_canceled).
		inStillBilling := inPausedAbsent
		inStillBilling.Observations = []ObservationFact{
			{
				ID:            fixedUUID(243),
				ObservedAt:    now.Add(-5 * time.Minute),
				Status:        ObsStatusActive,
				NextBillingAt: tPtr(time.Date(2026, 12, 28, 0, 0, 0, 0, time.UTC)),
				IntervalDays:  30,
				Source:        "roster",
			},
		}

		gotB := Derive(inStillBilling)
		require.NoError(t, ValidateDerivedInvariants(gotB))
		require.Equal(t, models.StatusEnded, gotB.Status)
		require.NotNil(t, gotB.EndReason)
		require.Equal(t, models.EndReasonUnknown, *gotB.EndReason)
		require.True(t, gotB.EndedAt.Equal(endedAt))
		require.Equal(t, []uuid.UUID{postPayID}, gotB.ChargeAfterCancelIDs)

		// Explicit operator reinstatement (adopt_or_revive) revives it back to Active.
		inReinstated := inStillBilling
		inReinstated.Facts = append(slices.Clone(inStillBilling.Facts), Fact{
			ID:          fixedUUID(244),
			Type:        FactReinstateRequested,
			EffectiveAt: now.Add(-time.Minute),
			Reinstate: &ReinstatePayload{
				PeriodStart: time.Date(2026, 11, 28, 0, 0, 0, 0, time.UTC),
				PeriodEnd:   time.Date(2026, 12, 28, 0, 0, 0, 0, time.UTC),
			},
		})
		gotReinstated := Derive(inReinstated)
		require.NoError(t, ValidateDerivedInvariants(gotReinstated))
		require.Equal(t, models.StatusActive, gotReinstated.Status)
		require.Nil(t, gotReinstated.EndReason)
	})

	t.Run("shorten_ended_book_period_discovery_explicit_and_cape", func(t *testing.T) {
		now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
		started := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
		lastPay := time.Date(2026, 7, 30, 10, 0, 0, 0, time.UTC)
		wantThrough := lastPay.Add(720 * time.Hour)

		// Discovery-ended (provider_ended) backdates both EndedAt and CanceledAt to paid-through.
		inDisc := baseInput(models.CollectionPolicyNMISchedule, models.RailNMI, now)
		inDisc.Facts = []Fact{
			{
				ID:          fixedUUID(245),
				Type:        FactOpeningAgreement,
				EffectiveAt: started,
				Opening: &OpeningAgreementPayload{
					CollectionPolicy:              models.CollectionPolicyNMISchedule,
					Rail:                          models.RailNMI,
					RailSubscriptionID:            "sched-disc",
					PriceID:                       inDisc.PriceCadence.PriceID,
					ProductID:                     inDisc.PriceCadence.ProductID,
					ProviderAccessDefaultSnapshot: true,
				},
			},
			{
				ID:          fixedUUID(246),
				Type:        FactProviderReadSettled,
				EffectiveAt: now,
				ProviderRead: &ProviderReadPayload{
					ReadAt:    now,
					StartedAt: tPtr(started),
				},
			},
			{
				ID:          fixedUUID(247),
				Type:        FactCancelRequested,
				EffectiveAt: now,
				Cancel: &CancelRequestPayload{
					Reason:     models.EndReasonProviderEnded,
					Immediate:  true,
					CanceledAt: tPtr(now),
					EndedAt:    tPtr(now),
				},
			},
		}
		inDisc.Payments = []PaymentFact{
			{ID: fixedUUID(248), TransactionID: "tx_disc_last", OccurredAt: lastPay, AmountCents: 1999, Currency: "USD", Succeeded: true},
		}
		gotDisc := Derive(inDisc)
		require.NoError(t, ValidateDerivedInvariants(gotDisc))
		require.Equal(t, models.StatusEnded, gotDisc.Status)
		require.NotNil(t, gotDisc.EndedAt)
		require.True(t, gotDisc.EndedAt.Equal(wantThrough), "got %s want %s", gotDisc.EndedAt, wantThrough)
		require.NotNil(t, gotDisc.CanceledAt)
		require.True(t, gotDisc.CanceledAt.Equal(wantThrough), "got %s want %s", gotDisc.CanceledAt, wantThrough)

		// Explicit user cancel clamps EndedAt at CanceledAt and never moves CanceledAt.
		canceledAt := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
		bookEnd := time.Date(2027, 6, 1, 0, 0, 0, 0, time.UTC)
		inUser := inDisc
		inUser.Facts = slices.Clone(inDisc.Facts)
		inUser.Facts[2] = Fact{
			ID:          fixedUUID(249),
			Type:        FactCancelRequested,
			EffectiveAt: canceledAt,
			Cancel: &CancelRequestPayload{
				Reason:     models.EndReasonUser,
				Immediate:  true,
				CanceledAt: tPtr(canceledAt),
				EndedAt:    tPtr(bookEnd),
			},
		}
		gotUser := Derive(inUser)
		require.NoError(t, ValidateDerivedInvariants(gotUser))
		require.Equal(t, models.StatusEnded, gotUser.Status)
		require.NotNil(t, gotUser.EndedAt)
		require.True(t, gotUser.EndedAt.Equal(canceledAt), "got %s want %s", gotUser.EndedAt, canceledAt)
		require.NotNil(t, gotUser.CanceledAt)
		require.True(t, gotUser.CanceledAt.Equal(canceledAt), "got %s want %s", gotUser.CanceledAt, canceledAt)

		// CancelAtPeriodEnd with CCBill stated expiry in the past finalizes to ended at stated expiry.
		statedEnd := time.Date(2026, 10, 15, 23, 59, 59, 0, time.UTC)
		inCAPE := baseInput(models.CollectionPolicyProvider, models.RailCCBill, now)
		inCAPE.Facts = []Fact{
			{
				ID:          fixedUUID(250),
				Type:        FactOpeningAgreement,
				EffectiveAt: started,
				Opening: &OpeningAgreementPayload{
					CollectionPolicy:              models.CollectionPolicyProvider,
					Rail:                          models.RailCCBill,
					RailSubscriptionID:            "ccb-cape",
					PriceID:                       inCAPE.PriceCadence.PriceID,
					ProductID:                     inCAPE.PriceCadence.ProductID,
					PeriodStart:                   tPtr(started),
					PeriodEnd:                     tPtr(bookEnd),
					ProviderAccessDefaultSnapshot: true,
				},
			},
			{
				ID:          fixedUUID(251),
				Type:        FactCancelRequested,
				EffectiveAt: time.Date(2026, 9, 20, 0, 0, 0, 0, time.UTC),
				Cancel: &CancelRequestPayload{
					Reason:     models.EndReasonUser,
					Immediate:  false,
					CanceledAt: tPtr(time.Date(2026, 9, 20, 0, 0, 0, 0, time.UTC)),
				},
			},
		}
		inCAPE.Observations = []ObservationFact{
			{
				ID:            fixedUUID(252),
				ObservedAt:    now,
				Status:        ObsStatusCanceled,
				NextBillingAt: tPtr(statedEnd),
				KeepsPaidTime: true,
				Source:        "history",
			},
		}
		gotCAPE := Derive(inCAPE)
		require.NoError(t, ValidateDerivedInvariants(gotCAPE))
		require.Equal(t, models.StatusEnded, gotCAPE.Status)
		require.False(t, gotCAPE.CancelAtPeriodEnd)
		require.NotNil(t, gotCAPE.EndedAt)
		require.True(t, gotCAPE.EndedAt.Equal(statedEnd), "got %s want %s", gotCAPE.EndedAt, statedEnd)
	})

	t.Run("opening_agreement_awaiting_method_keeps_engine_past_due", func(t *testing.T) {
		now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
		in := baseInput(models.CollectionPolicyEngine, models.RailNMI, now)
		in.Facts = []Fact{
			{
				ID:          fixedUUID(253),
				Type:        FactOpeningAgreement,
				EffectiveAt: now.Add(-time.Hour),
				Opening: &OpeningAgreementPayload{
					CollectionPolicy: models.CollectionPolicyEngine,
					Rail:             models.RailNMI,
					PriceID:          in.PriceCadence.PriceID,
					ProductID:        in.PriceCadence.ProductID,
					PeriodStart:      tPtr(now.Add(-time.Hour)),
					PeriodEnd:        tPtr(now.Add(719 * time.Hour)),
					AwaitingMethod:   true,
				},
			},
		}
		got := Derive(in)
		require.NoError(t, ValidateDerivedInvariants(got))
		require.Equal(t, models.StatusPastDue, got.Status)
	})

	t.Run("dunning_resumed_anchors_expiring_retrying_and_expired_wait_method", func(t *testing.T) {
		now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
		due := now.Add(-10 * 24 * time.Hour).Truncate(24 * time.Hour)
		declAt := due.Add(2 * time.Hour)

		// Expiring retrying case anchored onto now preserves recorded decline count and trigger attempt.
		inRetry := baseInput(models.CollectionPolicyNMISchedule, models.RailNMI, now)
		inRetry.Facts = []Fact{
			{
				ID:          fixedUUID(254),
				Type:        FactOpeningAgreement,
				EffectiveAt: due.Add(-30 * 24 * time.Hour),
				Opening: &OpeningAgreementPayload{
					CollectionPolicy:   models.CollectionPolicyNMISchedule,
					Rail:               models.RailNMI,
					RailSubscriptionID: "sched-anchor",
					PriceID:            inRetry.PriceCadence.PriceID,
					ProductID:          inRetry.PriceCadence.ProductID,
					PeriodStart:        tPtr(due.Add(-30 * 24 * time.Hour)),
					PeriodEnd:          tPtr(due),
				},
			},
			{
				ID:          fixedUUID(255),
				Type:        FactCollectionResumed,
				EffectiveAt: now,
				CollectionResumed: &CollectionResumedPayload{
					Due:       due,
					ResumedAt: tPtr(now),
				},
			},
		}
		attID := uuid.NewSHA1(uuid.NameSpaceOID, []byte("test_anchor_1"))
		inRetry.Attempts = []AttemptFact{
			{
				ID:             attID,
				TransactionID:  "tx_anchor_1",
				AttemptedAt:    declAt,
				Kind:           "rebill",
				Outcome:        "declined",
				FailureCode:    "202",
				FailureText:    "Insufficient funds",
				PeriodStartsAt: tPtr(due),
			},
		}
		gotRetry := Derive(inRetry)
		require.NoError(t, ValidateDerivedInvariants(gotRetry))
		require.Equal(t, models.StatusPastDue, gotRetry.Status)
		require.NotNil(t, gotRetry.Dunning)
		require.Equal(t, 1, gotRetry.Dunning.Declines)
		require.NotNil(t, gotRetry.Dunning.ResumedAt)
		require.True(t, gotRetry.Dunning.ResumedAt.Equal(now))
		require.NotNil(t, gotRetry.Dunning.NextAttemptAt)
		require.True(t, gotRetry.Dunning.NextAttemptAt.Equal(now))
		require.NotNil(t, gotRetry.Dunning.TriggerAttempt)
		require.Equal(t, "tx_anchor_1", gotRetry.Dunning.TriggerAttempt.TransactionID)

		// Expired WaitPaymentMethod case anchored onto now extends EndsAt to now + window.
		inHard := inRetry
		inHard.Attempts = []AttemptFact{
			{
				ID:             uuid.NewSHA1(uuid.NameSpaceOID, []byte("test_anchor_hard")),
				TransactionID:  "tx_anchor_hard",
				AttemptedAt:    declAt,
				Kind:           "rebill",
				Outcome:        "declined",
				FailureCode:    "222",
				FailureText:    "Expired card",
				PeriodStartsAt: tPtr(due),
			},
		}
		gotHard := Derive(inHard)
		require.NoError(t, ValidateDerivedInvariants(gotHard))
		require.Equal(t, models.StatusPastDue, gotHard.Status)
		require.NotNil(t, gotHard.Dunning)
		require.Equal(t, collection.WaitPaymentMethod, gotHard.Dunning.Wait)
		require.NotNil(t, gotHard.Dunning.ResumedAt)
		require.True(t, gotHard.Dunning.ResumedAt.Equal(now))
		require.NotNil(t, gotHard.Dunning.EndsAt)
		require.True(t, gotHard.Dunning.EndsAt.After(now))
	})
}
