package reconcile

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/open-rails/openrails/internal/db/models"
)

// A renewal adds its price's cycle per charge, never the paid period's width:
// an import's runway spans many cycles.
func TestPaidPeriodUsesThePricesCycle(t *testing.T) {
	day := 24 * time.Hour
	end := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	weekly := billingCycle{hours: 168}
	charge := func(id string, at time.Time) RemoteTransaction {
		return RemoteTransaction{TransactionID: id, Type: TransactionTypeSale, Success: true, OccurredAt: at}
	}
	txns := []RemoteTransaction{charge("a", end), charge("b", end.Add(7*day))}

	from, to := paidPeriod(txns, end.Add(-day), &end, weekly, nil)
	if from == nil || to == nil || !to.Equal(end.Add(14*day)) || !from.Equal(end.Add(7*day)) {
		t.Fatalf("two weekly charges from a 60-day runway's end paid %v to %v, want two weeks", from, to)
	}
	monthly := billingCycle{months: 1}
	if _, to := paidPeriod(txns[:1], end.Add(-day), &end, monthly, nil); to == nil || !to.Equal(end.AddDate(0, 1, 0)) {
		t.Fatalf("a monthly charge paid to %v, want a calendar month", to)
	}
	next := end.Add(30 * day)
	if from, to := paidPeriod(txns, end.Add(-day), &end, billingCycle{}, &RemoteSubscription{NextBillingAt: &next}); from == nil || !from.Equal(end) || !to.Equal(next) {
		t.Fatalf("without a cycle only the provider's date bounds it: %v to %v", from, to)
	}

	declined := end.Add(10 * day)
	d := renewPaidPeriods(txns, end.Add(-day), declined, &end, weekly, Decision{})
	if d.Kind != TransitionRenew || !d.NewPeriodEnd.Equal(end.Add(14*day)) || !d.NewPeriodStart.Equal(end.Add(7*day)) {
		t.Fatalf("renewed before a decline: %+v", d)
	}
	if d := renewPaidPeriods(txns, end.Add(-day), declined, &end, billingCycle{}, Decision{}); d.Kind != TransitionNone {
		t.Fatalf("an unknown cycle renews nothing: %+v", d)
	}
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

	// Leap year: Jan 31 2028 + 1 month -> Feb 29 2028; Mar 31 2028 - 1 month -> Feb 29 2028.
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
	paidAt := time.Date(2026, time.February, 1, 0, 0, 0, 0, time.UTC)
	declinedAt := time.Date(2026, time.March, 1, 0, 0, 0, 0, time.UTC)
	now := time.Date(2026, time.March, 2, 0, 0, 0, 0, time.UTC)

	local := &LocalSubscription{
		Status:              "active",
		Rail:                "nmi",
		RailSubscriptionID:  "sub_1",
		CurrentPeriodEndsAt: &end, // nil PeriodStart: Decide must use CycleMonths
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
	if act == nil || act.Decide == nil {
		t.Fatalf("expected decideApply action, got nil")
	}
	d := act.Decide.Decision
	if d.Kind != TransitionRenew {
		t.Fatalf("expected TransitionRenew using CycleMonths, got %+v", d)
	}
	wantEnd := time.Date(2026, time.February, 28, 0, 0, 0, 0, time.UTC)
	if d.NewPeriodEnd == nil || !d.NewPeriodEnd.Equal(wantEnd) {
		t.Fatalf("NewPeriodEnd = %v, want %v", d.NewPeriodEnd, wantEnd)
	}
}

func TestDecideCancelAtPeriodEndNeverRenewsOrParks(t *testing.T) {
	start := time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC)
	end := time.Date(2026, time.February, 1, 0, 0, 0, 0, time.UTC)
	now := time.Date(2026, time.February, 2, 0, 0, 0, 0, time.UTC)

	sub := SubscriptionState{
		Status:             "active",
		CancelAtPeriodEnd:  true,
		Rail:               "stripe",
		RailSubscriptionID: "sub_stripe_1",
		PeriodStart:        &start,
		PeriodEnd:          &end,
		CycleMonths:        1,
	}

	// Without a snapshot past PeriodEnd, a scheduled period-end cancel stays
	// TransitionNone (never parks unverified on the clock).
	if d := Decide(sub, EvidenceBundle{}, now, DefaultDunningWindow); d.Kind != TransitionNone {
		t.Fatalf("no-snapshot cancel_at_period_end = %+v, want TransitionNone", d)
	}

	// With an active remote subscription and a renewal sale, it still never renews
	// (leaving charge-after-cancel handling to backfill).
	paidAt := end.Add(time.Hour)
	liveSnap := &RemoteSnapshot{
		Provider:     ProviderStripe,
		FetchedAt:    now,
		Capabilities: Capabilities{Subscriptions: true, Transactions: true},
		Subscriptions: []RemoteSubscription{{
			RailSubscriptionID: "sub_stripe_1",
			Status:             SubscriptionStatusActive,
		}},
		Transactions: []RemoteTransaction{{
			TransactionID:  "ch_after_cancel",
			SubscriptionID: "sub_stripe_1",
			Type:           TransactionTypeSale,
			Success:        true,
			OccurredAt:     paidAt,
		}},
	}
	d := Decide(sub, EvidenceBundle{Snapshot: liveSnap, EvidenceFloor: start}, now, DefaultDunningWindow)
	if d.Kind != TransitionNone {
		t.Fatalf("live-snapshot cancel_at_period_end = %+v, want TransitionNone", d)
	}
	if len(d.Backfill) != 1 || d.Backfill[0].TransactionID != "ch_after_cancel" {
		t.Fatalf("expected backfill to retain charge-after-cancel txn, got %+v", d.Backfill)
	}

	// With a provider-confirmed canceled subscription after PeriodEnd, it transitions to TransitionCancel.
	endedSnap := &RemoteSnapshot{
		Provider:     ProviderStripe,
		FetchedAt:    now,
		Capabilities: Capabilities{Subscriptions: true, Transactions: true},
		Subscriptions: []RemoteSubscription{{
			RailSubscriptionID: "sub_stripe_1",
			Status:             SubscriptionStatusCanceled,
		}},
	}
	d = Decide(sub, EvidenceBundle{Snapshot: endedSnap, EvidenceFloor: start}, now, DefaultDunningWindow)
	if d.Kind != TransitionCancel || !d.RemoteGone {
		t.Fatalf("canceled-snapshot cancel_at_period_end = %+v, want TransitionCancel (RemoteGone)", d)
	}

	// Before PeriodEnd, a provider reporting the schedule canceled or absent is
	// expected for scheduled period-end cancels (e.g. NMI deleted schedules or
	// imported future-dated cancels): stay TransitionNone until PeriodEnd.
	midPeriod := start.Add(10 * 24 * time.Hour)
	nmiSub := SubscriptionState{
		Status:             "active",
		CancelAtPeriodEnd:  true,
		Rail:               "nmi",
		RailSubscriptionID: "sched_nmi_1",
		PeriodStart:        &start,
		PeriodEnd:          &end,
		CycleMonths:        1,
	}
	nmiCanceledSnap := &RemoteSnapshot{
		Provider:     ProviderNMI,
		FetchedAt:    midPeriod,
		Capabilities: Capabilities{Subscriptions: true, Transactions: true},
		Coverage:     SnapshotCoverage{SubscriptionsExhaustive: true},
		Subscriptions: []RemoteSubscription{{
			RailSubscriptionID: "sched_nmi_1",
			Status:             SubscriptionStatusCanceled,
			EndReason:          "user",
		}},
	}
	if d := Decide(nmiSub, EvidenceBundle{Snapshot: nmiCanceledSnap, EvidenceFloor: start}, midPeriod, DefaultDunningWindow); d.Kind != TransitionNone || d.Reason != "cancel_at_period_end_scheduled" {
		t.Fatalf("mid-period canceled-snapshot cancel_at_period_end = %+v, want TransitionNone(cancel_at_period_end_scheduled)", d)
	}
	nmiAbsentSnap := &RemoteSnapshot{
		Provider:     ProviderNMI,
		FetchedAt:    midPeriod,
		Capabilities: Capabilities{Subscriptions: true, Transactions: true},
		Coverage:     SnapshotCoverage{SubscriptionsExhaustive: true},
	}
	if d := Decide(nmiSub, EvidenceBundle{Snapshot: nmiAbsentSnap, EvidenceFloor: start}, midPeriod, DefaultDunningWindow); d.Kind != TransitionNone || d.Reason != "cancel_at_period_end_scheduled" {
		t.Fatalf("mid-period absent-snapshot cancel_at_period_end = %+v, want TransitionNone(cancel_at_period_end_scheduled)", d)
	}
	// A chargeback still revokes ahead of PeriodEnd.
	nmiChargebackSnap := &RemoteSnapshot{
		Provider:     ProviderNMI,
		FetchedAt:    midPeriod,
		Capabilities: Capabilities{Subscriptions: true, Transactions: true},
		Subscriptions: []RemoteSubscription{{
			RailSubscriptionID: "sched_nmi_1",
			Status:             SubscriptionStatusCanceled,
			EndReason:          "chargeback",
		}},
	}
	if d := Decide(nmiSub, EvidenceBundle{Snapshot: nmiChargebackSnap, EvidenceFloor: start}, midPeriod, DefaultDunningWindow); d.Kind != TransitionCancel || !d.RemoteGone {
		t.Fatalf("mid-period chargeback-snapshot cancel_at_period_end = %+v, want TransitionCancel (RemoteGone)", d)
	}
}

