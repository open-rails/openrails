package reconcile

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/modules/collection"
	"github.com/open-rails/openrails/internal/subscriptionderive"
)

func TestPaidPeriodUsesThePricesCycle(t *testing.T) {
	day := 24 * time.Hour
	start := time.Date(2026, 9, 2, 0, 0, 0, 0, time.UTC)
	end := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	now := end.Add(15 * day)

	makeInput := func(hours, months int, txns []subscriptionderive.PaymentFact, attempts []subscriptionderive.AttemptFact, obs []subscriptionderive.ObservationFact) subscriptionderive.Input {
		return subscriptionderive.Input{
			SubscriptionID:     uuid.New(),
			CustomerID:         uuid.New(),
			Rail:               models.RailNMI,
			CollectionPolicy:   models.CollectionPolicyNMISchedule,
			RailSubscriptionID: "sub_cycle",
			CreatedAt:          start,
			Now:                now,
			Policy:             collection.DefaultPolicy,
			PriceCadence: subscriptionderive.PriceCadence{
				CycleHours:  hours,
				CycleMonths: months,
			},
			Controls: subscriptionderive.MerchantControls{TerminalCancelsArmed: true},
			Facts: []subscriptionderive.Fact{
				{
					ID:          uuid.New(),
					Type:        subscriptionderive.FactOpeningAgreement,
					EffectiveAt: start,
					Opening: &subscriptionderive.OpeningAgreementPayload{
						CollectionPolicy:   models.CollectionPolicyNMISchedule,
						Rail:               models.RailNMI,
						RailSubscriptionID: "sub_cycle",
						PeriodStart:        &start,
						PeriodEnd:          &end,
					},
				},
				{
					ID:           uuid.New(),
					Type:         subscriptionderive.FactProviderReadSettled,
					EffectiveAt:  start,
					ProviderRead: &subscriptionderive.ProviderReadPayload{ReadAt: start, StartedAt: &start},
				},
			},
			Observations: obs,
			Payments:     txns,
			Attempts:     attempts,
		}
	}

	payA := subscriptionderive.PaymentFact{ID: uuid.New(), TransactionID: "a", OccurredAt: end, Succeeded: true}
	payB := subscriptionderive.PaymentFact{ID: uuid.New(), TransactionID: "b", OccurredAt: end.Add(7 * day), Succeeded: true}

	gotWeekly := subscriptionderive.Derive(makeInput(168, 0, []subscriptionderive.PaymentFact{payA, payB}, nil, nil))
	require.NotNil(t, gotWeekly.CurrentPeriodStartsAt)
	require.NotNil(t, gotWeekly.CurrentPeriodEndsAt)
	require.True(t, gotWeekly.CurrentPeriodStartsAt.Equal(end.Add(7*day)), "got %v", gotWeekly.CurrentPeriodStartsAt)
	require.True(t, gotWeekly.CurrentPeriodEndsAt.Equal(end.Add(14*day)), "got %v", gotWeekly.CurrentPeriodEndsAt)

	gotMonthly := subscriptionderive.Derive(makeInput(0, 1, []subscriptionderive.PaymentFact{payA}, nil, nil))
	require.NotNil(t, gotMonthly.CurrentPeriodEndsAt)
	require.True(t, gotMonthly.CurrentPeriodEndsAt.Equal(end.AddDate(0, 1, 0)), "got %v", gotMonthly.CurrentPeriodEndsAt)

	// Two weekly charges followed by a decline at day 10 advances through the paid
	// weekly cycles without requiring two passes.
	decl := subscriptionderive.AttemptFact{
		ID:          uuid.New(),
		AttemptedAt: end.Add(10 * day),
		Kind:        "rebill",
		Outcome:     "declined",
		Rail:        "nmi",
		FailureCode: "200",
	}
	gotBeforeDecline := subscriptionderive.Derive(makeInput(168, 0, []subscriptionderive.PaymentFact{payA, payB}, []subscriptionderive.AttemptFact{decl}, nil))
	require.NotNil(t, gotBeforeDecline.CurrentPeriodEndsAt)
	require.True(t, gotBeforeDecline.CurrentPeriodEndsAt.Equal(end.Add(14*day)), "got %v", gotBeforeDecline.CurrentPeriodEndsAt)

	// Without a cycle, an unplaced charge without a provider date does not invent one.
	gotUnknown := subscriptionderive.Derive(makeInput(0, 0, []subscriptionderive.PaymentFact{payA, payB}, nil, nil))
	require.Nil(t, gotUnknown.CurrentPeriodEndsAt, "unknown cycle must not invent a period end")
}

