package subscriptionderive

import (
	"encoding/json"
	"math/rand"
	"slices"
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

	t.Run("a_pass_over_waits_for_nmi_without_a_paid_period", func(t *testing.T) {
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
		require.Equal(t, models.StatusPastDue, gotOK.Status)
		require.NotNil(t, gotOK.Dunning)
		require.Equal(t, collection.WaitProvider, gotOK.Dunning.Wait)
		require.Nil(t, gotOK.Dunning.NextAttemptAt)
		require.NotNil(t, gotOK.CurrentPeriodEndsAt)
		require.False(t, gotOK.CurrentPeriodEndsAt.After(dec13))
		require.False(t, hasIntentKind(gotOK.DesiredIntents, IntentManualRebill))
		require.False(t, hasIntentKind(gotOK.DesiredIntents, IntentProviderCancel))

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

func TestLapsedImportNeedsPaidCoverage(t *testing.T) {
	start := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
	week := 7 * 24 * time.Hour
	lapse := start.Add(week)
	cutover := lapse.Add(week)
	now := cutover.Add(time.Hour)
	in := baseInput(models.CollectionPolicyNMISchedule, models.RailNMI, now)
	in.PriceCadence.CycleHours = 168
	in.ImportBooks = []ImportBookFact{{
		DeclaredAt: cutover, FirstActiveAsOf: &cutover, BookAccessEnd: &lapse,
	}}
	in.Payments = []PaymentFact{{
		ID: fixedUUID(56), TransactionID: "initial", OccurredAt: start,
		AmountCents: 1000, Succeeded: true,
	}}
	in.Observations = []ObservationFact{{
		ID: fixedUUID(57), ObservedAt: now, Status: ObsStatusActive, Source: "probe",
		NextBillingAt: tPtr(cutover.Add(week)), StartedAt: &start, IntervalDays: 7,
	}}

	rolled := Derive(in)
	require.NotNil(t, rolled.GraceCutoffAt)
	require.True(t, rolled.GraceCutoffAt.Equal(lapse))
	require.NotNil(t, rolled.CurrentPeriodEndsAt)
	require.True(t, rolled.CurrentPeriodEndsAt.Equal(lapse), "the rolled date does not extend the old payment")

	in.Attempts = []AttemptFact{{
		ID: fixedUUID(58), AttemptedAt: cutover, Kind: "rebill", Outcome: "declined",
		Rail: string(models.RailNMI), FailureCode: "202", ProviderSchedule: true,
	}}
	declined := Derive(in)
	require.NotNil(t, declined.GraceCutoffAt)
	require.True(t, declined.GraceCutoffAt.Equal(lapse))

	in.Facts = []Fact{{
		ID: fixedUUID(60), Type: FactCancelRequested, EffectiveAt: now, Source: "customer",
		Cancel: &CancelRequestPayload{Reason: models.EndReasonUser, Immediate: true},
	}}
	canceled := Derive(in)
	require.Equal(t, models.StatusEnded, canceled.Status)
	require.NotNil(t, canceled.GraceCutoffAt)
	require.True(t, canceled.GraceCutoffAt.Equal(lapse))
	in.Facts = nil

	in.Payments = append(in.Payments, PaymentFact{
		ID: fixedUUID(59), TransactionID: "renewal", OccurredAt: cutover.Add(time.Minute),
		AmountCents: 1000, Succeeded: true,
	})
	renewed := Derive(in)
	require.Equal(t, models.StatusActive, renewed.Status)
	require.Nil(t, renewed.GraceCutoffAt)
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

	t.Run("an authorization deferral leaves an active subscription active", func(t *testing.T) {
		now := feb1.Add(time.Hour)
		in := baseInput(models.CollectionPolicyEngine, models.RailNMI, now)
		in.Facts = []Fact{{
			ID: fixedUUID(80), Type: FactOpeningAgreement, EffectiveAt: jan1,
			Opening: &OpeningAgreementPayload{
				CollectionPolicy: models.CollectionPolicyEngine, Rail: models.RailNMI,
				PriceID: fixedUUID(10), ProductID: fixedUUID(11), PeriodStart: &jan1, PeriodEnd: &feb1,
			},
		}}
		in.Actions = []ActionFact{{
			ID: fixedUUID(81), Kind: IntentSubscriptionCollection, Status: "failed_terminal",
			AuthorizationDueAt: feb1, AuthorizationDeferredAt: now, AuthorizationRetryAt: feb1.Add(24 * time.Hour),
		}}

		got := Derive(in)
		require.Equal(t, models.StatusActive, got.Status)
		require.Nil(t, got.Dunning)
	})

	t.Run("discard suppresses the old retry until a verified outcome for the same period", func(t *testing.T) {
		declinedAt := feb1.Add(time.Hour)
		discardedAt := feb1.Add(24 * time.Hour)
		in := baseInput(models.CollectionPolicyEngine, models.RailNMI, discardedAt.Add(time.Hour))
		in.Facts = []Fact{{
			ID: fixedUUID(80), Type: FactOpeningAgreement, EffectiveAt: jan1,
			Opening: &OpeningAgreementPayload{
				CollectionPolicy: models.CollectionPolicyEngine, Rail: models.RailNMI,
				PriceID: fixedUUID(10), ProductID: fixedUUID(11), PeriodStart: &jan1, PeriodEnd: &feb1,
			},
		}}
		in.Attempts = []AttemptFact{{
			ID: fixedUUID(81), AttemptedAt: declinedAt, Kind: "charge",
			Outcome: "declined", FailureCode: "202", PeriodStartsAt: &feb1,
		}}
		in.Actions = []ActionFact{{RenewalHandoffAt: discardedAt, RenewalHandoffDueAt: feb1}}

		stalled := Derive(in)
		require.Equal(t, models.StatusPastDue, stalled.Status)
		require.NotNil(t, stalled.Dunning)
		require.Nil(t, stalled.Dunning.NextAttemptAt)
		require.Equal(t, 1, stalled.Dunning.Declines)
		require.False(t, hasIntentKind(stalled.DesiredIntents, IntentSubscriptionCollection))

		in.Attempts = append(in.Attempts, AttemptFact{
			ID: fixedUUID(82), AttemptedAt: in.Now, Kind: "customer_retry",
			Outcome: "declined", FailureCode: "202", CustomerAttempt: true, PeriodStartsAt: &feb1,
		})
		verified := Derive(in)
		require.Equal(t, models.StatusPastDue, verified.Status)
		require.NotNil(t, verified.Dunning)
		require.True(t, verified.Dunning.RetryHandoffResolved)
	})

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

	t.Run("terminal_hold_when_psp_stale", func(t *testing.T) {
		now := feb1.Add(2 * time.Hour)
		in := baseInput(models.CollectionPolicyEngine, models.RailNMI, now)
		in.Controls.PSPStale = true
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
		require.True(t, got.TerminalHold.Stale)
		require.Equal(t, collection.WaitHeld, got.Dunning.Wait)
		require.Nil(t, got.Dunning.NextAttemptAt)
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

		// Late rebill after a user-canceled CCBill subscription must NOT revive EndReasonUser;
		// it remains ended and flags the charge in ChargeAfterCancelIDs.
		inRebill := in
		inRebill.Now = mar2.Add(2 * time.Hour)
		inRebill.Payments = append(inRebill.Payments, PaymentFact{
			ID: fixedUUID(115), TransactionID: "cc_3", OccurredAt: mar2, AmountCents: 2999, Currency: "USD", Succeeded: true,
		})
		gotRebilled := Derive(inRebill)
		require.NoError(t, ValidateDerivedInvariants(gotRebilled))
		require.Equal(t, models.StatusEnded, gotRebilled.Status)
		require.NotNil(t, gotRebilled.EndReason)
		require.Equal(t, models.EndReasonUser, *gotRebilled.EndReason)
		require.NotNil(t, gotRebilled.EndedAt)
		require.True(t, gotRebilled.EndedAt.Equal(mar2))
		require.Equal(t, []uuid.UUID{fixedUUID(115)}, gotRebilled.ChargeAfterCancelIDs)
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

func TestUnchangedNMIPollProducesIdenticalProjection(t *testing.T) {
	in := nmiDeclineCaseInput()

	res1 := Derive(in)
	require.NoError(t, ValidateDerivedInvariants(res1))
	require.Equal(t, models.StatusPastDue, res1.Status)

	// Append an unchanged NMI poll observation (later ObservedAt, identical schedule state).
	unchangedPoll := in.Observations[0]
	unchangedPoll.ID = fixedUUID(29)
	unchangedPoll.ObservedAt = unchangedPoll.ObservedAt.Add(30 * time.Minute)
	in2 := in
	in2.Observations = append(slices.Clone(in.Observations), unchangedPoll)

	res2 := Derive(in2)
	require.Equal(t, res1, res2) //openrails:testequal all timestamps are UTC literals from fixed fixtures

	// Adding a second decline attempt must advance dunning declines and maintain invariants.
	secondDecline := in.Attempts[0]
	secondDecline.ID = fixedUUID(31)
	secondDecline.AttemptedAt = in.Attempts[0].AttemptedAt.Add(48 * time.Hour)
	in3 := in2
	in3.Attempts = append(slices.Clone(in2.Attempts), secondDecline)

	res3 := Derive(in3)
	require.NoError(t, ValidateDerivedInvariants(res3))
	require.Equal(t, models.StatusPastDue, res3.Status)
	require.NotNil(t, res3.Dunning)
	require.Equal(t, 2, res3.Dunning.Declines)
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

func TestResumedNMICollectionRegressions(t *testing.T) {
	t.Run("pause_soft_declines_open_resumed_backlog_and_dun_from_first_own_attempt", func(t *testing.T) {
		start := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)
		paid := start.Add(7 * 24 * time.Hour)
		current := paid.Add(28 * 24 * time.Hour)
		nextBill := current.Add(7 * 24 * time.Hour)
		resumeNow := current.Add(25 * time.Hour)

		in := baseInput(models.CollectionPolicyNMISchedule, models.RailNMI, resumeNow)
		in.PriceCadence.CycleHours = 168
		in.PriceCadence.CycleMonths = 0
		in.PriceCadences = map[uuid.UUID]PriceCadence{in.PriceCadence.PriceID: in.PriceCadence}
		in.Facts = []Fact{
			{
				ID:          uuid.NewSHA1(uuid.NameSpaceOID, []byte("reg_260")),
				Type:        FactImportDeclared,
				EffectiveAt: start,
				ImportDecl: &ImportDeclaredPayload{
					CollectionPolicy:   models.CollectionPolicyNMISchedule,
					Rail:               models.RailNMI,
					RailSubscriptionID: "sched-resumed",
					PriceID:            in.PriceCadence.PriceID,
					ProductID:          in.PriceCadence.ProductID,
					Status:             models.StatusActive,
					StartedAt:          tPtr(start),
				},
			},
			{
				ID:           uuid.NewSHA1(uuid.NameSpaceOID, []byte("reg_261")),
				Type:         FactProviderReadSettled,
				EffectiveAt:  resumeNow,
				ProviderRead: &ProviderReadPayload{ReadAt: resumeNow, StartedAt: tPtr(start)},
			},
		}
		in.Payments = []PaymentFact{
			{
				ID:             uuid.NewSHA1(uuid.NameSpaceOID, []byte("reg_262")),
				TransactionID:  "tx_init",
				OccurredAt:     start,
				AmountCents:    1000,
				Currency:       "USD",
				Succeeded:      true,
				PeriodStartsAt: tPtr(start),
				PeriodEndsAt:   tPtr(paid),
			},
		}
		for w := range 5 {
			at := paid.Add(time.Duration(w) * 7 * 24 * time.Hour)
			in.Attempts = append(in.Attempts, AttemptFact{
				ID:               uuid.NewSHA1(uuid.NameSpaceOID, []byte("pause_decl_"+at.Format(time.RFC3339))),
				AttemptedAt:      at,
				Kind:             "rebill",
				Outcome:          "declined",
				Rail:             string(models.RailNMI),
				FailureCode:      "202",
				FailureText:      "Insufficient funds",
				ProviderSchedule: true,
				PeriodStartsAt:   tPtr(at),
			})
		}
		in.Observations = []ObservationFact{
			{
				ID:            uuid.NewSHA1(uuid.NameSpaceOID, []byte("reg_263")),
				ObservedAt:    resumeNow,
				Status:        ObsStatusActive,
				NextBillingAt: tPtr(nextBill),
				IntervalDays:  7,
				Source:        "probe",
			},
		}

		// Pass 1: enters past_due / resumed_backlog on current period with 0 declines spent.
		got := Derive(in)
		require.NoError(t, ValidateDerivedInvariants(got))
		require.Equal(t, models.StatusPastDue, got.Status)
		require.NotNil(t, got.DunningState)
		require.Equal(t, models.DunningStateResumedBacklog, *got.DunningState)
		require.NotNil(t, got.CurrentPeriodStartsAt)
		require.True(t, got.CurrentPeriodStartsAt.Equal(start))
		require.NotNil(t, got.CurrentPeriodEndsAt)
		require.True(t, got.CurrentPeriodEndsAt.Equal(current))
		require.NotNil(t, got.Dunning)
		require.Zero(t, got.Dunning.Declines)
		require.NotNil(t, got.Dunning.ResumedAt)
		require.True(t, got.Dunning.ResumedAt.Equal(resumeNow))

		// Pass 2: three OpenRails own declines run the full weekly schedule and end after >=48h.
		invID := uuid.NewSHA1(uuid.NameSpaceOID, []byte("reg_264"))
		in.Invoices = []InvoiceFact{
			{
				ID:               invID,
				EffectiveAt:      current,
				Status:           "open",
				Origin:           "subscription",
				BillKind:         "renewal",
				PeriodStartsAt:   tPtr(current),
				PeriodEndsAt:     tPtr(nextBill),
				CollectionMethod: collection.MethodChargeAutomatically,
				DunningResumedAt: tPtr(resumeNow),
				NextAttemptAt:    tPtr(resumeNow),
			},
		}
		own1 := resumeNow.Add(time.Minute)
		own2 := own1.Add(24 * time.Hour)
		own3 := own2.Add(24 * time.Hour)
		in.Attempts = append(in.Attempts,
			AttemptFact{ID: uuid.NewSHA1(uuid.NameSpaceOID, []byte("reg_265")), InvoiceID: &invID, AttemptedAt: own1, Kind: "rebill", Outcome: "declined", Rail: string(models.RailNMI), FailureCode: "202", FailureText: "Insufficient funds", PeriodStartsAt: tPtr(current)},
			AttemptFact{ID: uuid.NewSHA1(uuid.NameSpaceOID, []byte("reg_266")), InvoiceID: &invID, AttemptedAt: own2, Kind: "rebill", Outcome: "declined", Rail: string(models.RailNMI), FailureCode: "202", FailureText: "Insufficient funds", PeriodStartsAt: tPtr(current)},
			AttemptFact{ID: uuid.NewSHA1(uuid.NameSpaceOID, []byte("reg_267")), InvoiceID: &invID, AttemptedAt: own3, Kind: "rebill", Outcome: "declined", Rail: string(models.RailNMI), FailureCode: "202", FailureText: "Insufficient funds", PeriodStartsAt: tPtr(current)},
		)
		in.Now = own3.Add(time.Minute)

		ended := Derive(in)
		require.NoError(t, ValidateDerivedInvariants(ended))
		require.Equal(t, models.StatusEnded, ended.Status)
		require.NotNil(t, ended.EndReason)
		require.Equal(t, models.EndReasonDunningExhausted, *ended.EndReason)
		require.NotNil(t, ended.EndedAt)
		require.False(t, ended.EndedAt.Before(resumeNow.Add(48*time.Hour)))
		require.True(t, hasIntentKind(ended.DesiredIntents, IntentProviderCancel))

		// Post-exhaustion re-derivation after the open invoice is closed/voided remains ended.
		in.Invoices[0].Status = "void"
		in.Invoices[0].DunningResumedAt = nil
		in.Invoices[0].NextAttemptAt = nil
		endedAgain := Derive(in)
		require.NoError(t, ValidateDerivedInvariants(endedAgain))
		require.Equal(t, models.StatusEnded, endedAgain.Status)
		require.NotNil(t, endedAgain.EndReason)
		require.Equal(t, models.EndReasonDunningExhausted, *endedAgain.EndReason)
	})

	t.Run("resumed_do_not_retry_ends_at_once", func(t *testing.T) {
		start := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)
		paid := start.Add(7 * 24 * time.Hour)
		current := paid.Add(28 * 24 * time.Hour)
		nextBill := current.Add(7 * 24 * time.Hour)
		resumeNow := current.Add(25 * time.Hour)
		stolenAt := resumeNow.Add(time.Minute)

		in := baseInput(models.CollectionPolicyNMISchedule, models.RailNMI, stolenAt)
		in.PriceCadence.CycleHours = 168
		in.PriceCadence.CycleMonths = 0
		in.PriceCadences = map[uuid.UUID]PriceCadence{in.PriceCadence.PriceID: in.PriceCadence}
		in.Payments = []PaymentFact{
			{ID: uuid.NewSHA1(uuid.NameSpaceOID, []byte("reg_268")), TransactionID: "tx_init", OccurredAt: start, AmountCents: 1000, Currency: "USD", Succeeded: true, PeriodStartsAt: tPtr(start), PeriodEndsAt: tPtr(paid)},
		}
		in.Invoices = []InvoiceFact{
			{ID: uuid.NewSHA1(uuid.NameSpaceOID, []byte("reg_269")), EffectiveAt: current, Status: "open", Origin: "subscription", BillKind: "renewal", PeriodStartsAt: tPtr(current), PeriodEndsAt: tPtr(nextBill), CollectionMethod: collection.MethodChargeAutomatically, DunningResumedAt: tPtr(resumeNow), NextAttemptAt: tPtr(resumeNow)},
		}
		in.Attempts = []AttemptFact{
			{ID: uuid.NewSHA1(uuid.NameSpaceOID, []byte("reg_270")), AttemptedAt: paid, Kind: "rebill", Outcome: "declined", Rail: string(models.RailNMI), FailureCode: "202", ProviderSchedule: true, PeriodStartsAt: tPtr(paid)},
			{ID: uuid.NewSHA1(uuid.NameSpaceOID, []byte("reg_271")), AttemptedAt: stolenAt, Kind: "rebill", Outcome: "declined", Rail: string(models.RailNMI), FailureCode: "252", FailureText: "Stolen card", PeriodStartsAt: tPtr(current)},
		}
		in.Observations = []ObservationFact{
			{ID: uuid.NewSHA1(uuid.NameSpaceOID, []byte("reg_272")), ObservedAt: resumeNow, Status: ObsStatusActive, NextBillingAt: tPtr(nextBill), IntervalDays: 7, Source: "probe"},
		}

		got := Derive(in)
		require.NoError(t, ValidateDerivedInvariants(got))
		require.Equal(t, models.StatusEnded, got.Status)
		require.NotNil(t, got.EndReason)
		require.Equal(t, models.EndReasonDunningExhausted, *got.EndReason)
		require.True(t, hasIntentKind(got.DesiredIntents, IntentProviderCancel))
	})

	t.Run("pause_past_six_month_cutoff_ends_unpaid_without_charge", func(t *testing.T) {
		start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		paid := start.Add(7 * 24 * time.Hour)
		resumeNow := paid.Add(27*7*24*time.Hour + 25*time.Hour)
		nextBill := resumeNow.Add(6 * 24 * time.Hour)

		in := baseInput(models.CollectionPolicyNMISchedule, models.RailNMI, resumeNow)
		in.PriceCadence.CycleHours = 168
		in.PriceCadence.CycleMonths = 0
		in.PriceCadences = map[uuid.UUID]PriceCadence{in.PriceCadence.PriceID: in.PriceCadence}
		in.Facts = []Fact{
			{ID: uuid.NewSHA1(uuid.NameSpaceOID, []byte("reg_273")), Type: FactProviderReadSettled, EffectiveAt: resumeNow, ProviderRead: &ProviderReadPayload{ReadAt: resumeNow, StartedAt: tPtr(start)}},
		}
		in.Payments = []PaymentFact{
			{ID: uuid.NewSHA1(uuid.NameSpaceOID, []byte("reg_274")), TransactionID: "tx_init", OccurredAt: start, AmountCents: 1000, Currency: "USD", Succeeded: true, PeriodStartsAt: tPtr(start), PeriodEndsAt: tPtr(paid)},
		}
		in.Attempts = []AttemptFact{
			{ID: uuid.NewSHA1(uuid.NameSpaceOID, []byte("reg_275")), AttemptedAt: paid, Kind: "rebill", Outcome: "declined", Rail: string(models.RailNMI), FailureCode: "202", ProviderSchedule: true, PeriodStartsAt: tPtr(paid)},
			{ID: uuid.NewSHA1(uuid.NameSpaceOID, []byte("reg_276")), AttemptedAt: resumeNow.Add(-25 * time.Hour), Kind: "rebill", Outcome: "declined", Rail: string(models.RailNMI), FailureCode: "202", ProviderSchedule: true},
		}
		in.Observations = []ObservationFact{
			{ID: uuid.NewSHA1(uuid.NameSpaceOID, []byte("reg_277")), ObservedAt: resumeNow, Status: ObsStatusActive, NextBillingAt: tPtr(nextBill), IntervalDays: 7, Source: "probe"},
		}

		got := Derive(in)
		require.NoError(t, ValidateDerivedInvariants(got))
		require.Equal(t, models.StatusEnded, got.Status)
		require.NotNil(t, got.EndReason)
		require.Equal(t, models.EndReasonUnpaidCutoff, *got.EndReason)
		require.True(t, hasIntentKind(got.DesiredIntents, IntentProviderCancel))
		require.False(t, hasIntentKind(got.DesiredIntents, IntentManualRebill))
	})

	t.Run("resumed_backlog_preserves_budget_deferral_and_runs_full_window", func(t *testing.T) {
		start := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)
		paid := start.Add(21 * 24 * time.Hour)
		current := start.Add(42 * 24 * time.Hour)
		nextBill := start.Add(63 * 24 * time.Hour)
		day0 := start.Add(48*24*time.Hour + time.Hour)
		day3 := start.Add(51*24*time.Hour + 2*time.Hour)
		day4 := start.Add(52*24*time.Hour + 2*time.Hour)
		day5 := start.Add(53*24*time.Hour + 2*time.Hour)

		in := baseInput(models.CollectionPolicyNMISchedule, models.RailNMI, day3)
		in.PriceCadence.CycleHours = 21 * 24
		in.PriceCadence.CycleMonths = 0
		in.PriceCadences = map[uuid.UUID]PriceCadence{in.PriceCadence.PriceID: in.PriceCadence}
		in.Payments = []PaymentFact{
			{ID: uuid.NewSHA1(uuid.NameSpaceOID, []byte("reg_278")), TransactionID: "tx_init", OccurredAt: start, AmountCents: 1000, Currency: "USD", Succeeded: true, PeriodStartsAt: tPtr(start), PeriodEndsAt: tPtr(paid)},
		}
		in.Invoices = []InvoiceFact{
			{ID: uuid.NewSHA1(uuid.NameSpaceOID, []byte("reg_279")), EffectiveAt: current, Status: "open", Origin: "subscription", BillKind: "renewal", PeriodStartsAt: tPtr(current), PeriodEndsAt: tPtr(nextBill), CollectionMethod: collection.MethodChargeAutomatically, DunningResumedAt: tPtr(day3), NextAttemptAt: tPtr(day3)},
		}
		in.Attempts = []AttemptFact{
			{ID: uuid.NewSHA1(uuid.NameSpaceOID, []byte("reg_280")), AttemptedAt: paid, Kind: "rebill", Outcome: "declined", Rail: string(models.RailNMI), FailureCode: "202", ProviderSchedule: true, PeriodStartsAt: tPtr(paid)},
			{ID: uuid.NewSHA1(uuid.NameSpaceOID, []byte("reg_281")), AttemptedAt: current, Kind: "rebill", Outcome: "declined", Rail: string(models.RailNMI), FailureCode: "202", ProviderSchedule: true, PeriodStartsAt: tPtr(current)},
			{ID: uuid.NewSHA1(uuid.NameSpaceOID, []byte("reg_282")), AttemptedAt: day3, Kind: "rebill", Outcome: "declined", Rail: string(models.RailNMI), FailureCode: "202", PeriodStartsAt: tPtr(current)},
		}
		in.Observations = []ObservationFact{
			{ID: uuid.NewSHA1(uuid.NameSpaceOID, []byte("reg_283")), ObservedAt: day0, Status: ObsStatusActive, NextBillingAt: tPtr(nextBill), IntervalDays: 21, Source: "probe"},
		}

		// After Day 3 decline: 1 decline counted, next attempt scheduled for Day 4.
		gotDay3 := Derive(in)
		require.NoError(t, ValidateDerivedInvariants(gotDay3))
		require.Equal(t, models.StatusPastDue, gotDay3.Status)
		require.NotNil(t, gotDay3.Dunning)
		require.Equal(t, 1, gotDay3.Dunning.Declines)
		require.Nil(t, gotDay3.GraceCutoffAt)
		require.NotNil(t, gotDay3.Dunning.ResumedAt)
		require.True(t, gotDay3.Dunning.ResumedAt.Equal(day3))
		require.NotNil(t, gotDay3.Dunning.NextAttemptAt)
		require.False(t, gotDay3.Dunning.NextAttemptAt.Before(day4), "smart retry must wait at least 24h")
		require.True(t, gotDay3.Dunning.NextAttemptAt.Before(nextBill.Add(-collection.NMIDunningCutoffBeforeNextBill)), "smart retry must stay before NMI 72h cutoff")
		require.Equal(t, billing.DunningRetryReasonPaydayWindow, gotDay3.Dunning.RetryReason)

		// Day 4 and Day 5 declines exhaust on Day 5.
		in.Attempts = append(in.Attempts,
			AttemptFact{ID: uuid.NewSHA1(uuid.NameSpaceOID, []byte("reg_284")), AttemptedAt: day4, Kind: "rebill", Outcome: "declined", Rail: string(models.RailNMI), FailureCode: "202", PeriodStartsAt: tPtr(current)},
			AttemptFact{ID: uuid.NewSHA1(uuid.NameSpaceOID, []byte("reg_285")), AttemptedAt: day5, Kind: "rebill", Outcome: "declined", Rail: string(models.RailNMI), FailureCode: "202", PeriodStartsAt: tPtr(current)},
		)
		in.Now = day5
		gotDay5 := Derive(in)
		require.NoError(t, ValidateDerivedInvariants(gotDay5))
		require.Equal(t, models.StatusEnded, gotDay5.Status)
		require.NotNil(t, gotDay5.EndedAt)
		require.False(t, gotDay5.EndedAt.Before(day5))
		require.NotNil(t, gotDay5.GraceCutoffAt)
		require.True(t, gotDay5.GraceCutoffAt.Equal(day5))
		require.True(t, hasIntentKind(gotDay5.DesiredIntents, IntentProviderCancel))
	})

	t.Run("resumed_pass_over_within_72h_waits_for_nmi_without_a_paid_period", func(t *testing.T) {
		start := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)
		paid := start.Add(7 * 24 * time.Hour)
		current := paid.Add(28 * 24 * time.Hour)
		nextBill := current.Add(7 * 24 * time.Hour)
		passOverAt := nextBill.Add(-48 * time.Hour)

		in := baseInput(models.CollectionPolicyNMISchedule, models.RailNMI, passOverAt)
		in.PriceCadence.CycleHours = 168
		in.PriceCadence.CycleMonths = 0
		in.PriceCadences = map[uuid.UUID]PriceCadence{in.PriceCadence.PriceID: in.PriceCadence}
		in.Payments = []PaymentFact{
			{ID: uuid.NewSHA1(uuid.NameSpaceOID, []byte("reg_286")), TransactionID: "tx_init", OccurredAt: start, AmountCents: 1000, Currency: "USD", Succeeded: true, PeriodStartsAt: tPtr(start), PeriodEndsAt: tPtr(paid)},
		}
		for w := range 5 {
			at := paid.Add(time.Duration(w) * 7 * 24 * time.Hour)
			in.Attempts = append(in.Attempts, AttemptFact{
				ID:               uuid.NewSHA1(uuid.NameSpaceOID, []byte("po_decl_"+at.Format(time.RFC3339))),
				AttemptedAt:      at,
				Kind:             "rebill",
				Outcome:          "declined",
				Rail:             string(models.RailNMI),
				FailureCode:      "202",
				ProviderSchedule: true,
				PeriodStartsAt:   tPtr(at),
			})
		}
		in.Facts = []Fact{
			{ID: uuid.NewSHA1(uuid.NameSpaceOID, []byte("reg_287")), Type: FactNMIPassOver, EffectiveAt: passOverAt, PassOver: &NMIPassOverPayload{FromDue: current, NextBillingAt: nextBill}},
		}
		in.Observations = []ObservationFact{
			{ID: uuid.NewSHA1(uuid.NameSpaceOID, []byte("reg_288")), ObservedAt: current.Add(25 * time.Hour), Status: ObsStatusActive, NextBillingAt: tPtr(nextBill), IntervalDays: 7, Source: "probe"},
		}

		got := Derive(in)
		require.NoError(t, ValidateDerivedInvariants(got))
		require.Equal(t, models.StatusPastDue, got.Status)
		require.NotNil(t, got.Dunning)
		require.Equal(t, collection.WaitProvider, got.Dunning.Wait)
		require.Nil(t, got.Dunning.NextAttemptAt)
		require.NotNil(t, got.CurrentPeriodEndsAt)
		require.True(t, got.CurrentPeriodEndsAt.Equal(current))
		require.False(t, hasIntentKind(got.DesiredIntents, IntentManualRebill))
		require.False(t, hasIntentKind(got.DesiredIntents, IntentProviderCancel))
	})

	t.Run("pause_with_blocking_pre_resume_decline_enters_awaiting_method", func(t *testing.T) {
		start := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)
		paid := start.Add(7 * 24 * time.Hour)
		current := paid.Add(28 * 24 * time.Hour)
		nextBill := current.Add(7 * 24 * time.Hour)
		resumeNow := current.Add(25 * time.Hour)

		in := baseInput(models.CollectionPolicyNMISchedule, models.RailNMI, resumeNow)
		in.PriceCadence.CycleHours = 168
		in.PriceCadence.CycleMonths = 0
		in.PriceCadences = map[uuid.UUID]PriceCadence{in.PriceCadence.PriceID: in.PriceCadence}
		in.Payments = []PaymentFact{
			{ID: uuid.NewSHA1(uuid.NameSpaceOID, []byte("reg_289")), TransactionID: "tx_init", OccurredAt: start, AmountCents: 1000, Currency: "USD", Succeeded: true, PeriodStartsAt: tPtr(start), PeriodEndsAt: tPtr(paid)},
		}
		in.Attempts = []AttemptFact{
			{ID: uuid.NewSHA1(uuid.NameSpaceOID, []byte("reg_290")), AttemptedAt: paid, Kind: "rebill", Outcome: "declined", Rail: string(models.RailNMI), FailureCode: "202", ProviderSchedule: true, PeriodStartsAt: tPtr(paid)},
			{ID: uuid.NewSHA1(uuid.NameSpaceOID, []byte("reg_291")), AttemptedAt: current, Kind: "rebill", Outcome: "declined", Rail: string(models.RailNMI), FailureCode: "222", FailureText: "Account Closed", ProviderSchedule: true, PeriodStartsAt: tPtr(current)},
		}
		in.Observations = []ObservationFact{
			{ID: uuid.NewSHA1(uuid.NameSpaceOID, []byte("reg_292")), ObservedAt: resumeNow, Status: ObsStatusActive, NextBillingAt: tPtr(nextBill), IntervalDays: 7, Source: "probe"},
		}

		got := Derive(in)
		require.NoError(t, ValidateDerivedInvariants(got))
		require.Equal(t, models.StatusPastDue, got.Status)
		require.NotNil(t, got.DunningState)
		require.Equal(t, models.DunningStateAwaitingMethod, *got.DunningState)
		require.True(t, hasIntentKind(got.DesiredIntents, IntentNMISchedulePause))
		require.False(t, hasIntentKind(got.DesiredIntents, IntentManualRebill))
	})
}

func TestImportBookEndBaselineOrder(t *testing.T) {
	declared := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	start := declared.Add(-4 * 24 * time.Hour)
	decided := declared.Add(-2 * 24 * time.Hour)
	paidThrough := start.Add(7 * 24 * time.Hour)
	read := declared.Add(time.Hour)
	user := models.EndReasonUser

	for _, tc := range []struct {
		name       string
		openingAt  *time.Time
		wantCancel time.Time
		wantReason models.EndReason
	}{
		{"active import", nil, decided, user},
		{"older opening", tPtr(start), decided, user},
		{"same-time opening", tPtr(declared), decided, user},
		{"newer opening", tPtr(declared.Add(time.Minute)), read, models.EndReasonProviderEnded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := baseInput(models.CollectionPolicyNMISchedule, models.RailNMI, read)
			in.PriceCadence.CycleHours = 7 * 24
			in.Facts = []Fact{
				{Type: FactImportDeclared, EffectiveAt: declared, ImportDecl: &ImportDeclaredPayload{Status: models.StatusActive}},
				{Type: FactProviderReadSettled, EffectiveAt: read, ProviderRead: &ProviderReadPayload{ReadAt: read, StartedAt: tPtr(start)}},
			}
			if tc.openingAt != nil {
				in.Facts = append(in.Facts, Fact{
					Type: FactOpeningAgreement, EffectiveAt: *tc.openingAt,
					Opening: &OpeningAgreementPayload{PeriodStart: tPtr(start), PeriodEnd: tPtr(paidThrough)},
				})
			}
			in.ImportBooks = []ImportBookFact{{
				DeclaredAt: declared, FirstActiveAsOf: tPtr(declared),
				CanceledAt: tPtr(decided), EndedAt: tPtr(paidThrough), EndReason: &user,
			}}
			in.Payments = []PaymentFact{{TransactionID: "tx_1", OccurredAt: start, AmountCents: 1000, Currency: "USD", Succeeded: true}}
			in.Observations = []ObservationFact{
				{ObservedAt: declared, Status: ObsStatusActive, NextBillingAt: tPtr(paidThrough), Source: "probe"},
				{ObservedAt: read, Status: ObsStatusCanceled, Source: "probe"},
			}

			got := Derive(in)
			require.NoError(t, ValidateDerivedInvariants(got))
			require.Equal(t, models.StatusEnded, got.Status)
			require.NotNil(t, got.CanceledAt)
			require.True(t, tc.wantCancel.Equal(*got.CanceledAt), "canceled at %s, want %s", *got.CanceledAt, tc.wantCancel)
			require.NotNil(t, got.EndReason)
			require.Equal(t, tc.wantReason, *got.EndReason)
			require.NotNil(t, got.EndedAt)
			require.True(t, paidThrough.Equal(*got.EndedAt), "ended at %s, want %s", *got.EndedAt, paidThrough)
		})
	}
}

func TestImportedEndedSubscriptionRegressions(t *testing.T) {
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)

	t.Run("imported_ended_unknown_still_live_at_nmi_never_auto_revives_or_cancels", func(t *testing.T) {
		start := now.Add(-90 * 24 * time.Hour)
		ended := now.Add(-60 * 24 * time.Hour)
		postCharge := now.Add(-10 * 24 * time.Hour)
		nextBill := now.Add(20 * 24 * time.Hour)
		unknown := models.EndReasonUnknown

		in := baseInput(models.CollectionPolicyNMISchedule, models.RailNMI, now)
		in.Facts = []Fact{
			{
				ID:          uuid.NewSHA1(uuid.NameSpaceOID, []byte("reg_293")),
				Type:        FactImportDeclared,
				EffectiveAt: start,
				ImportDecl: &ImportDeclaredPayload{
					CollectionPolicy:   models.CollectionPolicyNMISchedule,
					Rail:               models.RailNMI,
					RailSubscriptionID: "sched-solo",
					PriceID:            in.PriceCadence.PriceID,
					ProductID:          in.PriceCadence.ProductID,
					Status:             models.StatusEnded,
					StartedAt:          tPtr(start),
					EndedAt:            tPtr(ended),
					EndReason:          &unknown,
				},
			},
			{
				ID:           uuid.NewSHA1(uuid.NameSpaceOID, []byte("reg_294")),
				Type:         FactProviderReadSettled,
				EffectiveAt:  now,
				ProviderRead: &ProviderReadPayload{ReadAt: now, StartedAt: tPtr(start)},
			},
		}
		in.Payments = []PaymentFact{
			{ID: uuid.NewSHA1(uuid.NameSpaceOID, []byte("reg_295")), TransactionID: "tx_post", OccurredAt: postCharge, AmountCents: 1900, Currency: "USD", Succeeded: true},
		}
		in.Observations = []ObservationFact{
			{ID: uuid.NewSHA1(uuid.NameSpaceOID, []byte("reg_296")), ObservedAt: now, Status: ObsStatusActive, NextBillingAt: tPtr(nextBill), IntervalMonths: 1, Source: "probe"},
		}

		got := Derive(in)
		require.NoError(t, ValidateDerivedInvariants(got))
		require.Equal(t, models.StatusEnded, got.Status)
		require.NotNil(t, got.EndReason)
		require.Equal(t, models.EndReasonUnknown, *got.EndReason)
		require.NotNil(t, got.EndedAt)
		require.True(t, got.EndedAt.Equal(ended))
		require.Nil(t, got.DeletionScheduledAt)
		require.False(t, hasIntentKind(got.DesiredIntents, IntentProviderCancel))

		// Explicit operator adopt_or_revive reinstatement transitions to active.
		in.Facts = append(in.Facts, Fact{
			ID:          uuid.NewSHA1(uuid.NameSpaceOID, []byte("reg_297")),
			Type:        FactReinstateRequested,
			EffectiveAt: now.Add(time.Minute),
			Reinstate:   &ReinstatePayload{PeriodStart: postCharge, PeriodEnd: nextBill},
		})
		in.Now = now.Add(time.Minute)
		revived := Derive(in)
		require.NoError(t, ValidateDerivedInvariants(revived))
		require.Equal(t, models.StatusActive, revived.Status)
		require.Nil(t, revived.EndReason)
		require.Nil(t, revived.EndedAt)
	})

	t.Run("imported_ended_deleted_schedule_with_post_end_charge_keeps_book_end", func(t *testing.T) {
		start := now.Add(-21 * 24 * time.Hour)
		bookEnd := now.Add(-7 * 24 * time.Hour)
		postCharge := now.Add(-24 * time.Hour)
		unknown := models.EndReasonUnknown

		in := baseInput(models.CollectionPolicyNMISchedule, models.RailNMI, now)
		in.PriceCadence.CycleHours = 168
		in.PriceCadence.CycleMonths = 0
		in.PriceCadences = map[uuid.UUID]PriceCadence{in.PriceCadence.PriceID: in.PriceCadence}
		in.Facts = []Fact{
			{
				ID:          uuid.NewSHA1(uuid.NameSpaceOID, []byte("reg_298")),
				Type:        FactImportDeclared,
				EffectiveAt: start,
				ImportDecl: &ImportDeclaredPayload{
					CollectionPolicy:   models.CollectionPolicyNMISchedule,
					Rail:               models.RailNMI,
					RailSubscriptionID: "sched-deleted-post",
					PriceID:            in.PriceCadence.PriceID,
					ProductID:          in.PriceCadence.ProductID,
					Status:             models.StatusEnded,
					StartedAt:          tPtr(start),
					EndedAt:            tPtr(bookEnd),
					EndReason:          &unknown,
				},
			},
			{ID: uuid.NewSHA1(uuid.NameSpaceOID, []byte("reg_299")), Type: FactProviderReadSettled, EffectiveAt: now, ProviderRead: &ProviderReadPayload{ReadAt: now, StartedAt: tPtr(start)}},
		}
		in.Payments = []PaymentFact{
			{ID: uuid.NewSHA1(uuid.NameSpaceOID, []byte("reg_300")), TransactionID: "tx_1", OccurredAt: start, AmountCents: 1000, Currency: "USD", Succeeded: true},
			{ID: uuid.NewSHA1(uuid.NameSpaceOID, []byte("reg_301")), TransactionID: "tx_post", OccurredAt: postCharge, AmountCents: 1000, Currency: "USD", Succeeded: true},
		}
		in.Observations = []ObservationFact{
			{ID: uuid.NewSHA1(uuid.NameSpaceOID, []byte("reg_302")), ObservedAt: now, Status: ObsStatusCanceled, Source: "probe"},
		}

		got := Derive(in)
		require.NoError(t, ValidateDerivedInvariants(got))
		require.Equal(t, models.StatusEnded, got.Status)
		require.NotNil(t, got.EndedAt)
		require.True(t, got.EndedAt.Equal(bookEnd))
	})

	t.Run("imported_ended_undated_dates_at_last_settled_charge", func(t *testing.T) {
		start := now.Add(-60 * 24 * time.Hour)
		lastCharge := start.Add(21 * 24 * time.Hour)
		unknown := models.EndReasonUnknown

		in := baseInput(models.CollectionPolicyNMISchedule, models.RailNMI, now)
		in.PriceCadence.CycleHours = 168
		in.PriceCadence.CycleMonths = 0
		in.PriceCadences = map[uuid.UUID]PriceCadence{in.PriceCadence.PriceID: in.PriceCadence}
		in.Facts = []Fact{
			{
				ID:          uuid.NewSHA1(uuid.NameSpaceOID, []byte("reg_303")),
				Type:        FactImportDeclared,
				EffectiveAt: start,
				ImportDecl: &ImportDeclaredPayload{
					CollectionPolicy:   models.CollectionPolicyNMISchedule,
					Rail:               models.RailNMI,
					RailSubscriptionID: "sched-undated",
					PriceID:            in.PriceCadence.PriceID,
					ProductID:          in.PriceCadence.ProductID,
					Status:             models.StatusEnded,
					EndReason:          &unknown,
				},
			},
			{ID: uuid.NewSHA1(uuid.NameSpaceOID, []byte("reg_304")), Type: FactProviderReadSettled, EffectiveAt: now, ProviderRead: &ProviderReadPayload{ReadAt: now, StartedAt: tPtr(start)}},
		}
		in.Payments = []PaymentFact{
			{ID: uuid.NewSHA1(uuid.NameSpaceOID, []byte("reg_305")), TransactionID: "tx_start", OccurredAt: start, AmountCents: 1000, Currency: "USD", Succeeded: true},
			{ID: uuid.NewSHA1(uuid.NameSpaceOID, []byte("reg_306")), TransactionID: "tx_last", OccurredAt: lastCharge, AmountCents: 1000, Currency: "USD", Succeeded: true},
		}
		in.Observations = []ObservationFact{
			{ID: uuid.NewSHA1(uuid.NameSpaceOID, []byte("reg_307")), ObservedAt: now, Status: ObsStatusCanceled, Source: "probe"},
		}

		got := Derive(in)
		require.NoError(t, ValidateDerivedInvariants(got))
		require.Equal(t, models.StatusEnded, got.Status)
		require.NotNil(t, got.StartedAt)
		require.True(t, got.StartedAt.Equal(start))
		require.NotNil(t, got.EndedAt)
		require.True(t, got.EndedAt.Equal(lastCharge), "got %s want %s", got.EndedAt, lastCharge)
		require.Empty(t, got.ChargeAfterCancelIDs)
	})

	t.Run("imported_cancel_shortens_far_book_end_and_keeps_undatable_end_and_reason", func(t *testing.T) {
		start := now.Add(-10 * 24 * time.Hour)
		paid := start.Add(14 * 24 * time.Hour)
		bookEnd := now.Add(300 * 24 * time.Hour)
		canceled := now.Add(-2 * 24 * time.Hour)
		userReason := models.EndReasonUser
		dunningReason := models.EndReasonDunningExhausted

		// Ann: far book end shortened to NMI paid-through, keeping user reason and canceled_at.
		inAnn := baseInput(models.CollectionPolicyNMISchedule, models.RailNMI, now)
		inAnn.PriceCadence.CycleHours = 168
		inAnn.PriceCadence.CycleMonths = 0
		inAnn.PriceCadences = map[uuid.UUID]PriceCadence{inAnn.PriceCadence.PriceID: inAnn.PriceCadence}
		inAnn.Facts = []Fact{
			{
				ID:          uuid.NewSHA1(uuid.NameSpaceOID, []byte("reg_308")),
				Type:        FactImportDeclared,
				EffectiveAt: start,
				ImportDecl: &ImportDeclaredPayload{
					CollectionPolicy:   models.CollectionPolicyNMISchedule,
					Rail:               models.RailNMI,
					RailSubscriptionID: "sched-ann",
					PriceID:            inAnn.PriceCadence.PriceID,
					ProductID:          inAnn.PriceCadence.ProductID,
					Status:             models.StatusEnded,
					StartedAt:          tPtr(start),
					CanceledAt:         tPtr(canceled),
					EndedAt:            tPtr(bookEnd),
					EndReason:          &userReason,
				},
			},
			{ID: uuid.NewSHA1(uuid.NameSpaceOID, []byte("reg_309")), Type: FactProviderReadSettled, EffectiveAt: now, ProviderRead: &ProviderReadPayload{ReadAt: now, StartedAt: tPtr(start)}},
		}
		inAnn.Payments = []PaymentFact{
			{ID: uuid.NewSHA1(uuid.NameSpaceOID, []byte("reg_310")), TransactionID: "tx_a1", OccurredAt: start, AmountCents: 1000, Currency: "USD", Succeeded: true},
			{ID: uuid.NewSHA1(uuid.NameSpaceOID, []byte("reg_311")), TransactionID: "tx_a2", OccurredAt: start.Add(7 * 24 * time.Hour), AmountCents: 1000, Currency: "USD", Succeeded: true},
		}
		inAnn.Observations = []ObservationFact{
			{ID: uuid.NewSHA1(uuid.NameSpaceOID, []byte("reg_312")), ObservedAt: now, Status: ObsStatusCanceled, Source: "probe"},
		}
		gotAnn := Derive(inAnn)
		require.NoError(t, ValidateDerivedInvariants(gotAnn))
		require.Equal(t, models.StatusEnded, gotAnn.Status)
		require.NotNil(t, gotAnn.EndReason)
		require.Equal(t, models.EndReasonUser, *gotAnn.EndReason)
		require.NotNil(t, gotAnn.CanceledAt)
		require.True(t, gotAnn.CanceledAt.Equal(canceled))
		require.NotNil(t, gotAnn.EndedAt)
		require.True(t, gotAnn.EndedAt.Equal(paid))
		require.Empty(t, gotAnn.ChargeAfterCancelIDs)

		// Bea: zero charges at NMI -> book end stands intact.
		inBea := inAnn
		inBea.Payments = nil
		gotBea := Derive(inBea)
		require.NoError(t, ValidateDerivedInvariants(gotBea))
		require.Equal(t, models.StatusEnded, gotBea.Status)
		require.NotNil(t, gotBea.EndedAt)
		require.True(t, gotBea.EndedAt.Equal(bookEnd))

		// Dee: imported involuntary end preserves dunning_exhausted and end timestamp after read.
		deeEnd := now.Add(-12 * 24 * time.Hour)
		deeStart := now.Add(-40 * 24 * time.Hour)
		inDee := baseInput(models.CollectionPolicyNMISchedule, models.RailNMI, now)
		inDee.PriceCadence.CycleHours = 168
		inDee.PriceCadence.CycleMonths = 0
		inDee.PriceCadences = map[uuid.UUID]PriceCadence{inDee.PriceCadence.PriceID: inDee.PriceCadence}
		inDee.Facts = []Fact{
			{
				ID:          uuid.NewSHA1(uuid.NameSpaceOID, []byte("reg_313")),
				Type:        FactImportDeclared,
				EffectiveAt: deeStart,
				ImportDecl: &ImportDeclaredPayload{
					CollectionPolicy:   models.CollectionPolicyNMISchedule,
					Rail:               models.RailNMI,
					RailSubscriptionID: "sched-dee",
					PriceID:            inDee.PriceCadence.PriceID,
					ProductID:          inDee.PriceCadence.ProductID,
					Status:             models.StatusEnded,
					StartedAt:          tPtr(deeStart),
					EndedAt:            tPtr(deeEnd),
					EndReason:          &dunningReason,
				},
			},
			{ID: uuid.NewSHA1(uuid.NameSpaceOID, []byte("reg_314")), Type: FactProviderReadSettled, EffectiveAt: now, ProviderRead: &ProviderReadPayload{ReadAt: now, StartedAt: tPtr(deeStart)}},
		}
		inDee.Payments = []PaymentFact{
			{ID: uuid.NewSHA1(uuid.NameSpaceOID, []byte("reg_315")), TransactionID: "tx_d1", OccurredAt: deeStart, AmountCents: 1000, Currency: "USD", Succeeded: true},
			{ID: uuid.NewSHA1(uuid.NameSpaceOID, []byte("reg_316")), TransactionID: "tx_d2", OccurredAt: deeEnd.Add(-3 * 24 * time.Hour), AmountCents: 1000, Currency: "USD", Succeeded: true},
		}
		inDee.Observations = []ObservationFact{
			{ID: uuid.NewSHA1(uuid.NameSpaceOID, []byte("reg_317")), ObservedAt: now, Status: ObsStatusCanceled, Source: "probe"},
		}
		gotDee := Derive(inDee)
		require.NoError(t, ValidateDerivedInvariants(gotDee))
		require.Equal(t, models.StatusEnded, gotDee.Status)
		require.NotNil(t, gotDee.EndReason)
		require.Equal(t, models.EndReasonDunningExhausted, *gotDee.EndReason)
		require.NotNil(t, gotDee.EndedAt)
		require.True(t, gotDee.EndedAt.Equal(deeEnd))
		require.Empty(t, gotDee.ChargeAfterCancelIDs)
	})
}