func TestDecideFirstPartyIgnoresAwaitingMethodAndUnverified(t *testing.T) {
	end := time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC)
	graceEnd := end.Add(14 * 24 * time.Hour)
	now := graceEnd.Add(24 * time.Hour)

	awaiting := SubscriptionState{
		CollectionPolicy:   models.CollectionPolicyNMISchedule,
		Status:             string(models.StatusPastDue),
		DunningState:       string(models.DunningStateAwaitingMethod),
		Rail:               "nmi",
		RailSubscriptionID: "sched_awaiting",
		PeriodEnd:          &end,
		GraceEndsAt:        &graceEnd,
	}
	if d := Decide(awaiting, EvidenceBundle{}, now, DefaultDunningWindow); d.Kind != TransitionNone {
		t.Fatalf("awaiting_method past grace must stay TransitionNone, got %+v", d)
	}

	unverified := SubscriptionState{
		CollectionPolicy:   models.CollectionPolicyNMISchedule,
		Status:             string(models.StatusActive),
		Unread:             true,
		Rail:               "nmi",
		RailSubscriptionID: "sched_unverified",
		PeriodEnd:          &end,
	}
	if d := Decide(unverified, EvidenceBundle{}, now, DefaultDunningWindow); d.Kind != TransitionNone {
		t.Fatalf("unverified active past grace must stay TransitionNone, got %+v", d)
	}
}