func TestBillingCycleAddClampsMonthEnd(t *testing.T) {
	monthly := billingCycle{months: 1}

	jan31 := time.Date(2026, time.January, 31, 12, 0, 0, 0, time.UTC)
	wantFeb28 := time.Date(2026, time.February, 28, 12, 0, 0, 0, time.UTC)
	if got := monthly.add(jan31, 1); !got.Equal(wantFeb28) {
		t.Fatalf("Jan 31 + 1 month = %v, want %v", got, wantFeb28)
	}

	mar31 := time.Date(2026, time.March, 31, 12, 0, 0, 0, time.UTC)
	if got := monthly.add(mar31, -1); !got.Equal(wantFeb28) {
		t.Fatalf("Mar 31 - 1 month = %v, want %v", got, wantFeb28)
	}

	jan31Leap := time.Date(2028, time.January, 31, 12, 0, 0, 0, time.UTC)
	wantFeb29 := time.Date(2028, time.February, 29, 12, 0, 0, 0, time.UTC)
	if got := monthly.add(jan31Leap, 1); !got.Equal(wantFeb29) {
		t.Fatalf("Jan 31 leap + 1 month = %v, want %v", got, wantFeb29)
	}
	mar31Leap := time.Date(2028, time.March, 31, 12, 0, 0, 0, time.UTC)
	if got := monthly.add(mar31Leap, -1); !got.Equal(wantFeb29) {
		t.Fatalf("Mar 31 leap - 1 month = %v, want %v", got, wantFeb29)
	}
}

func TestDecideApplyPopulatesCycleFields(t *testing.T) {
	end := time.Date(2026, time.January, 31, 0, 0, 0, 0, time.UTC)
	paidAt := time.Date(2026, time.January, 31, 0, 0, 0, 0, time.UTC)
	declinedAt := time.Date(2026, time.March, 1, 0, 0, 0, 0, time.UTC)
	now := time.Date(2026, time.March, 2, 0, 0, 0, 0, time.UTC)

	local := &LocalSubscription{
		ID:                  uuid.New(),
		Status:              "active",
		Rail:                "nmi",
		CollectionPolicy:    models.CollectionPolicyNMISchedule,
		RailSubscriptionID:  "sub_1",
		CurrentPeriodEndsAt: &end, // nil PeriodStart: Derive must use CycleMonths
		CycleMonths:         1,
	}
	snap := &RemoteSnapshot{
		Provider:  ProviderNMI,
		FetchedAt: now,
		Capabilities: Capabilities{
			Subscriptions: true,
			Transactions:  true,
		},
		Subscriptions: []RemoteSubscription{{
			RailSubscriptionID: "sub_1",
			Status:             SubscriptionStatusActive,
		}},
		Transactions: []RemoteTransaction{
			{TransactionID: "tx_paid", SubscriptionID: "sub_1", Type: TransactionTypeSale, Success: true, OccurredAt: paidAt},
			{TransactionID: "tx_declined", SubscriptionID: "sub_1", Type: TransactionTypeSale, Success: false, OccurredAt: declinedAt},
		},
	}

	act := decideApply(local, snap, now, diffOptions{})
	require.NotNil(t, act)
	require.NotNil(t, act.Reproject)
	wantEnd := time.Date(2026, time.February, 28, 0, 0, 0, 0, time.UTC)
	require.NotNil(t, act.Reproject.DerivedPeriodEnd)
	require.True(t, act.Reproject.DerivedPeriodEnd.Equal(wantEnd), "DerivedPeriodEnd = %v, want %v", act.Reproject.DerivedPeriodEnd, wantEnd)
	require.Equal(t, models.StatusPastDue, act.Reproject.DerivedStatus)
}