func TestCycleMathRegressions(t *testing.T) {
	t.Run("accepted_provider_terms_outrank_stale_catalog_intro_cadence", func(t *testing.T) {
		start := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
		due := start.Add(14 * 24 * time.Hour)
		deferredNext := due.Add(14 * 24 * time.Hour)
		wantEnd := due.Add(7 * 24 * time.Hour)
		now := due.Add(25 * time.Hour)

		in := baseInput(models.CollectionPolicyNMISchedule, models.RailNMI, now)
		// Stale catalog metadata still reports 14d intro interval.
		in.PriceCadence.CycleHours = 14 * 24
		in.PriceCadence.CycleMonths = 0
		in.PriceCadences = map[uuid.UUID]PriceCadence{in.PriceCadence.PriceID: in.PriceCadence}
		in.Facts = []Fact{
			{
				ID:          uuid.NewSHA1(uuid.NameSpaceOID, []byte("reg_318")),
				Type:        FactProviderTermsObserved,
				EffectiveAt: start,
				Terms: &ProviderTermsPayload{
					Source:   "nmi_schedule",
					PriceID:  in.PriceCadence.PriceID,
					Amount:   10_000_000,
					Currency: "USD",
					Hours:    7 * 24,
					AnchorAt: due,
					DueAt:    due,
				},
			},
			{ID: uuid.NewSHA1(uuid.NameSpaceOID, []byte("reg_319")), Type: FactProviderReadSettled, EffectiveAt: now, ProviderRead: &ProviderReadPayload{ReadAt: now, StartedAt: tPtr(start)}},
		}
		invIntro := uuid.NewSHA1(uuid.NameSpaceOID, []byte("reg_320"))
		invRenew := uuid.NewSHA1(uuid.NameSpaceOID, []byte("reg_321"))
		in.Invoices = []InvoiceFact{
			{ID: invIntro, EffectiveAt: start, Status: "paid", Origin: "subscription", BillKind: "initial", PeriodStartsAt: tPtr(start), PeriodEndsAt: tPtr(due), PaidAt: tPtr(start)},
			{ID: invRenew, EffectiveAt: due, Status: "paid", Origin: "subscription", BillKind: "renewal", PeriodStartsAt: tPtr(due), PeriodEndsAt: tPtr(wantEnd), PaidAt: tPtr(due)},
		}
		in.Payments = []PaymentFact{
			{ID: uuid.NewSHA1(uuid.NameSpaceOID, []byte("reg_322")), InvoiceID: &invIntro, TransactionID: "tx_intro", OccurredAt: start, AmountCents: 200, Currency: "USD", Succeeded: true},
			{ID: uuid.NewSHA1(uuid.NameSpaceOID, []byte("reg_323")), InvoiceID: &invRenew, TransactionID: "tx_renew", OccurredAt: due, AmountCents: 1000, Currency: "USD", Succeeded: true},
		}
		in.Observations = []ObservationFact{
			{ID: uuid.NewSHA1(uuid.NameSpaceOID, []byte("reg_324")), ObservedAt: now, Status: ObsStatusActive, NextBillingAt: tPtr(deferredNext), IntervalDays: 7, Source: "probe"},
		}

		got := Derive(in)
		require.NoError(t, ValidateDerivedInvariants(got))
		require.Equal(t, models.StatusActive, got.Status)
		require.NotNil(t, got.CurrentPeriodStartsAt)
		require.True(t, got.CurrentPeriodStartsAt.Equal(due))
		require.NotNil(t, got.CurrentPeriodEndsAt)
		require.True(t, got.CurrentPeriodEndsAt.Equal(wantEnd), "got %s want %s", got.CurrentPeriodEndsAt, wantEnd)
	})

	t.Run("month_end_decline_and_late_retry_preserve_31st_boundary", func(t *testing.T) {
		dec31 := time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC)
		jan31 := time.Date(2027, 1, 31, 0, 0, 0, 0, time.UTC)
		feb28 := time.Date(2027, 2, 28, 0, 0, 0, 0, time.UTC)
		mar2 := feb28.Add(2 * 24 * time.Hour)
		mar31 := time.Date(2027, 3, 31, 0, 0, 0, 0, time.UTC)
		now := mar2.Add(time.Hour)

		in := baseInput(models.CollectionPolicyNMISchedule, models.RailNMI, now)
		in.PriceCadence.CycleHours = 0
		in.PriceCadence.CycleMonths = 1
		in.PriceCadences = map[uuid.UUID]PriceCadence{in.PriceCadence.PriceID: in.PriceCadence}
		in.Facts = []Fact{
			{
				ID:          uuid.NewSHA1(uuid.NameSpaceOID, []byte("reg_325")),
				Type:        FactProviderTermsObserved,
				EffectiveAt: dec31,
				Terms: &ProviderTermsPayload{
					Source:   "nmi_schedule",
					PriceID:  in.PriceCadence.PriceID,
					Amount:   10_000_000,
					Currency: "USD",
					Months:   1,
					AnchorAt: jan31,
					DueAt:    jan31,
				},
			},
		}
		inv1 := uuid.NewSHA1(uuid.NameSpaceOID, []byte("reg_326"))
		inv2 := uuid.NewSHA1(uuid.NameSpaceOID, []byte("reg_327"))
		in.Invoices = []InvoiceFact{
			{ID: inv1, EffectiveAt: jan31, Status: "paid", Origin: "subscription", BillKind: "renewal", PeriodStartsAt: tPtr(jan31), PeriodEndsAt: tPtr(feb28), PaidAt: tPtr(jan31.Add(time.Hour))},
			{ID: inv2, EffectiveAt: feb28, Status: "paid", Origin: "subscription", BillKind: "renewal", PeriodStartsAt: tPtr(feb28), PeriodEndsAt: tPtr(mar31), PaidAt: tPtr(mar2)},
		}
		in.Payments = []PaymentFact{
			{ID: uuid.NewSHA1(uuid.NameSpaceOID, []byte("reg_328")), TransactionID: "tx_dec31", OccurredAt: dec31, AmountCents: 1000, Currency: "USD", Succeeded: true},
			{ID: uuid.NewSHA1(uuid.NameSpaceOID, []byte("reg_329")), InvoiceID: &inv1, TransactionID: "tx_jan31", OccurredAt: jan31.Add(time.Hour), AmountCents: 1000, Currency: "USD", Succeeded: true},
			{ID: uuid.NewSHA1(uuid.NameSpaceOID, []byte("reg_330")), InvoiceID: &inv2, TransactionID: "tx_mar2", OccurredAt: mar2, AmountCents: 1000, Currency: "USD", Succeeded: true},
		}
		in.Attempts = []AttemptFact{
			{ID: uuid.NewSHA1(uuid.NameSpaceOID, []byte("reg_331")), InvoiceID: &inv2, AttemptedAt: feb28.Add(time.Hour), Kind: "rebill", Outcome: "declined", Rail: string(models.RailNMI), FailureCode: "202", ProviderSchedule: true, PeriodStartsAt: tPtr(feb28)},
		}

		got := Derive(in)
		require.NoError(t, ValidateDerivedInvariants(got))
		require.Equal(t, models.StatusActive, got.Status)
		require.NotNil(t, got.CurrentPeriodStartsAt)
		require.True(t, got.CurrentPeriodStartsAt.Equal(feb28))
		require.NotNil(t, got.CurrentPeriodEndsAt)
		require.True(t, got.CurrentPeriodEndsAt.Equal(mar31), "got %s want %s", got.CurrentPeriodEndsAt, mar31)
	})
}