func TestFirstPeriodDecisionDelayedStartAndResumeLastPaid(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	futureNext := time.Date(2027, 1, 5, 0, 0, 0, 0, time.UTC)
	pastStart := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)

	t.Run("delayed start NMI schedule settles first period and omits future StatedStart", func(t *testing.T) {
		sub := SubscriptionState{
			CycleHours:         720,
			CollectionPolicy:   models.CollectionPolicyNMISchedule,
			Status:             string(models.StatusActive),
			Rail:               string(models.RailNMI),
			RailSubscriptionID: "sched_delayed",
		}
		snap := &RemoteSnapshot{
			Provider:     ProviderNMI,
			FetchedAt:    now,
			Capabilities: Capabilities{Subscriptions: true, Transactions: true},
			Subscriptions: []RemoteSubscription{{
				RailSubscriptionID: "sched_delayed",
				Status:             SubscriptionStatusActive,
				NextBillingAt:      &futureNext,
				StartedAt:          &futureNext,
				IntervalDays:       30,
				Raw:                json.RawMessage(`{"source":"nmi_recurring_v5","subscription":{"id":"sched_delayed","start_date":"2027-01-05","next_billing_date":"2027-01-05"}}`),
			}},
		}
		d := Decide(sub, EvidenceBundle{Snapshot: snap}, now, DefaultDunningWindow)
		if d.Kind != TransitionFirstPeriod || d.Reason != "first_read_delayed_start" {
			t.Fatalf("got %s (%s), want TransitionFirstPeriod (first_read_delayed_start)", d.Kind, d.Reason)
		}
		wantStart := futureNext.Add(-30 * 24 * time.Hour)
		if d.NewPeriodStart == nil || !d.NewPeriodStart.Equal(wantStart) {
			t.Fatalf("NewPeriodStart = %v, want %v", d.NewPeriodStart, wantStart)
		}
		if d.NewPeriodEnd == nil || !d.NewPeriodEnd.Equal(futureNext) {
			t.Fatalf("NewPeriodEnd = %v, want %v", d.NewPeriodEnd, futureNext)
		}
		if d.StatedStart != nil {
			t.Fatalf("future NMI start_date must not leak into StatedStart, got %v", d.StatedStart)
		}
	})

	t.Run("delayed start detected from Raw when StartedAt is nil", func(t *testing.T) {
		sub := SubscriptionState{
			CycleHours:         720,
			CollectionPolicy:   models.CollectionPolicyNMISchedule,
			Status:             string(models.StatusActive),
			Rail:               string(models.RailNMI),
			RailSubscriptionID: "sched_delayed_raw",
		}
		snap := &RemoteSnapshot{
			Provider:     ProviderNMI,
			FetchedAt:    now,
			Capabilities: Capabilities{Subscriptions: true, Transactions: true},
			Subscriptions: []RemoteSubscription{{
				RailSubscriptionID: "sched_delayed_raw",
				Status:             SubscriptionStatusActive,
				NextBillingAt:      &futureNext,
				IntervalDays:       30,
				Raw:                json.RawMessage(`{"source":"nmi_recurring_v5","subscription":{"id":"sched_delayed_raw","start_date":"2027-01-05","next_billing_date":"2027-01-05"}}`),
			}},
		}
		d := Decide(sub, EvidenceBundle{Snapshot: snap}, now, DefaultDunningWindow)
		if d.Kind != TransitionFirstPeriod || d.Reason != "first_read_delayed_start" {
			t.Fatalf("got %s (%s), want TransitionFirstPeriod (first_read_delayed_start)", d.Kind, d.Reason)
		}
	})

	t.Run("past-started NMI schedule with zero attempts stays first_read_no_attempt", func(t *testing.T) {
		sub := SubscriptionState{
			CycleHours:         720,
			CollectionPolicy:   models.CollectionPolicyNMISchedule,
			Status:             string(models.StatusActive),
			Rail:               string(models.RailNMI),
			RailSubscriptionID: "sched_past_empty",
		}
		snap := &RemoteSnapshot{
			Provider:     ProviderNMI,
			FetchedAt:    now,
			Capabilities: Capabilities{Subscriptions: true, Transactions: true},
			Subscriptions: []RemoteSubscription{{
				RailSubscriptionID: "sched_past_empty",
				Status:             SubscriptionStatusActive,
				NextBillingAt:      &futureNext,
				StartedAt:          &pastStart,
				IntervalDays:       30,
			}},
		}
		d := Decide(sub, EvidenceBundle{Snapshot: snap}, now, DefaultDunningWindow)
		if d.Kind != TransitionNone || d.Reason != "first_read_no_attempt" {
			t.Fatalf("got %s (%s), want TransitionNone (first_read_no_attempt)", d.Kind, d.Reason)
		}
	})

	t.Run("first_read_unpaid carries last approved charge in NewPeriodStart", func(t *testing.T) {
		lastPaid := time.Date(2026, 11, 5, 0, 0, 0, 0, time.UTC)
		declinedAt := time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC)
		sub := SubscriptionState{
			CycleHours:         720,
			CollectionPolicy:   models.CollectionPolicyNMISchedule,
			Status:             string(models.StatusActive),
			Rail:               string(models.RailNMI),
			RailSubscriptionID: "sched_unpaid",
		}
		snap := &RemoteSnapshot{
			Provider:     ProviderNMI,
			FetchedAt:    now,
			Capabilities: Capabilities{Subscriptions: true, Transactions: true},
			Subscriptions: []RemoteSubscription{{
				RailSubscriptionID: "sched_unpaid",
				Status:             SubscriptionStatusActive,
				NextBillingAt:      &futureNext,
				StartedAt:          &pastStart,
				IntervalDays:       30,
			}},
			Transactions: []RemoteTransaction{
				{TransactionID: "tx_ok", SubscriptionID: "sched_unpaid", Type: TransactionTypeSale, Success: true, OccurredAt: lastPaid},
				{TransactionID: "tx_fail", SubscriptionID: "sched_unpaid", Type: TransactionTypeDecline, Success: false, OccurredAt: declinedAt},
			},
		}
		d := Decide(sub, EvidenceBundle{Snapshot: snap}, now, DefaultDunningWindow)
		if d.Kind != TransitionResume || d.Reason != "first_read_unpaid" {
			t.Fatalf("got %s (%s), want TransitionResume (first_read_unpaid)", d.Kind, d.Reason)
		}
		if d.NewPeriodStart == nil || !d.NewPeriodStart.Equal(lastPaid) {
			t.Fatalf("NewPeriodStart = %v, want %v", d.NewPeriodStart, lastPaid)
		}
		if d.ResumeDue == nil || !d.ResumeDue.After(*d.NewPeriodStart) {
			t.Fatalf("ResumeDue = %v must be after NewPeriodStart %v", d.ResumeDue, d.NewPeriodStart)
		}
	})
}