func TestDeriveCancelAtPeriodEndNeverRenewsOrParks(t *testing.T) {
	start := time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC)
	end := time.Date(2026, time.February, 1, 0, 0, 0, 0, time.UTC)
	now := time.Date(2026, time.February, 2, 0, 0, 0, 0, time.UTC)
	cancelAt := start.Add(5 * 24 * time.Hour)

	baseInput := func(rail models.Rail, policy models.CollectionPolicy, railSubID string, at time.Time) subscriptionderive.Input {
		return subscriptionderive.Input{
			SubscriptionID:     uuid.New(),
			CustomerID:         uuid.New(),
			Rail:               rail,
			CollectionPolicy:   policy,
			RailSubscriptionID: railSubID,
			CreatedAt:          start,
			Now:                at,
			Policy:             collection.DefaultPolicy,
			PriceCadence:       subscriptionderive.PriceCadence{CycleMonths: 1},
			Controls:           subscriptionderive.MerchantControls{TerminalCancelsArmed: true, EvidenceFloor: start},
			Facts: []subscriptionderive.Fact{
				{
					ID:          uuid.New(),
					Type:        subscriptionderive.FactOpeningAgreement,
					EffectiveAt: start,
					Opening: &subscriptionderive.OpeningAgreementPayload{
						CollectionPolicy:   policy,
						Rail:               rail,
						RailSubscriptionID: railSubID,
						PeriodStart:        &start,
						PeriodEnd:          &end,
					},
				},
				{
					ID:           uuid.New(),
					Type:         subscriptionderive.FactProviderReadSettled,
					EffectiveAt:  start,
					ProviderRead: &subscriptionderive.ProviderReadPayload{ReadAt: start, StartedAt: &start},
				},
				{
					ID:          uuid.New(),
					Type:        subscriptionderive.FactCancelRequested,
					EffectiveAt: cancelAt,
					Cancel:      &subscriptionderive.CancelRequestPayload{Reason: models.EndReasonUser, Immediate: false, CanceledAt: &cancelAt},
				},
			},
		}
	}

	// Past PeriodEnd without snapshot: auto-finalizes to Ended at PeriodEnd, never parks unverified.
	got := subscriptionderive.Derive(baseInput(models.RailStripe, models.CollectionPolicyProvider, "sub_stripe_1", now))
	require.Equal(t, models.StatusEnded, got.Status)
	require.False(t, got.UnverifiedRisk)
	require.NotNil(t, got.EndedAt)
	require.True(t, got.EndedAt.Equal(end))

	// With an active remote subscription and a renewal sale after cancel on NMI,
	// it never revives/renews and emits ChargeAfterCancelIDs.
	paidAt := end.Add(time.Hour)
	payID := uuid.New()
	inLive := baseInput(models.RailNMI, models.CollectionPolicyNMISchedule, "sched_nmi_1", now)
	inLive.Observations = []subscriptionderive.ObservationFact{{
		ID: uuid.New(), ObservedAt: now, Status: subscriptionderive.ObsStatusActive, RailSubscriptionID: "sched_nmi_1",
	}}
	inLive.Payments = []subscriptionderive.PaymentFact{{
		ID: payID, TransactionID: "ch_after_cancel", OccurredAt: paidAt, Succeeded: true,
	}}
	got = subscriptionderive.Derive(inLive)
	require.Equal(t, models.StatusEnded, got.Status)
	require.Contains(t, got.ChargeAfterCancelIDs, payID)

	// With a provider-confirmed canceled subscription after PeriodEnd, it ends cleanly.
	inEnded := baseInput(models.RailStripe, models.CollectionPolicyProvider, "sub_stripe_1", now)
	inEnded.Observations = []subscriptionderive.ObservationFact{{
		ID: uuid.New(), ObservedAt: now, Status: subscriptionderive.ObsStatusCanceled, RailSubscriptionID: "sub_stripe_1",
	}}
	got = subscriptionderive.Derive(inEnded)
	require.Equal(t, models.StatusEnded, got.Status)

	// Before PeriodEnd, provider reporting canceled or absent keeps CancelAtPeriodEnd active until PeriodEnd.
	midPeriod := start.Add(10 * 24 * time.Hour)
	inMidCanceled := baseInput(models.RailNMI, models.CollectionPolicyNMISchedule, "sched_nmi_1", midPeriod)
	inMidCanceled.Observations = []subscriptionderive.ObservationFact{{
		ID: uuid.New(), ObservedAt: midPeriod, Status: subscriptionderive.ObsStatusCanceled, EndReason: models.EndReasonUser, ExhaustiveRoster: true, RailSubscriptionID: "sched_nmi_1",
	}}
	got = subscriptionderive.Derive(inMidCanceled)
	require.Equal(t, models.StatusActive, got.Status)
	require.True(t, got.CancelAtPeriodEnd)

	inMidAbsent := baseInput(models.RailNMI, models.CollectionPolicyNMISchedule, "sched_nmi_1", midPeriod)
	inMidAbsent.Observations = []subscriptionderive.ObservationFact{{
		ID: uuid.New(), ObservedAt: midPeriod, Status: subscriptionderive.ObsStatusAbsent, ExhaustiveRoster: true, RailSubscriptionID: "sched_nmi_1",
	}}
	got = subscriptionderive.Derive(inMidAbsent)
	require.Equal(t, models.StatusActive, got.Status)
	require.True(t, got.CancelAtPeriodEnd)

	// A chargeback still revokes ahead of PeriodEnd.
	inMidCB := baseInput(models.RailNMI, models.CollectionPolicyNMISchedule, "sched_nmi_1", midPeriod)
	inMidCB.Payments = []subscriptionderive.PaymentFact{{
		ID: uuid.New(), TransactionID: "ch_init_cb", OccurredAt: start, Succeeded: true,
	}}
	inMidCB.Observations = []subscriptionderive.ObservationFact{{
		ID: uuid.New(), ObservedAt: midPeriod, Status: subscriptionderive.ObsStatusCanceled, EndReason: models.EndReasonChargeback, RailSubscriptionID: "sched_nmi_1",
	}}
	got = subscriptionderive.Derive(inMidCB)
	require.Equal(t, models.StatusEnded, got.Status)
	require.NotNil(t, got.EndReason)
	require.Equal(t, models.EndReasonChargeback, *got.EndReason)
}