func TestDerivationFixesBatch(t *testing.T) {
	t.Run("observation_same_timestamp_tiebreak_by_id", func(t *testing.T) {
		now := time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC)
		start := now.Add(-10 * 24 * time.Hour)
		next := now.Add(20 * 24 * time.Hour)
		lowID := uuid.MustParse("00000000-0000-0000-0000-000000000001")
		highID := uuid.MustParse("00000000-0000-0000-0000-000000000002")

		in := baseInput(models.CollectionPolicyProvider, models.RailStripe, now)
		in.Observations = []ObservationFact{
			{ID: highID, ObservedAt: now, Status: ObsStatusActive, PeriodStartsAt: tPtr(start), NextBillingAt: tPtr(next), Source: "probe"},
			{ID: lowID, ObservedAt: now, Status: ObsStatusPastDue, PeriodStartsAt: tPtr(start), NextBillingAt: tPtr(next), Source: "probe"},
		}
		got := Derive(in)
		require.NoError(t, ValidateDerivedInvariants(got))
		require.Equal(t, models.StatusActive, got.Status)
	})

	t.Run("nmi_pre_schedule_invoice_and_uninvoiced_alignment", func(t *testing.T) {
		start := time.Date(2026, 10, 1, 14, 30, 0, 0, time.UTC)
		introEnd := time.Date(2026, 10, 3, 0, 0, 0, 0, time.UTC)
		catalogEnd := start.Add(30 * 24 * time.Hour)
		now := start.Add(12 * time.Hour)

		// 1. 2-day intro on 30-day catalog cycle with provider_pre_schedule invoice aligns both invoice and payment spans
		// even when the caller pre-populated raw invoice PeriodEndsAt onto PaymentFact.
		invInit := uuid.NewSHA1(uuid.NameSpaceOID, []byte("fix_inv_init"))
		in := baseInput(models.CollectionPolicyNMISchedule, models.RailNMI, now)
		in.Invoices = []InvoiceFact{
			{
				ID:             invInit,
				EffectiveAt:    start,
				Status:         "paid",
				Origin:         "subscription",
				SourceKind:     "provider_pre_schedule",
				BillKind:       "initial",
				PeriodStartsAt: tPtr(start),
				PeriodEndsAt:   tPtr(catalogEnd),
				PaidAt:         tPtr(start),
			},
		}
		in.Payments = []PaymentFact{
			{ID: uuid.NewSHA1(uuid.NameSpaceOID, []byte("fix_pay_init")), InvoiceID: &invInit, TransactionID: "tx_intro", OccurredAt: start, AmountCents: 200, Currency: "USD", Succeeded: true, PeriodStartsAt: tPtr(start), PeriodEndsAt: tPtr(catalogEnd)},
		}
		in.Observations = []ObservationFact{
			{ID: uuid.NewSHA1(uuid.NameSpaceOID, []byte("fix_obs_init")), ObservedAt: start.Add(time.Minute), Status: ObsStatusActive, NextBillingAt: tPtr(introEnd), IntervalDays: 30, Source: "probe"},
		}

		got := Derive(in)
		require.NoError(t, ValidateDerivedInvariants(got))
		require.Equal(t, models.StatusActive, got.Status)
		require.NotNil(t, got.CurrentPeriodEndsAt)
		require.True(t, got.CurrentPeriodEndsAt.Equal(introEnd), "got %s want %s", got.CurrentPeriodEndsAt, introEnd)

		// 2. Second payment lands at introEnd (00:00) with UTC-midnight truncated next_billing_at; initial invoice clamps to termsDueAt.
		renewPayAt := introEnd.Add(6 * time.Hour)
		renewTruncEnd := renewPayAt.Add(30 * 24 * time.Hour).Truncate(24 * time.Hour)
		in.Now = renewPayAt.Add(time.Hour)
		in.Facts = append(in.Facts, Fact{
			ID:          uuid.NewSHA1(uuid.NameSpaceOID, []byte("fix_terms_init")),
			Type:        FactProviderTermsObserved,
			EffectiveAt: start,
			Terms: &ProviderTermsPayload{
				Source:   "nmi_schedule",
				PriceID:  in.PriceCadence.PriceID,
				Amount:   1999,
				Currency: "USD",
				Hours:    720,
				DueAt:    introEnd,
			},
		})
		in.Payments = append(in.Payments, PaymentFact{
			ID:            uuid.NewSHA1(uuid.NameSpaceOID, []byte("fix_pay_renew")),
			TransactionID: "tx_renew",
			OccurredAt:    renewPayAt,
			AmountCents:   1999,
			Currency:      "USD",
			Succeeded:     true,
		})
		in.Observations = append(in.Observations, ObservationFact{
			ID:            uuid.NewSHA1(uuid.NameSpaceOID, []byte("fix_obs_renew")),
			ObservedAt:    renewPayAt.Add(time.Minute),
			Status:        ObsStatusActive,
			NextBillingAt: tPtr(renewTruncEnd),
			IntervalDays:  30,
			Source:        "probe",
		})
		got2 := Derive(in)
		require.NoError(t, ValidateDerivedInvariants(got2))
		require.NotNil(t, got2.CurrentPeriodEndsAt)
		require.True(t, got2.CurrentPeriodEndsAt.Equal(renewTruncEnd), "got %s want %s", got2.CurrentPeriodEndsAt, renewTruncEnd)
		for _, sp := range got2.PaidSpans {
			if sp.InvoiceID != nil && *sp.InvoiceID == invInit {
				require.True(t, sp.End.Equal(introEnd), "initial pre_schedule span should clamp to introEnd, got %s", sp.End)
			}
		}

		// 3. Undated import with 2 payments adopts NextBillingAt > end.
		impStart := time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)
		impPay2 := impStart.Add(30 * 24 * time.Hour)
		impNext := impPay2.Add(60 * 24 * time.Hour)
		inImp := baseInput(models.CollectionPolicyNMISchedule, models.RailNMI, impPay2.Add(5*24*time.Hour))
		inImp.Facts = []Fact{
			{
				ID:          uuid.NewSHA1(uuid.NameSpaceOID, []byte("fix_imp_decl")),
				Type:        FactImportDeclared,
				EffectiveAt: impStart,
				ImportDecl: &ImportDeclaredPayload{
					CollectionPolicy:   models.CollectionPolicyNMISchedule,
					Rail:               models.RailNMI,
					RailSubscriptionID: "sched-undated",
					PriceID:            inImp.PriceCadence.PriceID,
					ProductID:          inImp.PriceCadence.ProductID,
					Status:             models.StatusActive,
				},
			},
		}
		inImp.Payments = []PaymentFact{
			{ID: uuid.NewSHA1(uuid.NameSpaceOID, []byte("fix_imp_p1")), TransactionID: "tx_imp1", OccurredAt: impStart, AmountCents: 1000, Currency: "USD", Succeeded: true},
			{ID: uuid.NewSHA1(uuid.NameSpaceOID, []byte("fix_imp_p2")), TransactionID: "tx_imp2", OccurredAt: impPay2, AmountCents: 1000, Currency: "USD", Succeeded: true},
		}
		inImp.Observations = []ObservationFact{
			{ID: uuid.NewSHA1(uuid.NameSpaceOID, []byte("fix_imp_obs")), ObservedAt: impPay2.Add(time.Hour), Status: ObsStatusActive, NextBillingAt: tPtr(impNext), IntervalDays: 30, Source: "probe"},
		}
		gotImp := Derive(inImp)
		require.NoError(t, ValidateDerivedInvariants(gotImp))
		require.NotNil(t, gotImp.CurrentPeriodEndsAt)
		require.True(t, gotImp.CurrentPeriodEndsAt.Equal(impNext), "got %s want %s", gotImp.CurrentPeriodEndsAt, impNext)
	})

	t.Run("imported_cape_retains_provisional_span_after_provider_read_when_no_other_spans", func(t *testing.T) {
		now := time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC)
		start := now.Add(-10 * 24 * time.Hour)
		end := now.Add(20 * 24 * time.Hour)

		in := baseInput(models.CollectionPolicyNMISchedule, models.RailNMI, now)
		in.Facts = []Fact{
			{
				ID:          uuid.NewSHA1(uuid.NameSpaceOID, []byte("fix_cape_imp")),
				Type:        FactImportDeclared,
				EffectiveAt: start,
				ImportDecl: &ImportDeclaredPayload{
					CollectionPolicy:   models.CollectionPolicyNMISchedule,
					Rail:               models.RailNMI,
					RailSubscriptionID: "sched-cape",
					PriceID:            in.PriceCadence.PriceID,
					ProductID:          in.PriceCadence.ProductID,
					Status:             models.StatusActive,
					StartedAt:          tPtr(start),
					PeriodStart:        tPtr(start),
					PeriodEnd:          tPtr(end),
					CanceledAt:         tPtr(now.Add(-24 * time.Hour)),
					CancelAtPeriodEnd:  true,
				},
			},
			{
				ID:           uuid.NewSHA1(uuid.NameSpaceOID, []byte("fix_cape_read")),
				Type:         FactProviderReadSettled,
				EffectiveAt:  now,
				ProviderRead: &ProviderReadPayload{ReadAt: now, StartedAt: tPtr(start)},
			},
		}
		got := Derive(in)
		require.NoError(t, ValidateDerivedInvariants(got))
		require.Equal(t, models.StatusActive, got.Status)
		require.True(t, got.CancelAtPeriodEnd)
		require.NotNil(t, got.CurrentPeriodEndsAt)
		require.True(t, got.CurrentPeriodEndsAt.Equal(end))
	})

	t.Run("engine_and_nmi_card_advice_populates_advice_reason_and_guards_stale_call_issuer", func(t *testing.T) {
		start := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
		due := start.Add(30 * 24 * time.Hour)
		now := due.Add(2 * time.Hour)

		// Engine with card advice during dunning enters WaitPaymentMethod with AdviceReason.
		inEng := baseInput(models.CollectionPolicyEngine, models.RailNMI, now)
		inEng.RailSubscriptionID = ""
		inEng.Payments = []PaymentFact{
			{ID: uuid.NewSHA1(uuid.NameSpaceOID, []byte("fix_adv_p1")), TransactionID: "tx_1", OccurredAt: start, AmountCents: 1999, Currency: "USD", Succeeded: true},
		}
		inEng.Facts = []Fact{
			{ID: uuid.NewSHA1(uuid.NameSpaceOID, []byte("fix_adv_f1")), Type: FactCardAdviceObserved, EffectiveAt: due.Add(time.Minute), CardAdvice: &CardAdvicePayload{Reason: billing.DeclineInvalidAccount}},
		}
		gotEng := Derive(inEng)
		require.NoError(t, ValidateDerivedInvariants(gotEng))
		require.Equal(t, models.StatusPastDue, gotEng.Status)
		require.NotNil(t, gotEng.Dunning)
		require.Equal(t, collection.WaitPaymentMethod, gotEng.Dunning.Wait)
		require.Equal(t, billing.DeclineInvalidAccount, gotEng.Dunning.AdviceReason)
		require.Nil(t, gotEng.Dunning.NextAttemptAt)

		// Stale DeclineCallIssuer predating latest settled payment is ignored.
		inStale := baseInput(models.CollectionPolicyEngine, models.RailNMI, now)
		inStale.RailSubscriptionID = ""
		inStale.Payments = []PaymentFact{
			{ID: uuid.NewSHA1(uuid.NameSpaceOID, []byte("fix_adv_p2")), TransactionID: "tx_2", OccurredAt: start, AmountCents: 1999, Currency: "USD", Succeeded: true},
		}
		inStale.Facts = []Fact{
			{ID: uuid.NewSHA1(uuid.NameSpaceOID, []byte("fix_adv_f2")), Type: FactCardAdviceObserved, EffectiveAt: start.Add(-time.Hour), CardAdvice: &CardAdvicePayload{Reason: billing.DeclineCallIssuer}},
		}
		gotStale := Derive(inStale)
		require.NoError(t, ValidateDerivedInvariants(gotStale))
		require.Equal(t, models.StatusActive, gotStale.Status)
		require.Nil(t, gotStale.Dunning)

		// NMI schedule already open in resumed_backlog transitions to awaiting_method
		// and emits IntentNMISchedulePause when FactCardAdviceObserved arrives.
		nmiNow := due.Add(20 * 24 * time.Hour)
		resumedAt := nmiNow.Add(-24 * time.Hour)
		inNMI := baseInput(models.CollectionPolicyNMISchedule, models.RailNMI, nmiNow)
		inNMI.Payments = []PaymentFact{
			{ID: uuid.NewSHA1(uuid.NameSpaceOID, []byte("fix_adv_nmi_p1")), TransactionID: "tx_nmi_1", OccurredAt: start, AmountCents: 1999, Currency: "USD", Succeeded: true},
		}
		inNMI.Facts = []Fact{
			{
				ID:          uuid.NewSHA1(uuid.NameSpaceOID, []byte("fix_adv_nmi_resumed")),
				Type:        FactCollectionResumed,
				EffectiveAt: resumedAt,
				CollectionResumed: &CollectionResumedPayload{
					Due:       due,
					ResumedAt: &resumedAt,
				},
			},
			{
				ID:          uuid.NewSHA1(uuid.NameSpaceOID, []byte("fix_adv_nmi_advice")),
				Type:        FactCardAdviceObserved,
				EffectiveAt: nmiNow,
				CardAdvice:  &CardAdvicePayload{Reason: billing.DeclineReason("payment_method_unusable")},
			},
		}
		gotNMI := Derive(inNMI)
		require.NoError(t, ValidateDerivedInvariants(gotNMI))
		require.Equal(t, models.StatusPastDue, gotNMI.Status)
		require.NotNil(t, gotNMI.Dunning)
		require.Equal(t, collection.WaitPaymentMethod, gotNMI.Dunning.Wait)
		require.NotNil(t, gotNMI.DunningState)
		require.Equal(t, models.DunningStateAwaitingMethod, *gotNMI.DunningState)
		require.Nil(t, gotNMI.Dunning.NextAttemptAt)
		require.NotNil(t, gotNMI.Dunning.EndsAt)
		pauseIntent := findIntent(gotNMI.DesiredIntents, IntentNMISchedulePause)
		require.NotNil(t, pauseIntent)
		require.True(t, pauseIntent.Pause)
	})

	t.Run("provider_dunning_mirror_grace_window_and_post_grace_exit", func(t *testing.T) {
		jan1 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		feb1 := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
		mar1 := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
		obsAt := feb1.Add(time.Hour)
		now := feb1.Add(10 * time.Hour)

		// Stripe past_due enters past_due even with prior paid invoice covering feb1, and anchors graceEnd to obsAt+48h.
		inStripe := baseInput(models.CollectionPolicyProvider, models.RailStripe, now)
		inStripe.PriceCadence.CycleHours = 0
		inStripe.PriceCadence.CycleMonths = 1
		inStripe.Payments = []PaymentFact{
			{ID: uuid.NewSHA1(uuid.NameSpaceOID, []byte("fix_mir_p1")), TransactionID: "in_paid", OccurredAt: jan1, AmountCents: 900, Currency: "USD", Succeeded: true, PeriodStartsAt: tPtr(jan1), PeriodEndsAt: tPtr(feb1)},
		}
		inStripe.Observations = []ObservationFact{
			{ID: uuid.NewSHA1(uuid.NameSpaceOID, []byte("fix_mir_o1")), ObservedAt: obsAt, Status: ObsStatusPastDue, PeriodStartsAt: tPtr(jan1), NextBillingAt: tPtr(feb1), Source: "probe"},
		}
		gotInGrace := Derive(inStripe)
		require.NoError(t, ValidateDerivedInvariants(gotInGrace))
		require.Equal(t, models.StatusPastDue, gotInGrace.Status)
		require.NotNil(t, gotInGrace.Dunning)
		require.NotNil(t, gotInGrace.Dunning.EndsAt)
		require.True(t, gotInGrace.Dunning.EndsAt.Equal(obsAt.Add(PeriodGrace)))

		// Once grace passes and a repeat probe returns the unchanged past_due period, exit past_due into Active + UnverifiedRisk.
		afterGrace := obsAt.Add(PeriodGrace + time.Minute)
		inStripe.Now = afterGrace
		inStripe.Observations = append(inStripe.Observations, ObservationFact{
			ID: uuid.NewSHA1(uuid.NameSpaceOID, []byte("fix_mir_o2")), ObservedAt: afterGrace, Status: ObsStatusPastDue, PeriodStartsAt: tPtr(jan1), NextBillingAt: tPtr(feb1), Source: "probe",
		})
		gotAfterGrace := Derive(inStripe)
		require.NoError(t, ValidateDerivedInvariants(gotAfterGrace))
		require.Equal(t, models.StatusActive, gotAfterGrace.Status)
		require.Nil(t, gotAfterGrace.Dunning)
		require.True(t, gotAfterGrace.UnverifiedRisk)

		// Genuine Stripe past_due for next period anchors graceEnd to laterOf(due, obs.ObservedAt)+PeriodGrace.
		inGenuine := baseInput(models.CollectionPolicyProvider, models.RailStripe, now)
		inGenuine.PriceCadence.CycleHours = 0
		inGenuine.PriceCadence.CycleMonths = 1
		inGenuine.Observations = []ObservationFact{
			{ID: uuid.NewSHA1(uuid.NameSpaceOID, []byte("fix_mir_o3")), ObservedAt: jan1, Status: ObsStatusActive, PeriodStartsAt: tPtr(jan1), NextBillingAt: tPtr(feb1), Source: "probe"},
			{ID: uuid.NewSHA1(uuid.NameSpaceOID, []byte("fix_mir_o4")), ObservedAt: obsAt, Status: ObsStatusPastDue, PeriodStartsAt: tPtr(feb1), NextBillingAt: tPtr(mar1), Source: "probe"},
		}
		gotGen := Derive(inGenuine)
		require.NoError(t, ValidateDerivedInvariants(gotGen))
		require.Equal(t, models.StatusPastDue, gotGen.Status)
		require.NotNil(t, gotGen.Dunning)
		require.NotNil(t, gotGen.Dunning.EndsAt)
		require.True(t, gotGen.Dunning.EndsAt.Equal(obsAt.Add(PeriodGrace)))

		// CCBill RenewalFailure mirrors past_due within due+48h and exits into Active + UnverifiedRisk once due+48h passes.
		inCC := baseInput(models.CollectionPolicyProvider, models.RailCCBill, feb1.Add(time.Hour))
		inCC.PriceCadence.CycleHours = 0
		inCC.PriceCadence.CycleMonths = 1
		inCC.Payments = []PaymentFact{
			{ID: uuid.NewSHA1(uuid.NameSpaceOID, []byte("fix_cc_p1")), TransactionID: "cc_paid", OccurredAt: jan1, AmountCents: 1000, Currency: "USD", Succeeded: true, PeriodStartsAt: tPtr(jan1), PeriodEndsAt: tPtr(feb1)},
		}
		inCC.Facts = []Fact{
			{ID: uuid.NewSHA1(uuid.NameSpaceOID, []byte("fix_cc_r1")), Type: FactProviderReadSettled, EffectiveAt: jan1.Add(time.Hour), ProviderRead: &ProviderReadPayload{ReadAt: jan1.Add(time.Hour)}},
		}
		inCC.Attempts = []AttemptFact{
			{ID: uuid.NewSHA1(uuid.NameSpaceOID, []byte("fix_cc_a1")), AttemptedAt: feb1.Add(time.Hour), Kind: "rebill", Outcome: "declined", Rail: string(models.RailCCBill), FailureCode: "BE-140", ProviderSchedule: true},
		}
		gotCCIn := Derive(inCC)
		require.NoError(t, ValidateDerivedInvariants(gotCCIn))
		require.Equal(t, models.StatusPastDue, gotCCIn.Status)
		inCC.Now = feb1.Add(PeriodGrace + time.Minute)
		gotCCOut := Derive(inCC)
		require.NoError(t, ValidateDerivedInvariants(gotCCOut))
		require.Equal(t, models.StatusActive, gotCCOut.Status)
		require.Nil(t, gotCCOut.Dunning)
		require.True(t, gotCCOut.UnverifiedRisk)
	})

	t.Run("nmi_expired_window_provider_only_declines_and_no_provider_soft_exhaustion", func(t *testing.T) {
		start := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)
		due := start.Add(7 * 24 * time.Hour)
		now := due.Add(14 * 24 * time.Hour) // Well past weekly dunning window (3d), < 6 months.

		// 1. Expired window with only ProviderSchedule soft declines and no live future obs stays Active + UnverifiedRisk.
		in := baseInput(models.CollectionPolicyNMISchedule, models.RailNMI, now)
		in.PriceCadence.CycleHours = 168
		in.PriceCadence.CycleMonths = 0
		in.Facts = []Fact{
			{ID: uuid.NewSHA1(uuid.NameSpaceOID, []byte("fix_nmi_r1")), Type: FactProviderReadSettled, EffectiveAt: now, ProviderRead: &ProviderReadPayload{ReadAt: now, StartedAt: tPtr(start)}},
		}
		in.Payments = []PaymentFact{
			{ID: uuid.NewSHA1(uuid.NameSpaceOID, []byte("fix_nmi_p1")), TransactionID: "tx_init", OccurredAt: start, AmountCents: 1000, Currency: "USD", Succeeded: true},
		}
		in.Attempts = []AttemptFact{
			{ID: uuid.NewSHA1(uuid.NameSpaceOID, []byte("fix_nmi_a1")), AttemptedAt: due.Add(time.Hour), Kind: "rebill", Outcome: "declined", Rail: string(models.RailNMI), FailureCode: "202", ProviderSchedule: true, PeriodStartsAt: tPtr(due)},
		}
		got := Derive(in)
		require.NoError(t, ValidateDerivedInvariants(got))
		require.Equal(t, models.StatusActive, got.Status)
		require.True(t, got.UnverifiedRisk)
		require.Nil(t, got.Dunning)

		// 2. Within window, 3 ProviderSchedule soft declines exhaust the counter but never grant CertaintyDunningExhausted.
		inInWin := in
		inInWin.Now = due.Add(50 * time.Hour)
		inInWin.Attempts = []AttemptFact{
			{ID: uuid.NewSHA1(uuid.NameSpaceOID, []byte("fix_nmi_s1")), AttemptedAt: due.Add(time.Hour), Kind: "rebill", Outcome: "declined", Rail: string(models.RailNMI), FailureCode: "202", ProviderSchedule: true, PeriodStartsAt: tPtr(due)},
			{ID: uuid.NewSHA1(uuid.NameSpaceOID, []byte("fix_nmi_s2")), AttemptedAt: due.Add(25 * time.Hour), Kind: "rebill", Outcome: "declined", Rail: string(models.RailNMI), FailureCode: "202", ProviderSchedule: true, PeriodStartsAt: tPtr(due)},
			{ID: uuid.NewSHA1(uuid.NameSpaceOID, []byte("fix_nmi_s3")), AttemptedAt: due.Add(49 * time.Hour), Kind: "rebill", Outcome: "declined", Rail: string(models.RailNMI), FailureCode: "202", ProviderSchedule: true, PeriodStartsAt: tPtr(due)},
		}
		gotInWin := Derive(inInWin)
		require.NoError(t, ValidateDerivedInvariants(gotInWin))
		require.Equal(t, models.StatusPastDue, gotInWin.Status)
		require.NotNil(t, gotInWin.TerminalHold)
		require.True(t, gotInWin.TerminalHold.Held)
		require.NotNil(t, gotInWin.Dunning)
		require.Empty(t, gotInWin.Dunning.TerminalCertainty)
	})

	t.Run("keep_canceled_checked_before_cancel_boundary_and_apply_cancel_uses_period_end", func(t *testing.T) {
		start := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
		end1 := start.Add(30 * 24 * time.Hour)
		end2 := end1.Add(30 * 24 * time.Hour)
		cancelAt := end1.Add(time.Hour)
		now := cancelAt.Add(time.Hour)

		// KeepCanceled payment with EvidenceAt <= cancelBoundary (after cancel's EffectiveAt) extends EndedAt to end2.
		inKC := baseInput(models.CollectionPolicyEngine, models.RailNMI, now)
		inKC.RailSubscriptionID = ""
		inKC.Facts = []Fact{
			{
				ID:          uuid.NewSHA1(uuid.NameSpaceOID, []byte("fix_kc_open")),
				Type:        FactOpeningAgreement,
				EffectiveAt: start,
				Opening: &OpeningAgreementPayload{
					CollectionPolicy: models.CollectionPolicyEngine,
					Rail:             models.RailNMI,
					PriceID:          inKC.PriceCadence.PriceID,
					ProductID:        inKC.PriceCadence.ProductID,
					PeriodStart:      tPtr(start),
					PeriodEnd:        tPtr(end1),
				},
			},
			{
				ID:          uuid.NewSHA1(uuid.NameSpaceOID, []byte("fix_kc_cancel")),
				Type:        FactCancelRequested,
				EffectiveAt: cancelAt.Add(-time.Minute),
				Cancel:      &CancelRequestPayload{Reason: models.EndReasonUser, Immediate: false, CanceledAt: tPtr(cancelAt), EndedAt: tPtr(cancelAt)},
			},
		}
		inKC.Payments = []PaymentFact{
			{
				ID:             uuid.NewSHA1(uuid.NameSpaceOID, []byte("fix_kc_pay")),
				TransactionID:  "tx_inflight",
				OccurredAt:     cancelAt,
				AmountCents:    1999,
				Currency:       "USD",
				Succeeded:      true,
				PeriodStartsAt: tPtr(end1),
				PeriodEndsAt:   tPtr(end2),
				KeepCanceled:   true,
			},
		}
		gotKC := Derive(inKC)
		require.NoError(t, ValidateDerivedInvariants(gotKC))
		require.Equal(t, models.StatusEnded, gotKC.Status)
		require.NotNil(t, gotKC.EndedAt)
		require.True(t, gotKC.EndedAt.Equal(end2), "got %s want %s", gotKC.EndedAt, end2)

		// applyCancel with non-immediate ExplicitEndedAt earlier than CurrentPeriodEndsAt still incorporates CurrentPeriodEndsAt.
		explicitEnd := start.Add(10 * 24 * time.Hour)
		inExp := baseInput(models.CollectionPolicyEngine, models.RailNMI, now)
		inExp.RailSubscriptionID = ""
		inExp.Facts = []Fact{
			{
				ID:          uuid.NewSHA1(uuid.NameSpaceOID, []byte("fix_exp_open")),
				Type:        FactOpeningAgreement,
				EffectiveAt: start,
				Opening: &OpeningAgreementPayload{
					CollectionPolicy: models.CollectionPolicyEngine,
					Rail:             models.RailNMI,
					PriceID:          inExp.PriceCadence.PriceID,
					ProductID:        inExp.PriceCadence.ProductID,
					PeriodStart:      tPtr(start),
					PeriodEnd:        tPtr(end1),
				},
			},
			{
				ID:          uuid.NewSHA1(uuid.NameSpaceOID, []byte("fix_exp_cancel")),
				Type:        FactCancelRequested,
				EffectiveAt: explicitEnd,
				Cancel:      &CancelRequestPayload{Reason: models.EndReasonUser, Immediate: false, EndedAt: tPtr(explicitEnd)},
			},
		}
		gotExp := Derive(inExp)
		require.NoError(t, ValidateDerivedInvariants(gotExp))
		require.Equal(t, models.StatusEnded, gotExp.Status)
		require.NotNil(t, gotExp.EndedAt)
		require.True(t, gotExp.EndedAt.Equal(end1), "got %s want %s", gotExp.EndedAt, end1)
	})

	t.Run("nmi_cape_deletion_scheduled_at_subtracts_safety_margin_clamped_to_canceled_at", func(t *testing.T) {
		start := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
		end := start.Add(30 * 24 * time.Hour)

		// Far period end -> DeletionScheduledAt = end - 48h.
		cancelFar := start.Add(5 * 24 * time.Hour)
		inFar := baseInput(models.CollectionPolicyNMISchedule, models.RailNMI, cancelFar.Add(time.Hour))
		inFar.Payments = []PaymentFact{
			{ID: uuid.NewSHA1(uuid.NameSpaceOID, []byte("fix_del_p1")), TransactionID: "tx_1", OccurredAt: start, AmountCents: 1999, Currency: "USD", Succeeded: true},
		}
		inFar.Facts = []Fact{
			{ID: uuid.NewSHA1(uuid.NameSpaceOID, []byte("fix_del_c1")), Type: FactCancelRequested, EffectiveAt: cancelFar, Cancel: &CancelRequestPayload{Reason: models.EndReasonUser}},
		}
		gotFar := Derive(inFar)
		require.NoError(t, ValidateDerivedInvariants(gotFar))
		require.True(t, gotFar.CancelAtPeriodEnd)
		require.NotNil(t, gotFar.DeletionScheduledAt)
		require.True(t, gotFar.DeletionScheduledAt.Equal(end.Add(-48*time.Hour)))

		// Period end within 48h of CanceledAt -> clamped to CanceledAt.
		cancelNear := end.Add(-12 * time.Hour)
		inNear := inFar
		inNear.Now = cancelNear.Add(time.Hour)
		inNear.Facts = []Fact{
			{ID: uuid.NewSHA1(uuid.NameSpaceOID, []byte("fix_del_c2")), Type: FactCancelRequested, EffectiveAt: cancelNear, Cancel: &CancelRequestPayload{Reason: models.EndReasonUser}},
		}
		gotNear := Derive(inNear)
		require.NoError(t, ValidateDerivedInvariants(gotNear))
		require.True(t, gotNear.CancelAtPeriodEnd)
		require.NotNil(t, gotNear.DeletionScheduledAt)
		require.True(t, gotNear.DeletionScheduledAt.Equal(cancelNear))
	})

	t.Run("provider_immediate_cancel_non_ccbill_ends_at_canceled_at", func(t *testing.T) {
		start := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
		end := start.Add(30 * 24 * time.Hour)
		cancelAt := start.Add(10 * 24 * time.Hour)
		now := cancelAt.Add(time.Hour)

		// Unscheduled Stripe deletion (no prior CancelAtPeriodEnd) ends immediately at cancelAt.
		in := baseInput(models.CollectionPolicyProvider, models.RailStripe, now)
		in.Payments = []PaymentFact{
			{ID: uuid.NewSHA1(uuid.NameSpaceOID, []byte("fix_str_p1")), TransactionID: "in_str_1", OccurredAt: start, AmountCents: 900, Currency: "USD", Succeeded: true, PeriodStartsAt: tPtr(start), PeriodEndsAt: tPtr(end)},
		}
		in.Observations = []ObservationFact{
			{ID: uuid.NewSHA1(uuid.NameSpaceOID, []byte("fix_str_o1")), ObservedAt: start, Status: ObsStatusActive, PeriodStartsAt: tPtr(start), NextBillingAt: tPtr(end), Source: "probe"},
			{ID: uuid.NewSHA1(uuid.NameSpaceOID, []byte("fix_str_o2")), ObservedAt: now, Status: ObsStatusCanceled, CanceledAt: tPtr(cancelAt), KeepsPaidTime: false, Source: "probe"},
		}
		got := Derive(in)
		require.NoError(t, ValidateDerivedInvariants(got))
		require.Equal(t, models.StatusEnded, got.Status)
		require.False(t, got.CancelAtPeriodEnd)
		require.NotNil(t, got.EndedAt)
		require.True(t, got.EndedAt.Equal(cancelAt))

		// Already-scheduled CancelAtPeriodEnd preserves paid period end when Stripe confirms deletion.
		inScheduled := in
		inScheduled.Facts = []Fact{
			{ID: uuid.NewSHA1(uuid.NameSpaceOID, []byte("fix_str_cape")), Type: FactCancelRequested, EffectiveAt: start.Add(5 * 24 * time.Hour), Source: "customer", Cancel: &CancelRequestPayload{Reason: models.EndReasonUser}},
		}
		gotScheduled := Derive(inScheduled)
		require.NoError(t, ValidateDerivedInvariants(gotScheduled))
		require.Equal(t, models.StatusActive, gotScheduled.Status)
		require.True(t, gotScheduled.CancelAtPeriodEnd)
		require.NotNil(t, gotScheduled.CurrentPeriodEndsAt)
		require.True(t, gotScheduled.CurrentPeriodEndsAt.Equal(end))

		// Past-due customer cancel with sub-second timestamp vs Stripe Unix-second truncated CanceledAt keeps EndedAt = end.
		subSecCancel := cancelAt.Add(450 * time.Millisecond)
		inSubSec := baseInput(models.CollectionPolicyProvider, models.RailStripe, subSecCancel)
		inSubSec.Payments = in.Payments
		inSubSec.Facts = []Fact{
			{ID: uuid.NewSHA1(uuid.NameSpaceOID, []byte("fix_str_pastdue_cancel")), Type: FactCancelRequested, EffectiveAt: subSecCancel, Source: "customer", Cancel: &CancelRequestPayload{Reason: models.EndReasonUser, Immediate: false, CanceledAt: tPtr(subSecCancel), EndedAt: tPtr(end)}},
		}
		inSubSec.Observations = []ObservationFact{
			{ID: uuid.NewSHA1(uuid.NameSpaceOID, []byte("fix_str_pd_o1")), ObservedAt: start, Status: ObsStatusActive, PeriodStartsAt: tPtr(start), NextBillingAt: tPtr(end), Source: "probe"},
			{ID: uuid.NewSHA1(uuid.NameSpaceOID, []byte("fix_str_pd_o2")), ObservedAt: subSecCancel, Status: ObsStatusCanceled, CanceledAt: tPtr(cancelAt), KeepsPaidTime: false, Source: "probe"},
		}
		gotSubSec := Derive(inSubSec)
		require.NoError(t, ValidateDerivedInvariants(gotSubSec))
		require.Equal(t, models.StatusEnded, gotSubSec.Status)
		require.NotNil(t, gotSubSec.EndReason)
		require.Equal(t, models.EndReasonUser, *gotSubSec.EndReason)
		require.NotNil(t, gotSubSec.EndedAt)
		require.True(t, gotSubSec.EndedAt.Equal(end), "got %s want %s", gotSubSec.EndedAt, end)
	})

	t.Run("ccbill_dispute_resolving_dead_probe_beats_same_timestamp_resume", func(t *testing.T) {
		start := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
		paid := start.Add(30 * 24 * time.Hour)
		t0 := start.Add(25 * 24 * time.Hour)
		cancelDay := t0.Truncate(24 * time.Hour)

		in := baseInput(models.CollectionPolicyProvider, models.RailCCBill, t0)
		in.Payments = []PaymentFact{
			{ID: uuid.NewSHA1(uuid.NameSpaceOID, []byte("fix_ccb_p1")), TransactionID: "cc_1", OccurredAt: start, AmountCents: 1000, Currency: "USD", Succeeded: true, PeriodStartsAt: tPtr(start), PeriodEndsAt: tPtr(paid)},
		}
		in.Facts = []Fact{
			{ID: uuid.NewSHA1(uuid.NameSpaceOID, []byte("fix_ccb_res")), Type: FactResumeRequested, EffectiveAt: t0, Source: "provider"},
			{ID: uuid.NewSHA1(uuid.NameSpaceOID, []byte("fix_ccb_disp")), Type: FactNoticeDisputed, EffectiveAt: t0, Source: "provider", NoticeDisputed: &NoticeDisputedPayload{EndReason: models.EndReasonUser, Reason: "user"}},
		}
		in.Observations = []ObservationFact{
			{ID: uuid.NewSHA1(uuid.NameSpaceOID, []byte("fix_ccb_o1")), ObservedAt: t0, Status: ObsStatusCanceled, CanceledAt: tPtr(cancelDay), NextBillingAt: tPtr(paid), KeepsPaidTime: true, Source: "probe"},
		}
		got := Derive(in)
		require.NoError(t, ValidateDerivedInvariants(got))
		require.Equal(t, models.StatusEnded, got.Status)
		require.NotNil(t, got.EndReason)
		require.Equal(t, models.EndReasonUser, *got.EndReason)
		require.Equal(t, "user", got.CancelReason)
		require.NotNil(t, got.CanceledAt)
		require.True(t, got.CanceledAt.Equal(cancelDay))
		require.NotNil(t, got.EndedAt)
		require.True(t, got.EndedAt.Equal(paid))
	})

	t.Run("nmi_fix_payment_method_survives_expired_dunning_window", func(t *testing.T) {
		start := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)
		due := start.Add(7 * 24 * time.Hour)
		now := due.Add(24 * 24 * time.Hour)

		in := baseInput(models.CollectionPolicyNMISchedule, models.RailNMI, now)
		in.PriceCadence.CycleHours = 168
		in.PriceCadence.CycleMonths = 0
		in.Payments = []PaymentFact{
			{ID: uuid.NewSHA1(uuid.NameSpaceOID, []byte("fix_222_p1")), TransactionID: "tx_init", OccurredAt: start, AmountCents: 1000, Currency: "USD", Succeeded: true},
		}
		in.Attempts = []AttemptFact{
			{ID: uuid.NewSHA1(uuid.NameSpaceOID, []byte("fix_222_a1")), AttemptedAt: due.Add(time.Hour), Kind: "rebill", Outcome: "declined", Rail: string(models.RailNMI), FailureCode: "222", ProviderSchedule: true, PeriodStartsAt: tPtr(due)},
		}
		got := Derive(in)
		require.NoError(t, ValidateDerivedInvariants(got))
		require.NotNil(t, got.Dunning)
		require.Equal(t, collection.WaitPaymentMethod, got.Dunning.Wait)
	})

	t.Run("paused_nmi_inherits_provider_read_transaction_coverage", func(t *testing.T) {
		start := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
		end := start.Add(30 * 24 * time.Hour)
		now := end.Add(5 * 24 * time.Hour)

		in := baseInput(models.CollectionPolicyNMISchedule, models.RailNMI, now)
		in.Payments = []PaymentFact{
			{ID: uuid.NewSHA1(uuid.NameSpaceOID, []byte("fix_cov_p1")), TransactionID: "tx_1", OccurredAt: start, AmountCents: 1999, Currency: "USD", Succeeded: true},
		}
		in.Facts = []Fact{
			{
				ID:          uuid.NewSHA1(uuid.NameSpaceOID, []byte("fix_cov_r1")),
				Type:        FactProviderReadSettled,
				EffectiveAt: now,
				ProviderRead: &ProviderReadPayload{
					ReadAt:                 now,
					StartedAt:              tPtr(start),
					HasTransactionCoverage: true,
					TransactionWindowSince: tPtr(start),
				},
			},
		}
		in.Observations = []ObservationFact{
			{
				ID:                     uuid.NewSHA1(uuid.NameSpaceOID, []byte("fix_cov_o1")),
				ObservedAt:             now,
				Status:                 ObsStatusActive,
				Paused:                 true,
				HasTransactionCoverage: false,
				Source:                 "probe",
			},
		}
		got := Derive(in)
		require.NoError(t, ValidateDerivedInvariants(got))
		require.Equal(t, models.StatusEnded, got.Status)
		require.NotNil(t, got.EndReason)
		require.Equal(t, models.EndReasonProviderEnded, *got.EndReason)
	})

	t.Run("notice_disputed_resolved_by_probe_and_adopts_disputed_or_import_reason", func(t *testing.T) {
		start := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
		end := start.Add(30 * 24 * time.Hour)
		oldCancelAt := start.Add(5 * 24 * time.Hour)
		reactAt := start.Add(6 * 24 * time.Hour)
		disputedAt := start.Add(7 * 24 * time.Hour)

		// 1. Live probe at ObservedAt == disputedAt resolves FactNoticeDisputed (clears UnverifiedRisk).
		inLive := baseInput(models.CollectionPolicyProvider, models.RailCCBill, disputedAt.Add(time.Hour))
		inLive.Facts = []Fact{
			{ID: uuid.NewSHA1(uuid.NameSpaceOID, []byte("fix_nd_nd1")), Type: FactNoticeDisputed, EffectiveAt: disputedAt, NoticeDisputed: &NoticeDisputedPayload{EndReason: models.EndReasonUser, Reason: "disputed cancel"}},
		}
		inLive.Observations = []ObservationFact{
			{ID: uuid.NewSHA1(uuid.NameSpaceOID, []byte("fix_nd_o0")), ObservedAt: start, Status: ObsStatusActive, NextBillingAt: tPtr(end), Source: "probe"},
			{ID: uuid.NewSHA1(uuid.NameSpaceOID, []byte("fix_nd_o1")), ObservedAt: disputedAt, Status: ObsStatusActive, NextBillingAt: tPtr(end), Source: "probe"},
		}
		gotLive := Derive(inLive)
		require.NoError(t, ValidateDerivedInvariants(gotLive))
		require.Equal(t, models.StatusActive, gotLive.Status)
		require.False(t, gotLive.UnverifiedRisk)

		// 2. Dead probe at ObservedAt == disputedAt with earlier CanceledAt orders after reactivation and adopts disputed EndReason & CancelReason.
		inDead := baseInput(models.CollectionPolicyProvider, models.RailCCBill, disputedAt.Add(time.Hour))
		inDead.Facts = []Fact{
			{ID: uuid.NewSHA1(uuid.NameSpaceOID, []byte("fix_nd_c1")), Type: FactCancelRequested, EffectiveAt: oldCancelAt, Cancel: &CancelRequestPayload{Reason: models.EndReasonUser}},
			{ID: uuid.NewSHA1(uuid.NameSpaceOID, []byte("fix_nd_res1")), Type: FactResumeRequested, EffectiveAt: reactAt},
			{ID: uuid.NewSHA1(uuid.NameSpaceOID, []byte("fix_nd_nd2")), Type: FactNoticeDisputed, EffectiveAt: disputedAt, NoticeDisputed: &NoticeDisputedPayload{EndReason: models.EndReasonMerchant, Reason: "ccbill support cancel"}},
		}
		inDead.Observations = []ObservationFact{
			{ID: uuid.NewSHA1(uuid.NameSpaceOID, []byte("fix_nd_o2")), ObservedAt: start, Status: ObsStatusActive, NextBillingAt: tPtr(end), Source: "probe"},
			{ID: uuid.NewSHA1(uuid.NameSpaceOID, []byte("fix_nd_o3")), ObservedAt: disputedAt, Status: ObsStatusCanceled, CanceledAt: tPtr(oldCancelAt), KeepsPaidTime: true, NextBillingAt: tPtr(end), Source: "probe"},
		}
		gotDead := Derive(inDead)
		require.NoError(t, ValidateDerivedInvariants(gotDead))
		require.Equal(t, models.StatusEnded, gotDead.Status)
		require.NotNil(t, gotDead.EndReason)
		require.Equal(t, models.EndReasonMerchant, *gotDead.EndReason)
		require.Equal(t, "ccbill support cancel", gotDead.CancelReason)
		require.NotNil(t, gotDead.CanceledAt)
		require.True(t, gotDead.CanceledAt.Equal(oldCancelAt))

		// 3. Dead obs without reasoned EndReason falls back to importReason and importCancelAt.
		impReason := models.EndReasonUser
		impCancelAt := start.Add(4 * 24 * time.Hour)
		inImp := baseInput(models.CollectionPolicyNMISchedule, models.RailNMI, disputedAt)
		inImp.Facts = []Fact{
			{
				ID:          uuid.NewSHA1(uuid.NameSpaceOID, []byte("fix_nd_imp")),
				Type:        FactImportDeclared,
				EffectiveAt: start,
				ImportDecl: &ImportDeclaredPayload{
					CollectionPolicy:   models.CollectionPolicyNMISchedule,
					Rail:               models.RailNMI,
					RailSubscriptionID: "sched-imp-reason",
					PriceID:            inImp.PriceCadence.PriceID,
					ProductID:          inImp.PriceCadence.ProductID,
					Status:             models.StatusActive,
					StartedAt:          tPtr(start),
					CanceledAt:         tPtr(impCancelAt),
					EndReason:          &impReason,
				},
			},
		}
		inImp.Observations = []ObservationFact{
			{ID: uuid.NewSHA1(uuid.NameSpaceOID, []byte("fix_nd_o4")), ObservedAt: disputedAt, Status: ObsStatusAbsent, ExhaustiveRoster: true, Source: "roster"},
		}
		gotImp := Derive(inImp)
		require.NoError(t, ValidateDerivedInvariants(gotImp))
		require.Equal(t, models.StatusEnded, gotImp.Status)
		require.NotNil(t, gotImp.EndReason)
		require.Equal(t, models.EndReasonUser, *gotImp.EndReason)
		require.NotNil(t, gotImp.CanceledAt)
		require.True(t, gotImp.CanceledAt.Equal(impCancelAt))
	})

	t.Run("shorten_ended_book_period_clamps_current_period_ends_at", func(t *testing.T) {
		start := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)
		paidEnd := start.Add(30 * 24 * time.Hour)
		bookEnd := start.Add(180 * 24 * time.Hour)
		cancelAt := start.Add(10 * 24 * time.Hour)
		now := start.Add(40 * 24 * time.Hour)
		userReason := models.EndReasonUser

		in := baseInput(models.CollectionPolicyNMISchedule, models.RailNMI, now)
		in.Facts = []Fact{
			{
				ID:          uuid.NewSHA1(uuid.NameSpaceOID, []byte("fix_sh_open")),
				Type:        FactOpeningAgreement,
				EffectiveAt: start,
				Opening: &OpeningAgreementPayload{
					CollectionPolicy:   models.CollectionPolicyNMISchedule,
					Rail:               models.RailNMI,
					RailSubscriptionID: "sched-shorten",
					PriceID:            in.PriceCadence.PriceID,
					ProductID:          in.PriceCadence.ProductID,
					PeriodStart:        tPtr(start),
					PeriodEnd:          tPtr(bookEnd),
				},
			},
			{
				ID:          uuid.NewSHA1(uuid.NameSpaceOID, []byte("fix_sh_imp")),
				Type:        FactImportDeclared,
				EffectiveAt: start,
				ImportDecl: &ImportDeclaredPayload{
					CollectionPolicy:   models.CollectionPolicyNMISchedule,
					Rail:               models.RailNMI,
					RailSubscriptionID: "sched-shorten",
					PriceID:            in.PriceCadence.PriceID,
					ProductID:          in.PriceCadence.ProductID,
					Status:             models.StatusEnded,
					StartedAt:          tPtr(start),
					PeriodStart:        tPtr(start),
					PeriodEnd:          tPtr(bookEnd),
					CanceledAt:         tPtr(cancelAt),
					EndedAt:            tPtr(bookEnd),
					EndReason:          &userReason,
				},
			},
			{
				ID:           uuid.NewSHA1(uuid.NameSpaceOID, []byte("fix_sh_read")),
				Type:         FactProviderReadSettled,
				EffectiveAt:  now,
				ProviderRead: &ProviderReadPayload{ReadAt: now, StartedAt: tPtr(start)},
			},
		}
		in.Payments = []PaymentFact{
			{ID: uuid.NewSHA1(uuid.NameSpaceOID, []byte("fix_sh_p1")), TransactionID: "tx_1", OccurredAt: start, AmountCents: 1999, Currency: "USD", Succeeded: true},
		}
		// Add a far book span via reinstate or un-shortened period end.
		in.Facts = append(in.Facts, Fact{
			ID:          uuid.NewSHA1(uuid.NameSpaceOID, []byte("fix_sh_c")),
			Type:        FactCancelRequested,
			EffectiveAt: cancelAt,
			Cancel:      &CancelRequestPayload{Reason: models.EndReasonUser, CanceledAt: tPtr(cancelAt), EndedAt: tPtr(bookEnd), ProviderPaidThrough: tPtr(bookEnd)},
		})
		got := Derive(in)
		require.NoError(t, ValidateDerivedInvariants(got))
		require.Equal(t, models.StatusEnded, got.Status)
		require.NotNil(t, got.EndedAt)
		require.True(t, got.EndedAt.Equal(paidEnd), "got %s want %s", got.EndedAt, paidEnd)
		require.NotNil(t, got.CurrentPeriodEndsAt)
		require.True(t, got.CurrentPeriodEndsAt.Equal(paidEnd), "CurrentPeriodEndsAt must clamp to %s, got %s", paidEnd, got.CurrentPeriodEndsAt)
	})

	t.Run("provider_mirrored_cape_suppresses_provider_cancel_intent", func(t *testing.T) {
		start := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
		end := start.Add(30 * 24 * time.Hour)
		now := start.Add(5 * 24 * time.Hour)

		inProvider := baseInput(models.CollectionPolicyProvider, models.RailStripe, now)
		inProvider.Observations = []ObservationFact{
			{ID: uuid.NewSHA1(uuid.NameSpaceOID, []byte("fix_pc_o1")), ObservedAt: start, Status: ObsStatusActive, PeriodStartsAt: tPtr(start), NextBillingAt: tPtr(end), Source: "probe"},
		}
		inProvider.Facts = []Fact{
			{ID: uuid.NewSHA1(uuid.NameSpaceOID, []byte("fix_pc_f1")), Type: FactCancelRequested, EffectiveAt: now, Source: "provider", Cancel: &CancelRequestPayload{Reason: models.EndReasonUser}},
		}
		gotProvider := Derive(inProvider)
		require.NoError(t, ValidateDerivedInvariants(gotProvider))
		require.Equal(t, models.StatusActive, gotProvider.Status)
		require.True(t, gotProvider.CancelAtPeriodEnd)
		require.False(t, hasIntentKind(gotProvider.DesiredIntents, IntentProviderCancel))

		// User-initiated cancel on Stripe still emits IntentProviderCancel.
		inUser := inProvider
		inUser.Facts = []Fact{
			{ID: uuid.NewSHA1(uuid.NameSpaceOID, []byte("fix_pc_f2")), Type: FactCancelRequested, EffectiveAt: now, Source: "user", Cancel: &CancelRequestPayload{Reason: models.EndReasonUser}},
		}
		gotUser := Derive(inUser)
		require.NoError(t, ValidateDerivedInvariants(gotUser))
		require.True(t, gotUser.CancelAtPeriodEnd)
		require.True(t, hasIntentKind(gotUser.DesiredIntents, IntentProviderCancel))
	})

	t.Run("cape_finalized_non_revoking_keeps_period_end", func(t *testing.T) {
		start := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
		end := start.Add(30 * 24 * time.Hour)
		cancelAt := start.Add(5 * 24 * time.Hour)
		finalizeAt := cancelAt.Add(time.Minute)

		in := baseInput(models.CollectionPolicyProvider, models.RailStripe, finalizeAt)
		in.Observations = []ObservationFact{
			{ID: uuid.NewSHA1(uuid.NameSpaceOID, []byte("p4c_fin_o1")), ObservedAt: start, Status: ObsStatusActive, PeriodStartsAt: tPtr(start), NextBillingAt: tPtr(end), Source: "probe"},
		}
		in.Facts = []Fact{
			{ID: uuid.NewSHA1(uuid.NameSpaceOID, []byte("p4c_fin_f1")), Type: FactCancelRequested, EffectiveAt: cancelAt, Source: "customer", Cancel: &CancelRequestPayload{Reason: models.EndReasonUser, Immediate: false, CanceledAt: tPtr(cancelAt)}},
			{ID: uuid.NewSHA1(uuid.NameSpaceOID, []byte("p4c_fin_f2")), Type: FactCancelRequested, EffectiveAt: finalizeAt, Source: "provider", Cancel: &CancelRequestPayload{Reason: models.EndReasonProviderEnded, Immediate: false, EndedAt: tPtr(end)}},
		}
		got := Derive(in)
		require.NoError(t, ValidateDerivedInvariants(got))
		require.Equal(t, models.StatusEnded, got.Status)
		require.False(t, got.CancelAtPeriodEnd)
		require.NotNil(t, got.EndReason)
		require.Equal(t, models.EndReasonUser, *got.EndReason)
		require.NotNil(t, got.EndedAt)
		require.True(t, got.EndedAt.Equal(end))
		require.NotNil(t, got.CurrentPeriodEndsAt)
		require.True(t, got.CurrentPeriodEndsAt.Equal(end))
	})

	t.Run("reason_only_recovery_and_chargeback_preserve_ended_at", func(t *testing.T) {
		start := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
		endedAt := start.Add(20 * 24 * time.Hour)
		cancelOn := start.Add(10 * 24 * time.Hour)
		cbOn := start.Add(15 * 24 * time.Hour)
		now := start.Add(25 * 24 * time.Hour)
		unk := models.EndReasonUnknown

		in := baseInput(models.CollectionPolicyProvider, models.RailCCBill, now)
		in.Facts = []Fact{
			{
				ID:          uuid.NewSHA1(uuid.NameSpaceOID, []byte("p4c_rec_imp")),
				Type:        FactImportDeclared,
				EffectiveAt: start,
				ImportDecl: &ImportDeclaredPayload{
					CollectionPolicy:   models.CollectionPolicyProvider,
					Rail:               models.RailCCBill,
					RailSubscriptionID: "ccbill-rec-1",
					PriceID:            in.PriceCadence.PriceID,
					ProductID:          in.PriceCadence.ProductID,
					Status:             models.StatusEnded,
					EndedAt:            tPtr(endedAt),
					EndReason:          &unk,
				},
			},
			{
				ID:          uuid.NewSHA1(uuid.NameSpaceOID, []byte("p4c_rec_user")),
				Type:        FactCancelRequested,
				EffectiveAt: now,
				Source:      "provider",
				Cancel:      &CancelRequestPayload{Reason: models.EndReasonUser, CanceledAt: tPtr(cancelOn), ReasonOnly: true},
			},
		}
		gotUser := Derive(in)
		require.NoError(t, ValidateDerivedInvariants(gotUser))
		require.Equal(t, models.StatusEnded, gotUser.Status)
		require.Nil(t, gotUser.StartedAt, "reason-only cancel must not fabricate started_at")
		require.NotNil(t, gotUser.EndReason)
		require.Equal(t, models.EndReasonUser, *gotUser.EndReason)
		require.NotNil(t, gotUser.CanceledAt)
		require.True(t, gotUser.CanceledAt.Equal(cancelOn))
		require.NotNil(t, gotUser.EndedAt)
		require.True(t, gotUser.EndedAt.Equal(endedAt))

		// Subsequent chargeback recovery supersedes user end without shortening ended_at.
		in.Facts = append(in.Facts, Fact{
			ID:          uuid.NewSHA1(uuid.NameSpaceOID, []byte("p4c_rec_cb")),
			Type:        FactCancelRequested,
			EffectiveAt: now.Add(time.Minute),
			Source:      "provider",
			Cancel:      &CancelRequestPayload{Reason: models.EndReasonChargeback, CanceledAt: tPtr(cbOn), ReasonOnly: true},
		})
		gotCB := Derive(in)
		require.NoError(t, ValidateDerivedInvariants(gotCB))
		require.NotNil(t, gotCB.EndReason)
		require.Equal(t, models.EndReasonChargeback, *gotCB.EndReason)
		require.NotNil(t, gotCB.CanceledAt)
		require.True(t, gotCB.CanceledAt.Equal(cbOn))
		require.NotNil(t, gotCB.EndedAt)
		require.True(t, gotCB.EndedAt.Equal(endedAt))
	})

	t.Run("deletion_scheduled_at_tracks_provider_cancel_action_lifecycle", func(t *testing.T) {
		start := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
		end := start.Add(30 * 24 * time.Hour)
		cancelAt := start.Add(5 * 24 * time.Hour)

		in := baseInput(models.CollectionPolicyProvider, models.RailStripe, cancelAt)
		in.Observations = []ObservationFact{
			{ID: uuid.NewSHA1(uuid.NameSpaceOID, []byte("p4c_del_o1")), ObservedAt: start, Status: ObsStatusActive, PeriodStartsAt: tPtr(start), NextBillingAt: tPtr(end), Source: "probe"},
		}
		in.Facts = []Fact{
			{ID: uuid.NewSHA1(uuid.NameSpaceOID, []byte("p4c_del_c1")), Type: FactCancelRequested, EffectiveAt: cancelAt, Source: "customer", Cancel: &CancelRequestPayload{Reason: models.EndReasonUser}},
		}
		in.Actions = []ActionFact{
			{
				ID:             uuid.NewSHA1(uuid.NameSpaceOID, []byte("p4c_del_a1")),
				Kind:           IntentProviderCancel,
				IdempotencyKey: "stripe-cancel:1",
				Status:         "pending",
				Origin:         "user",
				CreatedAt:      cancelAt,
				NextAttemptAt:  tPtr(cancelAt),
			},
		}
		gotPending := Derive(in)
		require.NoError(t, ValidateDerivedInvariants(gotPending))
		require.NotNil(t, gotPending.DeletionScheduledAt)
		require.True(t, gotPending.DeletionScheduledAt.Equal(cancelAt))

		// Canceled observation at/after action creation clears DeletionScheduledAt even before action status flips.
		inObs := in
		inObs.Observations = append(slices.Clone(in.Observations), ObservationFact{
			ID:         uuid.NewSHA1(uuid.NameSpaceOID, []byte("p4c_del_o2")),
			ObservedAt: cancelAt.Add(time.Second),
			Status:     ObsStatusCanceled,
			Source:     "action",
		})
		gotClearedByObs := Derive(inObs)
		require.NoError(t, ValidateDerivedInvariants(gotClearedByObs))
		require.Nil(t, gotClearedByObs.DeletionScheduledAt)

		// Discarded provider_cancel clears DeletionScheduledAt.
		inDiscarded := in
		inDiscarded.Actions = []ActionFact{{
			ID:             uuid.NewSHA1(uuid.NameSpaceOID, []byte("p4c_del_a1")),
			Kind:           IntentProviderCancel,
			IdempotencyKey: "stripe-cancel:1",
			Status:         "discarded",
			Origin:         "user",
			CreatedAt:      cancelAt,
			NextAttemptAt:  tPtr(cancelAt),
		}}
		gotDiscarded := Derive(inDiscarded)
		require.NoError(t, ValidateDerivedInvariants(gotDiscarded))
		require.Nil(t, gotDiscarded.DeletionScheduledAt)
	})

	t.Run("reopen_import_clears_prior_provisional_period_end", func(t *testing.T) {
		start := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
		futureEnd := start.Add(20 * 24 * time.Hour)
		now := start.Add(5 * 24 * time.Hour)
		userReason := models.EndReasonUser

		in := baseInput(models.CollectionPolicyNMISchedule, models.RailNMI, now)
		in.Facts = []Fact{
			{
				ID:          uuid.NewSHA1(uuid.NameSpaceOID, []byte("p4c_reopen_1")),
				Type:        FactImportDeclared,
				EffectiveAt: start,
				ImportDecl: &ImportDeclaredPayload{
					CollectionPolicy:   models.CollectionPolicyNMISchedule,
					Rail:               models.RailNMI,
					RailSubscriptionID: "nmi-reopen-1",
					PriceID:            in.PriceCadence.PriceID,
					ProductID:          in.PriceCadence.ProductID,
					Status:             models.StatusActive,
					CancelAtPeriodEnd:  true,
					PeriodEnd:          tPtr(futureEnd),
					CanceledAt:         tPtr(start),
					EndReason:          &userReason,
				},
			},
			{
				ID:          uuid.NewSHA1(uuid.NameSpaceOID, []byte("p4c_reopen_2")),
				Type:        FactImportDeclared,
				EffectiveAt: now,
				ImportDecl: &ImportDeclaredPayload{
					CollectionPolicy:   models.CollectionPolicyNMISchedule,
					Rail:               models.RailNMI,
					RailSubscriptionID: "nmi-reopen-1",
					PriceID:            in.PriceCadence.PriceID,
					ProductID:          in.PriceCadence.ProductID,
					Status:             models.StatusActive,
					CancelAtPeriodEnd:  false,
				},
			},
		}
		got := Derive(in)
		require.NoError(t, ValidateDerivedInvariants(got))
		require.Equal(t, models.StatusActive, got.Status)
		require.False(t, got.CancelAtPeriodEnd)
		require.Nil(t, got.CurrentPeriodEndsAt)
		require.Nil(t, got.EndReason)
		require.Nil(t, got.CanceledAt)
	})

	t.Run("payment_method_clear_sets_nil_while_replaced_keeps_method", func(t *testing.T) {
		now := time.Date(2026, 10, 5, 0, 0, 0, 0, time.UTC)
		pmID := uuid.NewSHA1(uuid.NameSpaceOID, []byte("p4c_pm_1"))

		in := baseInput(models.CollectionPolicyNMISchedule, models.RailNMI, now)
		in.Facts = []Fact{
			{
				ID:          uuid.NewSHA1(uuid.NameSpaceOID, []byte("p4c_pm_open")),
				Type:        FactOpeningAgreement,
				EffectiveAt: now.Add(-24 * time.Hour),
				Opening: &OpeningAgreementPayload{
					CollectionPolicy: models.CollectionPolicyNMISchedule,
					Rail:             models.RailNMI,
					PriceID:          in.PriceCadence.PriceID,
					ProductID:        in.PriceCadence.ProductID,
					PaymentMethodID:  &pmID,
				},
			},
			{
				ID:            uuid.NewSHA1(uuid.NameSpaceOID, []byte("p4c_pm_rep")),
				Type:          FactPaymentMethodUpdated,
				EffectiveAt:   now.Add(-time.Hour),
				PaymentMethod: &PaymentMethodPayload{Replaced: true},
			},
		}
		gotReplaced := Derive(in)
		require.NotNil(t, gotReplaced.PaymentMethodID)
		require.Equal(t, pmID, *gotReplaced.PaymentMethodID)

		in.Facts = append(in.Facts, Fact{
			ID:            uuid.NewSHA1(uuid.NameSpaceOID, []byte("p4c_pm_clr")),
			Type:          FactPaymentMethodUpdated,
			EffectiveAt:   now,
			PaymentMethod: &PaymentMethodPayload{Clear: true},
		})
		gotCleared := Derive(in)
		require.Nil(t, gotCleared.PaymentMethodID)
	})

	t.Run("start_only_provider_read_preserves_started_at_without_setting_provider_read_at", func(t *testing.T) {
		recoveredStart := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
		importedAt := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
		now := time.Date(2026, 3, 10, 0, 0, 0, 0, time.UTC)

		in := baseInput(models.CollectionPolicyProvider, models.RailCCBill, now)
		in.CreatedAt = importedAt
		in.Facts = []Fact{
			{
				ID:          uuid.NewSHA1(uuid.NameSpaceOID, []byte("p4a_startonly_imp")),
				Type:        FactImportDeclared,
				EffectiveAt: importedAt,
				Source:      "import",
				ImportDecl: &ImportDeclaredPayload{
					CollectionPolicy:   models.CollectionPolicyProvider,
					Rail:               models.RailCCBill,
					RailSubscriptionID: "cc-startonly-1",
					PriceID:            in.PriceCadence.PriceID,
					ProductID:          in.PriceCadence.ProductID,
					Status:             models.StatusActive,
				},
			},
			{
				ID:          uuid.NewSHA1(uuid.NameSpaceOID, []byte("p4a_startonly_rec")),
				Type:        FactProviderReadSettled,
				EffectiveAt: recoveredStart,
				Source:      "provider",
				ProviderRead: &ProviderReadPayload{
					StartedAt: tPtr(recoveredStart),
					StartOnly: true,
				},
			},
		}

		got := Derive(in)
		require.NoError(t, ValidateDerivedInvariants(got))
		require.Nil(t, got.ProviderReadAt)
		require.NotNil(t, got.StartedAt)
		require.True(t, got.StartedAt.Equal(recoveredStart))
	})

	t.Run("unread_imported_provider_sub_ignores_webhook_obs_and_payment_for_started_at", func(t *testing.T) {
		importedAt := time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)
		payAt := time.Date(2026, 4, 2, 0, 0, 0, 0, time.UTC)
		payEnd := payAt.Add(30 * 24 * time.Hour)
		now := time.Date(2026, 4, 5, 0, 0, 0, 0, time.UTC)

		in := baseInput(models.CollectionPolicyProvider, models.RailCCBill, now)
		in.CreatedAt = importedAt
		in.Facts = []Fact{
			{
				ID:          uuid.NewSHA1(uuid.NameSpaceOID, []byte("p4a_unread_imp")),
				Type:        FactImportDeclared,
				EffectiveAt: importedAt,
				Source:      "import",
				ImportDecl: &ImportDeclaredPayload{
					CollectionPolicy:   models.CollectionPolicyProvider,
					Rail:               models.RailCCBill,
					RailSubscriptionID: "cc-unread-1",
					PriceID:            in.PriceCadence.PriceID,
					ProductID:          in.PriceCadence.ProductID,
					Status:             models.StatusActive,
				},
			},
		}
		in.Payments = []PaymentFact{
			{
				ID:             uuid.NewSHA1(uuid.NameSpaceOID, []byte("p4a_unread_pay")),
				TransactionID:  "cc_tx_1",
				OccurredAt:     payAt,
				AmountCents:    1999,
				Currency:       "USD",
				Succeeded:      true,
				PeriodStartsAt: tPtr(payAt),
				PeriodEndsAt:   tPtr(payEnd),
			},
		}
		in.Observations = []ObservationFact{
			{
				ID:            uuid.NewSHA1(uuid.NameSpaceOID, []byte("p4a_unread_wh")),
				ObservedAt:    payAt,
				Status:        ObsStatusActive,
				NextBillingAt: tPtr(payEnd),
				Source:        "webhook",
			},
		}

		got := Derive(in)
		require.NoError(t, ValidateDerivedInvariants(got))
		require.Nil(t, got.ProviderReadAt)
		require.Nil(t, got.StartedAt)
	})

	t.Run("read_provider_sub_without_explicit_start_dates_from_earliest_cancel_before_created_at", func(t *testing.T) {
		canceledAt := time.Date(2026, 1, 15, 0, 0, 0, 0, time.UTC)
		createdAt := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
		readAt := time.Date(2026, 2, 2, 0, 0, 0, 0, time.UTC)
		now := time.Date(2026, 2, 3, 0, 0, 0, 0, time.UTC)
		er := models.EndReasonUser

		in := baseInput(models.CollectionPolicyProvider, models.RailCCBill, now)
		in.CreatedAt = createdAt
		in.Facts = []Fact{
			{
				ID:          uuid.NewSHA1(uuid.NameSpaceOID, []byte("p4a_clampstart_imp")),
				Type:        FactImportDeclared,
				EffectiveAt: createdAt,
				Source:      "import",
				ImportDecl: &ImportDeclaredPayload{
					CollectionPolicy:   models.CollectionPolicyProvider,
					Rail:               models.RailCCBill,
					RailSubscriptionID: "cc-clamp-1",
					PriceID:            in.PriceCadence.PriceID,
					ProductID:          in.PriceCadence.ProductID,
					Status:             models.StatusEnded,
					CanceledAt:         tPtr(canceledAt),
					EndedAt:            tPtr(canceledAt),
					EndReason:          &er,
				},
			},
			{
				ID:           uuid.NewSHA1(uuid.NameSpaceOID, []byte("p4a_clampstart_read")),
				Type:         FactProviderReadSettled,
				EffectiveAt:  readAt,
				Source:       "provider",
				ProviderRead: &ProviderReadPayload{ReadAt: readAt},
			},
		}

		got := Derive(in)
		require.NoError(t, ValidateDerivedInvariants(got))
		require.NotNil(t, got.ProviderReadAt)
		require.NotNil(t, got.StartedAt)
		require.True(t, got.StartedAt.Equal(canceledAt))
	})

	t.Run("nmi_delayed_start_clamps_to_stated_start_for_short_intro_period", func(t *testing.T) {
		openAt := time.Date(2026, 5, 10, 12, 0, 0, 0, time.UTC)
		now := openAt.Add(time.Hour)
		nextBill := openAt.Add(48 * time.Hour)

		in := baseInput(models.CollectionPolicyNMISchedule, models.RailNMI, now)
		in.CreatedAt = openAt
		in.PriceCadence = PriceCadence{
			PriceID:    in.PriceCadence.PriceID,
			ProductID:  in.PriceCadence.ProductID,
			CycleHours: 7 * 24,
		}
		in.Facts = []Fact{
			{
				ID:          uuid.NewSHA1(uuid.NameSpaceOID, []byte("p4a_delay_open")),
				Type:        FactOpeningAgreement,
				EffectiveAt: openAt,
				Source:      "checkout",
				Opening: &OpeningAgreementPayload{
					CollectionPolicy:   models.CollectionPolicyNMISchedule,
					Rail:               models.RailNMI,
					RailSubscriptionID: "nmi-intro-1",
					PriceID:            in.PriceCadence.PriceID,
					ProductID:          in.PriceCadence.ProductID,
				},
			},
		}
		in.Observations = []ObservationFact{
			{
				ID:            uuid.NewSHA1(uuid.NameSpaceOID, []byte("p4a_delay_obs")),
				ObservedAt:    now,
				Status:        ObsStatusActive,
				StartedAt:     tPtr(nextBill),
				NextBillingAt: tPtr(nextBill),
				IntervalDays:  7,
				Source:        "probe",
			},
		}

		got := Derive(in)
		require.NoError(t, ValidateDerivedInvariants(got))
		require.NotNil(t, got.StartedAt)
		require.True(t, got.StartedAt.Equal(openAt), "delayed start must not pull StartedAt before opening sale")
		require.NotNil(t, got.CurrentPeriodStartsAt)
		require.True(t, got.CurrentPeriodStartsAt.Equal(openAt))
		require.NotNil(t, got.CurrentPeriodEndsAt)
		require.True(t, got.CurrentPeriodEndsAt.Equal(nextBill))
	})

	t.Run("reason_only_cancel_orders_after_equal_timestamp_provider_dead_resolved", func(t *testing.T) {
		start := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
		disputeAt := time.Date(2026, 6, 10, 0, 0, 0, 0, time.UTC)
		deadAt := time.Date(2026, 6, 11, 0, 0, 0, 0, time.UTC)
		now := time.Date(2026, 6, 12, 0, 0, 0, 0, time.UTC)

		in := baseInput(models.CollectionPolicyProvider, models.RailCCBill, now)
		in.CreatedAt = start
		in.Facts = []Fact{
			{
				ID:          uuid.NewSHA1(uuid.NameSpaceOID, []byte("p4a_ro_open")),
				Type:        FactOpeningAgreement,
				EffectiveAt: start,
				Source:      "provider",
				Opening: &OpeningAgreementPayload{
					CollectionPolicy:   models.CollectionPolicyProvider,
					Rail:               models.RailCCBill,
					RailSubscriptionID: "cc-ro-1",
					PriceID:            in.PriceCadence.PriceID,
					ProductID:          in.PriceCadence.ProductID,
					PeriodStart:        tPtr(start),
					PeriodEnd:          tPtr(start.Add(30 * 24 * time.Hour)),
				},
			},
			{
				ID:             uuid.NewSHA1(uuid.NameSpaceOID, []byte("p4a_ro_nd")),
				Type:           FactNoticeDisputed,
				EffectiveAt:    disputeAt,
				Source:         "provider",
				NoticeDisputed: &NoticeDisputedPayload{EndReason: models.EndReasonChargeback},
			},
			{
				ID:          uuid.NewSHA1(uuid.NameSpaceOID, []byte("p4a_ro_reason")),
				Type:        FactCancelRequested,
				EffectiveAt: deadAt,
				Source:      "system",
				Cancel: &CancelRequestPayload{
					Reason:     models.EndReasonChargeback,
					CanceledAt: tPtr(deadAt),
					ReasonOnly: true,
				},
			},
		}
		in.Observations = []ObservationFact{
			{
				ID:               uuid.NewSHA1(uuid.NameSpaceOID, []byte("p4a_ro_dead")),
				ObservedAt:       deadAt,
				Status:           ObsStatusAbsent,
				ExhaustiveRoster: true,
				Source:           "roster",
			},
		}

		got := Derive(in)
		require.NoError(t, ValidateDerivedInvariants(got))
		require.Equal(t, models.StatusEnded, got.Status)
		require.NotNil(t, got.EndReason)
		require.Equal(t, models.EndReasonChargeback, *got.EndReason)
	})

	t.Run("shorten_ended_book_period_keeps_ccbill_active_span", func(t *testing.T) {
		jan1 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		jan31 := jan1.Add(30 * 24 * time.Hour)
		mar2 := jan31.Add(30 * 24 * time.Hour)
		cancelAt := jan31.Add(5 * 24 * time.Hour)
		now := mar2.Add(24 * time.Hour)

		in := baseInput(models.CollectionPolicyProvider, models.RailCCBill, now)
		in.CreatedAt = jan1
		in.Payments = []PaymentFact{
			{
				ID:            uuid.NewSHA1(uuid.NameSpaceOID, []byte("p4a_short_p1")),
				TransactionID: "cc_init",
				OccurredAt:    jan1,
				AmountCents:   1999,
				Currency:      "USD",
				Succeeded:     true,
			},
		}
		in.Observations = []ObservationFact{
			{
				ID:             uuid.NewSHA1(uuid.NameSpaceOID, []byte("p4a_short_act")),
				ObservedAt:     jan31.Add(time.Hour),
				Status:         ObsStatusActive,
				PeriodStartsAt: tPtr(jan31),
				NextBillingAt:  tPtr(mar2),
				Source:         "roster",
			},
			{
				ID:            uuid.NewSHA1(uuid.NameSpaceOID, []byte("p4a_short_can")),
				ObservedAt:    cancelAt,
				Status:        ObsStatusCanceled,
				CanceledAt:    tPtr(cancelAt),
				KeepsPaidTime: true,
				EndReason:     models.EndReasonUser,
				Source:        "probe",
			},
		}

		got := Derive(in)
		require.NoError(t, ValidateDerivedInvariants(got))
		require.Equal(t, models.StatusEnded, got.Status)
		require.NotNil(t, got.EndedAt)
		require.True(t, got.EndedAt.Equal(mar2), "ccbill_active_span paid-through must not be shortened back to earlier payment")
	})

	t.Run("immediate_deletion_skips_cooling_off_for_explicit_cancels_and_chargebacks", func(t *testing.T) {
		start := time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC)
		cancelAt := time.Date(2026, 7, 10, 12, 0, 0, 0, time.UTC)
		now := cancelAt.Add(time.Hour)

		for _, tc := range []struct {
			name        string
			reason      models.EndReason
			expectDelay bool
		}{
			{name: "chargeback", reason: models.EndReasonChargeback, expectDelay: false},
			{name: "merchant", reason: models.EndReasonMerchant, expectDelay: false},
			{name: "refund", reason: models.EndReasonRefund, expectDelay: false},
			{name: "user", reason: models.EndReasonUser, expectDelay: false},
			{name: "dunning_exhausted", reason: models.EndReasonDunningExhausted, expectDelay: true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				in := baseInput(models.CollectionPolicyNMISchedule, models.RailNMI, now)
				in.CreatedAt = start
				in.Controls.DeferredDeleteCoolingOff = 24 * time.Hour
				in.Payments = []PaymentFact{
					{
						ID:            uuid.NewSHA1(uuid.NameSpaceOID, []byte("p4a_cool_p_"+tc.name)),
						TransactionID: "nmi_tx_1",
						OccurredAt:    start,
						AmountCents:   1999,
						Currency:      "USD",
						Succeeded:     true,
					},
				}
				in.Facts = []Fact{
					{
						ID:          uuid.NewSHA1(uuid.NameSpaceOID, []byte("p4a_cool_c_"+tc.name)),
						Type:        FactCancelRequested,
						EffectiveAt: cancelAt,
						Source:      "staff",
						Cancel: &CancelRequestPayload{
							Reason:     tc.reason,
							Immediate:  true,
							CanceledAt: tPtr(cancelAt),
						},
					},
				}

				got := Derive(in)
				require.NoError(t, ValidateDerivedInvariants(got))
				require.NotNil(t, got.DeletionScheduledAt)
				expected := cancelAt
				if tc.expectDelay {
					expected = cancelAt.Add(24 * time.Hour)
				}
				require.True(t, got.DeletionScheduledAt.Equal(expected))
			})
		}
	})

	t.Run("unread_imported_ccbill_cancel_does_not_fabricate_started_at_after_ended_at", func(t *testing.T) {
		now := time.Date(2026, 12, 14, 8, 22, 4, 0, time.UTC)
		due := time.Date(2026, 12, 13, 0, 0, 0, 0, time.UTC)
		in := baseInput(models.CollectionPolicyProvider, models.RailCCBill, now)
		in.CreatedAt = now.Add(-time.Hour)
		in.Facts = []Fact{
			{
				ID:          uuid.NewSHA1(uuid.NameSpaceOID, []byte("p4b_imp_1")),
				Type:        FactImportDeclared,
				EffectiveAt: now.Add(-time.Hour),
				Source:      "import",
				ImportDecl: &ImportDeclaredPayload{
					CollectionPolicy: models.CollectionPolicyProvider,
					Rail:             models.RailCCBill,
					PriceID:          fixedUUID(10),
					ProductID:        fixedUUID(11),
					Status:           models.StatusEnded,
					EndedAt:          tPtr(due),
					EndReason:        erPtr(models.EndReasonUnknown),
				},
			},
			{
				ID:          uuid.NewSHA1(uuid.NameSpaceOID, []byte("p4b_can_1")),
				Type:        FactCancelRequested,
				EffectiveAt: now,
				Source:      "provider",
				Cancel: &CancelRequestPayload{
					Reason:     models.EndReasonUser,
					Immediate:  false,
					CanceledAt: tPtr(due),
					EndedAt:    tPtr(due),
				},
			},
		}

		got := Derive(in)
		require.NoError(t, ValidateDerivedInvariants(got))
		require.Equal(t, models.StatusEnded, got.Status)
		require.Nil(t, got.StartedAt, "cancel webhook on unread provider import must not fabricate started_at > ended_at")
		require.NotNil(t, got.EndedAt)
		require.True(t, got.EndedAt.Equal(due))
	})

	t.Run("reinstate_on_already_active_subscription_does_not_rewind_newer_span", func(t *testing.T) {
		now := time.Date(2026, 12, 14, 8, 21, 43, 0, time.UTC)
		first := now.Add(-8 * 24 * time.Hour)
		firstEnd := time.Date(2026, 12, 14, 23, 59, 59, 0, time.UTC)
		secondEnd := time.Date(2026, 12, 22, 23, 59, 59, 0, time.UTC)

		in := baseInput(models.CollectionPolicyProvider, models.RailCCBill, now)
		in.CreatedAt = first
		in.Facts = []Fact{
			{
				ID:          uuid.NewSHA1(uuid.NameSpaceOID, []byte("p4b_rein_imp")),
				Type:        FactImportDeclared,
				EffectiveAt: first.Add(-time.Hour),
				Source:      "import",
				ImportDecl: &ImportDeclaredPayload{
					CollectionPolicy: models.CollectionPolicyProvider,
					Rail:             models.RailCCBill,
					PriceID:          fixedUUID(10),
					ProductID:        fixedUUID(11),
					Status:           models.StatusEnded,
					EndedAt:          tPtr(first.Add(-time.Hour)),
					EndReason:        erPtr(models.EndReasonUnknown),
				},
			},
			{
				ID:          uuid.NewSHA1(uuid.NameSpaceOID, []byte("p4b_rein_fact")),
				Type:        FactReinstateRequested,
				EffectiveAt: now,
				Source:      "system",
				Reinstate: &ReinstatePayload{
					PeriodStart: first,
					PeriodEnd:   firstEnd,
				},
			},
		}
		in.Payments = []PaymentFact{
			{
				ID:             uuid.NewSHA1(uuid.NameSpaceOID, []byte("p4b_rein_p1")),
				TransactionID:  "ccbill_tx_1",
				OccurredAt:     first,
				AmountCents:    1999,
				Currency:       "USD",
				Succeeded:      true,
				PeriodStartsAt: tPtr(first),
				PeriodEndsAt:   tPtr(firstEnd),
			},
			{
				ID:             uuid.NewSHA1(uuid.NameSpaceOID, []byte("p4b_rein_p2")),
				TransactionID:  "ccbill_tx_2",
				OccurredAt:     now,
				AmountCents:    1999,
				Currency:       "USD",
				Succeeded:      true,
				PeriodStartsAt: tPtr(now),
				PeriodEndsAt:   tPtr(now.Add(7 * 24 * time.Hour)),
			},
		}
		in.Observations = []ObservationFact{
			{
				ID:            uuid.NewSHA1(uuid.NameSpaceOID, []byte("p4b_rein_obs2")),
				ObservedAt:    now,
				Status:        ObsStatusActive,
				NextBillingAt: tPtr(secondEnd),
				Source:        "webhook",
			},
		}

		got := Derive(in)
		require.NoError(t, ValidateDerivedInvariants(got))
		require.Equal(t, models.StatusActive, got.Status)
		require.NotNil(t, got.CurrentPeriodEndsAt)
		require.True(t, got.CurrentPeriodEndsAt.Equal(secondEnd), "equal-timestamp reinstate must not rewind newer active span")
	})

	t.Run("historical_backfill_ended_row_suppresses_spurious_provider_cancel_unless_observed_live", func(t *testing.T) {
		now := time.Date(2026, 12, 14, 9, 0, 0, 0, time.UTC)
		ended := time.Date(2021, 5, 1, 0, 0, 0, 0, time.UTC)

		makeInput := func() Input {
			in := baseInput(models.CollectionPolicyNMISchedule, models.RailNMI, now)
			in.CreatedAt = ended.Add(-30 * 24 * time.Hour)
			in.Facts = []Fact{
				{
					ID:          uuid.NewSHA1(uuid.NameSpaceOID, []byte("hist_open")),
					Type:        FactOpeningAgreement,
					EffectiveAt: in.CreatedAt,
					Source:      "system",
					Opening: &OpeningAgreementPayload{
						CollectionPolicy:   models.CollectionPolicyNMISchedule,
						Rail:               models.RailNMI,
						RailSubscriptionID: "nmi-old-1",
						PriceID:            fixedUUID(10),
						ProductID:          fixedUUID(11),
					},
				},
				{
					ID:          uuid.NewSHA1(uuid.NameSpaceOID, []byte("hist_cancel")),
					Type:        FactCancelRequested,
					EffectiveAt: ended,
					Source:      "system",
					Cancel: &CancelRequestPayload{
						Reason:             models.EndReasonUser,
						EndedAt:            tPtr(ended),
						HistoricalBackfill: true,
					},
				},
			}
			return in
		}

		// Case A: no live observation and no existing action -> no spurious provider_cancel or DeletionScheduledAt.
		gotIdle := Derive(makeInput())
		require.NoError(t, ValidateDerivedInvariants(gotIdle))
		require.Equal(t, models.StatusEnded, gotIdle.Status)
		require.Nil(t, gotIdle.DeletionScheduledAt)
		require.False(t, hasIntentKind(gotIdle.DesiredIntents, IntentProviderCancel))

		// Case B: live provider observation proves schedule is still billing -> emits provider_cancel + DeletionScheduledAt.
		inLive := makeInput()
		inLive.Observations = []ObservationFact{
			{
				ID:         uuid.NewSHA1(uuid.NameSpaceOID, []byte("hist_live_obs")),
				ObservedAt: now.Add(-time.Hour),
				Status:     ObsStatusActive,
				Source:     "roster",
			},
		}
		gotLive := Derive(inLive)
		require.NoError(t, ValidateDerivedInvariants(gotLive))
		require.Equal(t, models.StatusEnded, gotLive.Status)
		require.NotNil(t, gotLive.DeletionScheduledAt)
		require.True(t, hasIntentKind(gotLive.DesiredIntents, IntentProviderCancel))
	})

	t.Run("settled_probe_cancel_remains_ended_when_psp_stale_while_webhook_or_older_read_holds", func(t *testing.T) {
		now := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
		start := now.Add(-20 * 24 * time.Hour)

		makeBase := func(obsSource string, readAt *time.Time) Input {
			in := baseInput(models.CollectionPolicyNMISchedule, models.RailNMI, now)
			in.CreatedAt = start
			in.Controls.PSPStale = true
			in.Facts = []Fact{
				{
					ID:          uuid.NewSHA1(uuid.NameSpaceOID, []byte("stale_probe_imp_"+obsSource)),
					Type:        FactImportDeclared,
					EffectiveAt: start,
					Source:      "import",
					ImportDecl: &ImportDeclaredPayload{
						CollectionPolicy:   models.CollectionPolicyNMISchedule,
						Rail:               models.RailNMI,
						RailSubscriptionID: "nmi-sub-stale-1",
						PriceID:            fixedUUID(10),
						ProductID:          fixedUUID(11),
						Status:             models.StatusActive,
						StartedAt:          tPtr(start),
						PeriodEnd:          tPtr(start.Add(7 * 24 * time.Hour)),
					},
				},
			}
			if readAt != nil {
				in.Facts = append(in.Facts, Fact{
					ID:          uuid.NewSHA1(uuid.NameSpaceOID, []byte("stale_probe_read_"+obsSource)),
					Type:        FactProviderReadSettled,
					EffectiveAt: *readAt,
					Source:      "provider",
					ProviderRead: &ProviderReadPayload{
						ReadAt: *readAt,
					},
				})
			}
			in.Observations = []ObservationFact{
				{
					ID:         uuid.NewSHA1(uuid.NameSpaceOID, []byte("stale_probe_obs_"+obsSource)),
					ObservedAt: now,
					Status:     ObsStatusCanceled,
					Source:     obsSource,
				},
			}
			return in
		}

		// Direct probe settled by FactProviderReadSettled(ReadAt >= ObservedAt) stays ended even under PSPStale.
		gotSettled := Derive(makeBase("probe", tPtr(now)))
		require.NoError(t, ValidateDerivedInvariants(gotSettled))
		require.Equal(t, models.StatusEnded, gotSettled.Status)
		require.Nil(t, gotSettled.TerminalHold)

		// Webhook observation (not a live provider read) remains held by PSPStale.
		gotWebhook := Derive(makeBase("webhook", tPtr(now)))
		require.NoError(t, ValidateDerivedInvariants(gotWebhook))
		require.Equal(t, models.StatusActive, gotWebhook.Status)
		require.NotNil(t, gotWebhook.TerminalHold)
		require.True(t, gotWebhook.TerminalHold.Stale)

		// Probe newer than the last settled read remains held by PSPStale.
		olderRead := now.Add(-time.Hour)
		gotOlder := Derive(makeBase("probe", &olderRead))
		require.NoError(t, ValidateDerivedInvariants(gotOlder))
		require.Equal(t, models.StatusActive, gotOlder.Status)
		require.NotNil(t, gotOlder.TerminalHold)
		require.True(t, gotOlder.TerminalHold.Stale)
	})
}