func TestResumeCutoffMeasuredFromUnpaidDueDate(t *testing.T) {
	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)

	t.Run("firstPeriodDecision_annual_first_soft_decline_resumes_not_cancels", func(t *testing.T) {
		lastPaid := time.Date(2025, 12, 1, 0, 0, 0, 0, time.UTC)
		declinedAt := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
		nextBill := time.Date(2027, 12, 1, 0, 0, 0, 0, time.UTC)
		sub := SubscriptionState{
			CycleMonths:        12,
			CollectionPolicy:   models.CollectionPolicyNMISchedule,
			Status:             string(models.StatusActive),
			Rail:               string(models.RailNMI),
			RailSubscriptionID: "sched_annual_1",
		}
		snap := &RemoteSnapshot{
			Provider:     ProviderNMI,
			FetchedAt:    now,
			Capabilities: Capabilities{Subscriptions: true, Transactions: true},
			Subscriptions: []RemoteSubscription{{
				RailSubscriptionID: "sched_annual_1",
				Status:             SubscriptionStatusActive,
				NextBillingAt:      &nextBill,
				StartedAt:          &lastPaid,
				IntervalMonths:     12,
			}},
			Transactions: []RemoteTransaction{
				{TransactionID: "tx_ann_ok", SubscriptionID: "sched_annual_1", Type: TransactionTypeSale, Success: true, OccurredAt: lastPaid},
				{TransactionID: "tx_ann_fail", SubscriptionID: "sched_annual_1", Type: TransactionTypeDecline, Success: false, OccurredAt: declinedAt, DeclineCode: "200"},
			},
		}
		d := Decide(sub, EvidenceBundle{Snapshot: snap}, now, DefaultDunningWindow)
		if d.Kind != TransitionResume || d.Reason != "first_read_unpaid" {
			t.Fatalf("annual sub 11d overdue must resume, got %s (%s)", d.Kind, d.Reason)
		}
	})

	t.Run("firstPeriodDecision_annual_without_approved_in_window_resumes_not_cancels", func(t *testing.T) {
		started := time.Date(2025, 12, 1, 0, 0, 0, 0, time.UTC)
		declinedAt := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
		nextBill := time.Date(2027, 12, 1, 0, 0, 0, 0, time.UTC)
		sub := SubscriptionState{
			CycleMonths:        12,
			CollectionPolicy:   models.CollectionPolicyNMISchedule,
			Status:             string(models.StatusActive),
			Rail:               string(models.RailNMI),
			RailSubscriptionID: "sched_annual_no_app",
		}
		snap := &RemoteSnapshot{
			Provider:     ProviderNMI,
			FetchedAt:    now,
			Capabilities: Capabilities{Subscriptions: true, Transactions: true},
			Subscriptions: []RemoteSubscription{{
				RailSubscriptionID: "sched_annual_no_app",
				Status:             SubscriptionStatusActive,
				NextBillingAt:      &nextBill,
				StartedAt:          &started,
				IntervalMonths:     12,
			}},
			Transactions: []RemoteTransaction{
				{TransactionID: "tx_ann_fail", SubscriptionID: "sched_annual_no_app", Type: TransactionTypeDecline, Success: false, OccurredAt: declinedAt, DeclineCode: "200"},
			},
		}
		d := Decide(sub, EvidenceBundle{Snapshot: snap}, now, DefaultDunningWindow)
		if d.Kind != TransitionResume || d.Reason != "first_read_unpaid" {
			t.Fatalf("annual sub 11d overdue without approved sale in window must resume, got %s (%s)", d.Kind, d.Reason)
		}
	})

	t.Run("ResumeDecision_annual_first_soft_decline_resumes_not_cancels", func(t *testing.T) {
		periodStart := time.Date(2025, 12, 1, 0, 0, 0, 0, time.UTC)
		periodEnd := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
		nextBill := time.Date(2027, 12, 1, 0, 0, 0, 0, time.UTC)
		sub := SubscriptionState{
			CycleMonths:        12,
			CollectionPolicy:   models.CollectionPolicyNMISchedule,
			Status:             string(models.StatusActive),
			Rail:               string(models.RailNMI),
			RailSubscriptionID: "sched_annual_resume",
			PeriodStart:        &periodStart,
			PeriodEnd:          &periodEnd,
		}
		snap := &RemoteSnapshot{
			Provider:  ProviderNMI,
			FetchedAt: now,
			Subscriptions: []RemoteSubscription{{
				RailSubscriptionID: "sched_annual_resume",
				Status:             SubscriptionStatusActive,
				NextBillingAt:      &nextBill,
				IntervalMonths:     12,
			}},
		}
		d, ok := ResumeDecision(sub, snap, now)
		if !ok || d.Kind != TransitionResume {
			t.Fatalf("annual sub 11d past PeriodEnd must TransitionResume, got ok=%v %+v", ok, d)
		}
	})

	t.Run("ResumeDecision_annual_7_months_overdue_cancels_at_cutoff", func(t *testing.T) {
		periodStart := time.Date(2025, 5, 1, 0, 0, 0, 0, time.UTC)
		periodEnd := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
		nextBill := time.Date(2027, 5, 1, 0, 0, 0, 0, time.UTC)
		sub := SubscriptionState{
			CycleMonths:        12,
			CollectionPolicy:   models.CollectionPolicyNMISchedule,
			Status:             string(models.StatusActive),
			Rail:               string(models.RailNMI),
			RailSubscriptionID: "sched_annual_old",
			PeriodStart:        &periodStart,
			PeriodEnd:          &periodEnd,
		}
		snap := &RemoteSnapshot{
			Provider:  ProviderNMI,
			FetchedAt: now,
			Subscriptions: []RemoteSubscription{{
				RailSubscriptionID: "sched_annual_old",
				Status:             SubscriptionStatusActive,
				NextBillingAt:      &nextBill,
				IntervalMonths:     12,
			}},
		}
		d, ok := ResumeDecision(sub, snap, now)
		if !ok || d.Kind != TransitionCancel || d.Reason != reasonResumeCutoff {
			t.Fatalf("annual sub >6m past unpaid PeriodEnd must cancel at ResumeCutoff, got ok=%v %+v", ok, d)
		}
	})
}