func TestDeriveFirstPartyIgnoresAwaitingMethodAndUnread(t *testing.T) {
	start := time.Date(2025, time.December, 1, 0, 0, 0, 0, time.UTC)
	end := time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC)
	now := end.Add(3 * 24 * time.Hour)

	// Awaiting-method subscription within card-update window never parks unverified.
	inAwaiting := subscriptionderive.Input{
		SubscriptionID:     uuid.New(),
		CustomerID:         uuid.New(),
		Rail:               models.RailNMI,
		CollectionPolicy:   models.CollectionPolicyNMISchedule,
		RailSubscriptionID: "sched_awaiting",
		CreatedAt:          start,
		Now:                now,
		Policy:             collection.DefaultPolicy,
		PriceCadence:       subscriptionderive.PriceCadence{CycleMonths: 1},
		Controls:           subscriptionderive.MerchantControls{TerminalCancelsArmed: true},
		Facts: []subscriptionderive.Fact{
			{
				ID:          uuid.New(),
				Type:        subscriptionderive.FactOpeningAgreement,
				EffectiveAt: start,
				Opening: &subscriptionderive.OpeningAgreementPayload{
					CollectionPolicy:   models.CollectionPolicyNMISchedule,
					Rail:               models.RailNMI,
					RailSubscriptionID: "sched_awaiting",
					PeriodStart:        &start,
					PeriodEnd:          &end,
				},
			},
			{
				ID:           uuid.New(),
				Type:         subscriptionderive.FactProviderReadSettled,
				EffectiveAt:  start,
				ProviderRead: &subscriptionderive.ProviderReadPayload{ReadAt: start, StartedAt: &start},
			},
		},
		Attempts: []subscriptionderive.AttemptFact{{
			ID:          uuid.New(),
			AttemptedAt: end.Add(time.Hour),
			Kind:        "rebill",
			Outcome:     "declined",
			Rail:        "nmi",
			FailureCode: "223",
			FailureText: "Expired card",
		}},
	}
	gotAwaiting := subscriptionderive.Derive(inAwaiting)
	require.Equal(t, models.StatusPastDue, gotAwaiting.Status)
	require.NotNil(t, gotAwaiting.DunningState)
	require.Equal(t, models.DunningStateAwaitingMethod, *gotAwaiting.DunningState)
	require.False(t, gotAwaiting.UnverifiedRisk)

	// Unread active row past grace stays active without marking UnverifiedRisk.
	inUnread := subscriptionderive.Input{
		SubscriptionID:     uuid.New(),
		CustomerID:         uuid.New(),
		Rail:               models.RailNMI,
		CollectionPolicy:   models.CollectionPolicyNMISchedule,
		RailSubscriptionID: "sched_unread",
		CreatedAt:          start,
		Now:                now.Add(15 * 24 * time.Hour),
		Policy:             collection.DefaultPolicy,
		PriceCadence:       subscriptionderive.PriceCadence{CycleMonths: 1},
		Controls:           subscriptionderive.MerchantControls{TerminalCancelsArmed: true},
		Facts: []subscriptionderive.Fact{{
			ID:          uuid.New(),
			Type:        subscriptionderive.FactOpeningAgreement,
			EffectiveAt: start,
			Opening: &subscriptionderive.OpeningAgreementPayload{
				CollectionPolicy:   models.CollectionPolicyNMISchedule,
				Rail:               models.RailNMI,
				RailSubscriptionID: "sched_unread",
				PeriodStart:        &start,
				PeriodEnd:          &end,
			},
		}},
	}
	gotUnread := subscriptionderive.Derive(inUnread)
	require.Equal(t, models.StatusActive, gotUnread.Status)
	require.False(t, gotUnread.UnverifiedRisk)
}