func TestDerive_SmartRetryTimingParity(t *testing.T) {
	t.Parallel()

	smartPolicy, err := collection.PolicyOf(nil)
	require.NoError(t, err)

	start := time.Date(2026, 8, 1, 18, 0, 0, 0, time.UTC)
	due := time.Date(2026, 9, 1, 18, 0, 0, 0, time.UTC) // Tuesday 14:00 EDT
	nextPeriodEnd := time.Date(2026, 10, 1, 18, 0, 0, 0, time.UTC)
	invID := fixedUUID(77)

	// Replay direct collection.Decline sequence: 1 transient outage + 1 insufficient_funds soft decline.
	directCase := collection.Case{
		InvoiceID:   invID,
		Due:         due,
		PeriodStart: due,
		PeriodEnd:   nextPeriodEnd,
		Renewal:     true,
		Method:      collection.MethodChargeAutomatically,
	}
	transientRes := decline.ClassifyEvidence(decline.Evidence{Rail: "stripe", Code: "try_again_later"})
	d1, err := collection.Decline(smartPolicy, directCase, collection.Answer{
		Decline:    transientRes,
		At:         due,
		Timezone:   "America/New_York",
		JitterSeed: invID,
	})
	require.NoError(t, err)
	require.Equal(t, collection.Transient, d1.Outcome)
	require.Equal(t, billing.DunningRetryReasonIssuerOutageBackoff, d1.Case.RetryReason)

	nsfAt := *d1.Case.NextAttemptAt
	nsfRes := decline.ClassifyEvidence(decline.Evidence{Rail: "stripe", Code: "insufficient_funds"})
	d2, err := collection.Decline(smartPolicy, d1.Case, collection.Answer{
		Decline:    nsfRes,
		At:         nsfAt,
		Timezone:   "America/New_York",
		JitterSeed: invID,
	})
	require.NoError(t, err)
	require.Equal(t, collection.Retry, d2.Outcome)
	require.Equal(t, billing.DunningRetryReasonPaydayWindow, d2.Case.RetryReason)

	in := baseInput(models.CollectionPolicyEngine, models.RailStripe, nsfAt.Add(time.Minute))
	in.CreatedAt = start
	in.Policy = smartPolicy
	in.RetryTimezone = "America/New_York"
	in.PriceCadence = PriceCadence{
		PriceID:     fixedUUID(10),
		ProductID:   fixedUUID(11),
		CycleMonths: 1,
	}
	in.Facts = []Fact{
		{
			ID:          fixedUUID(1),
			Type:        FactOpeningAgreement,
			EffectiveAt: start,
			Source:      "system",
			Opening: &OpeningAgreementPayload{
				CollectionPolicy: models.CollectionPolicyEngine,
				Rail:             models.RailStripe,
				PriceID:          fixedUUID(10),
				ProductID:        fixedUUID(11),
				PeriodStart:      tPtr(start),
				PeriodEnd:        tPtr(due),
			},
		},
	}
	in.Payments = []PaymentFact{
		{
			ID:             fixedUUID(2),
			OccurredAt:     start,
			AmountCents:    20_000_000,
			Currency:       "USD",
			Succeeded:      true,
			PeriodStartsAt: tPtr(start),
			PeriodEndsAt:   tPtr(due),
		},
	}
	in.Invoices = []InvoiceFact{
		{
			ID:               invID,
			EffectiveAt:      due,
			Status:           "open",
			Origin:           "subscription",
			BillKind:         "renewal",
			PeriodStartsAt:   tPtr(due),
			PeriodEndsAt:     tPtr(nextPeriodEnd),
			DueAt:            tPtr(due),
			CollectionMethod: collection.MethodChargeAutomatically,
		},
	}
	in.Attempts = []AttemptFact{
		{
			ID:             fixedUUID(3),
			InvoiceID:      &invID,
			AttemptedAt:    due,
			Kind:           "rebill",
			Outcome:        "error",
			Rail:           "stripe",
			FailureCode:    "try_again_later",
			PeriodStartsAt: tPtr(due),
			PeriodEndsAt:   tPtr(nextPeriodEnd),
		},
		{
			ID:             fixedUUID(4),
			InvoiceID:      &invID,
			AttemptedAt:    nsfAt,
			Kind:           "rebill",
			Outcome:        "declined",
			Rail:           "stripe",
			FailureCode:    "insufficient_funds",
			PeriodStartsAt: tPtr(due),
			PeriodEndsAt:   tPtr(nextPeriodEnd),
		},
	}

	got := Derive(in)
	require.NoError(t, ValidateDerivedInvariants(got))
	require.Equal(t, models.StatusPastDue, got.Status)
	require.NotNil(t, got.Dunning)
	require.True(t, got.Dunning.Open)
	require.Equal(t, d2.Case.Declines, got.Dunning.Declines)
	require.Equal(t, d2.Case.TransientDeclines, got.Dunning.TransientDeclines)
	require.NotNil(t, got.Dunning.NextAttemptAt)
	require.True(t, d2.Case.NextAttemptAt.Equal(*got.Dunning.NextAttemptAt),
		"Derive NextAttemptAt %v must match collection.Decline %v to the exact instant", got.Dunning.NextAttemptAt, d2.Case.NextAttemptAt)
	require.Equal(t, d2.Case.RetryReason, got.Dunning.RetryReason)
	require.Equal(t, d2.Case.ScheduledWindow, got.Dunning.ScheduledWindow)
}