func TestFirstPeriodDelayedStartAndUnpaidDerivation(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	futureNext := time.Date(2027, 1, 5, 0, 0, 0, 0, time.UTC)
	pastStart := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)

	t.Run("delayed start NMI schedule settles first period to next_billing_at", func(t *testing.T) {
		in := subscriptionderive.Input{
			SubscriptionID:     uuid.New(),
			CustomerID:         uuid.New(),
			Rail:               models.RailNMI,
			CollectionPolicy:   models.CollectionPolicyNMISchedule,
			RailSubscriptionID: "sched_delayed",
			CreatedAt:          now.Add(-24 * time.Hour),
			Now:                now,
			Policy:             collection.DefaultPolicy,
			PriceCadence:       subscriptionderive.PriceCadence{CycleHours: 720},
			Controls:           subscriptionderive.MerchantControls{TerminalCancelsArmed: true},
			Facts: []subscriptionderive.Fact{
				{
					ID:          uuid.New(),
					Type:        subscriptionderive.FactOpeningAgreement,
					EffectiveAt: now.Add(-24 * time.Hour),
					Opening: &subscriptionderive.OpeningAgreementPayload{
						CollectionPolicy:   models.CollectionPolicyNMISchedule,
						Rail:               models.RailNMI,
						RailSubscriptionID: "sched_delayed",
					},
				},
				{
					ID:           uuid.New(),
					Type:         subscriptionderive.FactProviderReadSettled,
					EffectiveAt:  now,
					ProviderRead: &subscriptionderive.ProviderReadPayload{ReadAt: now},
				},
			},
			Observations: []subscriptionderive.ObservationFact{{
				ID:                 uuid.New(),
				ObservedAt:         now,
				Status:             subscriptionderive.ObsStatusActive,
				NextBillingAt:      &futureNext,
				StartedAt:          &futureNext,
				IntervalDays:       30,
				RailSubscriptionID: "sched_delayed",
			}},
		}
		got := subscriptionderive.Derive(in)
		require.Equal(t, models.StatusActive, got.Status)
		require.NotNil(t, got.CurrentPeriodEndsAt)
		require.True(t, got.CurrentPeriodEndsAt.Equal(futureNext))
		require.NotNil(t, got.StartedAt)
		require.False(t, got.StartedAt.After(now), "future NMI start_date must never leak into StartedAt, got %v", got.StartedAt)
	})

	t.Run("past-started NMI schedule with zero attempts leaves period end nil without history coverage", func(t *testing.T) {
		in := subscriptionderive.Input{
			SubscriptionID:     uuid.New(),
			CustomerID:         uuid.New(),
			Rail:               models.RailNMI,
			CollectionPolicy:   models.CollectionPolicyNMISchedule,
			RailSubscriptionID: "sched_past_empty",
			CreatedAt:          pastStart,
			Now:                now,
			Policy:             collection.DefaultPolicy,
			PriceCadence:       subscriptionderive.PriceCadence{CycleHours: 720},
			Controls:           subscriptionderive.MerchantControls{TerminalCancelsArmed: true},
			Facts: []subscriptionderive.Fact{
				{
					ID:          uuid.New(),
					Type:        subscriptionderive.FactOpeningAgreement,
					EffectiveAt: pastStart,
					Opening: &subscriptionderive.OpeningAgreementPayload{
						CollectionPolicy:   models.CollectionPolicyNMISchedule,
						Rail:               models.RailNMI,
						RailSubscriptionID: "sched_past_empty",
					},
				},
				{
					ID:           uuid.New(),
					Type:         subscriptionderive.FactProviderReadSettled,
					EffectiveAt:  now,
					ProviderRead: &subscriptionderive.ProviderReadPayload{ReadAt: now, StartedAt: &pastStart},
				},
			},
			Observations: []subscriptionderive.ObservationFact{{
				ID:                 uuid.New(),
				ObservedAt:         now,
				Status:             subscriptionderive.ObsStatusActive,
				NextBillingAt:      &futureNext,
				StartedAt:          &pastStart,
				IntervalDays:       30,
				RailSubscriptionID: "sched_past_empty",
			}},
		}
		got := subscriptionderive.Derive(in)
		require.Equal(t, models.StatusActive, got.Status)
		require.Nil(t, got.CurrentPeriodEndsAt)
	})

	t.Run("unpaid recent decline after approved payment enters past_due", func(t *testing.T) {
		lastPaid := time.Date(2026, 11, 5, 0, 0, 0, 0, time.UTC)
		declinedAt := time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC)
		in := subscriptionderive.Input{
			SubscriptionID:     uuid.New(),
			CustomerID:         uuid.New(),
			Rail:               models.RailNMI,
			CollectionPolicy:   models.CollectionPolicyNMISchedule,
			RailSubscriptionID: "sched_unpaid",
			CreatedAt:          pastStart,
			Now:                now,
			Policy:             collection.DefaultPolicy,
			PriceCadence:       subscriptionderive.PriceCadence{CycleHours: 720},
			Controls:           subscriptionderive.MerchantControls{TerminalCancelsArmed: true},
			Facts: []subscriptionderive.Fact{
				{
					ID:          uuid.New(),
					Type:        subscriptionderive.FactOpeningAgreement,
					EffectiveAt: pastStart,
					Opening: &subscriptionderive.OpeningAgreementPayload{
						CollectionPolicy:   models.CollectionPolicyNMISchedule,
						Rail:               models.RailNMI,
						RailSubscriptionID: "sched_unpaid",
					},
				},
				{
					ID:           uuid.New(),
					Type:         subscriptionderive.FactProviderReadSettled,
					EffectiveAt:  now,
					ProviderRead: &subscriptionderive.ProviderReadPayload{ReadAt: now, StartedAt: &pastStart},
				},
			},
			Observations: []subscriptionderive.ObservationFact{{
				ID:                 uuid.New(),
				ObservedAt:         now,
				Status:             subscriptionderive.ObsStatusActive,
				NextBillingAt:      &futureNext,
				StartedAt:          &pastStart,
				IntervalDays:       30,
				RailSubscriptionID: "sched_unpaid",
			}},
			Payments: []subscriptionderive.PaymentFact{{
				ID: uuid.New(), TransactionID: "tx_ok", OccurredAt: lastPaid, Succeeded: true,
			}},
			Attempts: []subscriptionderive.AttemptFact{{
				ID: uuid.New(), TransactionID: "tx_fail", AttemptedAt: declinedAt, Kind: "rebill", Outcome: "declined", Rail: "nmi", FailureCode: "200",
			}},
		}
		got := subscriptionderive.Derive(in)
		require.Equal(t, models.StatusPastDue, got.Status)
		require.NotNil(t, got.CurrentPeriodStartsAt)
		require.True(t, got.CurrentPeriodStartsAt.Equal(lastPaid))
		require.NotNil(t, got.CurrentPeriodEndsAt)
		require.True(t, got.CurrentPeriodEndsAt.After(*got.CurrentPeriodStartsAt))
	})
}

func TestResumeCutoffMeasuredFromUnpaidDueDate(t *testing.T) {
	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	historyCursor := now.AddDate(0, -7, 0)

	t.Run("annual_first_soft_decline_enters_past_due_not_cancels", func(t *testing.T) {
		lastPaid := time.Date(2025, 12, 1, 0, 0, 0, 0, time.UTC)
		declinedAt := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
		nextBill := time.Date(2027, 12, 1, 0, 0, 0, 0, time.UTC)
		in := subscriptionderive.Input{
			SubscriptionID:     uuid.New(),
			CustomerID:         uuid.New(),
			Rail:               models.RailNMI,
			CollectionPolicy:   models.CollectionPolicyNMISchedule,
			RailSubscriptionID: "sched_annual_1",
			CreatedAt:          lastPaid,
			Now:                now,
			Policy:             collection.DefaultPolicy,
			PriceCadence:       subscriptionderive.PriceCadence{CycleMonths: 12},
			Controls:           subscriptionderive.MerchantControls{TerminalCancelsArmed: true, HistoryCursor: &historyCursor},
			Facts: []subscriptionderive.Fact{
				{
					ID:          uuid.New(),
					Type:        subscriptionderive.FactOpeningAgreement,
					EffectiveAt: lastPaid,
					Opening: &subscriptionderive.OpeningAgreementPayload{
						CollectionPolicy:   models.CollectionPolicyNMISchedule,
						Rail:               models.RailNMI,
						RailSubscriptionID: "sched_annual_1",
					},
				},
				{
					ID:           uuid.New(),
					Type:         subscriptionderive.FactProviderReadSettled,
					EffectiveAt:  now,
					ProviderRead: &subscriptionderive.ProviderReadPayload{ReadAt: now, StartedAt: &lastPaid},
				},
			},
			Observations: []subscriptionderive.ObservationFact{{
				ID: uuid.New(), ObservedAt: now, Status: subscriptionderive.ObsStatusActive, NextBillingAt: &nextBill, StartedAt: &lastPaid, IntervalMonths: 12, RailSubscriptionID: "sched_annual_1",
			}},
			Payments: []subscriptionderive.PaymentFact{{
				ID: uuid.New(), TransactionID: "tx_ann_ok", OccurredAt: lastPaid, Succeeded: true,
			}},
			Attempts: []subscriptionderive.AttemptFact{{
				ID: uuid.New(), TransactionID: "tx_ann_fail", AttemptedAt: declinedAt, Kind: "rebill", Outcome: "declined", Rail: "nmi", FailureCode: "200",
			}},
		}
		got := subscriptionderive.Derive(in)
		require.Equal(t, models.StatusPastDue, got.Status, "annual sub 11d overdue must enter past_due, not cancel")
	})

	t.Run("annual_7_months_overdue_cancels_at_cutoff", func(t *testing.T) {
		periodStart := time.Date(2025, 5, 1, 0, 0, 0, 0, time.UTC)
		periodEnd := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
		nextBill := time.Date(2027, 5, 1, 0, 0, 0, 0, time.UTC)
		in := subscriptionderive.Input{
			SubscriptionID:     uuid.New(),
			CustomerID:         uuid.New(),
			Rail:               models.RailNMI,
			CollectionPolicy:   models.CollectionPolicyNMISchedule,
			RailSubscriptionID: "sched_annual_old",
			CreatedAt:          periodStart,
			Now:                now,
			Policy:             collection.DefaultPolicy,
			PriceCadence:       subscriptionderive.PriceCadence{CycleMonths: 12},
			Controls:           subscriptionderive.MerchantControls{TerminalCancelsArmed: true, HistoryCursor: &historyCursor},
			Facts: []subscriptionderive.Fact{
				{
					ID:          uuid.New(),
					Type:        subscriptionderive.FactOpeningAgreement,
					EffectiveAt: periodStart,
					Opening: &subscriptionderive.OpeningAgreementPayload{
						CollectionPolicy:   models.CollectionPolicyNMISchedule,
						Rail:               models.RailNMI,
						RailSubscriptionID: "sched_annual_old",
						PeriodStart:        &periodStart,
						PeriodEnd:          &periodEnd,
					},
				},
				{
					ID:           uuid.New(),
					Type:         subscriptionderive.FactProviderReadSettled,
					EffectiveAt:  now,
					ProviderRead: &subscriptionderive.ProviderReadPayload{ReadAt: now, StartedAt: &periodStart},
				},
				{
					ID:          uuid.New(),
					Type:        subscriptionderive.FactCollectionResumed,
					EffectiveAt: now,
					CollectionResumed: &subscriptionderive.CollectionResumedPayload{
						PeriodStart: periodStart,
						Due:         periodEnd,
						ResumedAt:   &now,
					},
				},
			},
			Observations: []subscriptionderive.ObservationFact{{
				ID: uuid.New(), ObservedAt: now, Status: subscriptionderive.ObsStatusActive, NextBillingAt: &nextBill, IntervalMonths: 12, RailSubscriptionID: "sched_annual_old",
			}},
		}
		got := subscriptionderive.Derive(in)
		require.Equal(t, models.StatusEnded, got.Status, "annual sub >6m past unpaid PeriodEnd must cancel at ResumeCutoff")
		require.NotNil(t, got.EndReason)
		require.Equal(t, models.EndReasonUnpaidCutoff, *got.EndReason)
	})
}
