package reconcile

import (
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

	// With a provider-confirmed canceled subscription, it transitions to TransitionCancel.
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
}

func TestDecideFirstPartyIgnoresAwaitingMethodAndUnverified(t *testing.T) {
	end := time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC)
	graceEnd := end.Add(14 * 24 * time.Hour)
	now := graceEnd.Add(24 * time.Hour)

	awaiting := SubscriptionState{
		CollectionPolicy:   models.CollectionPolicyNMISchedule,
		Status:             string(models.StatusPastDue),
		SubStatus:          string(models.SubStatusAwaitingMethod),
		SyncStatus:         string(models.SyncStatusVerified),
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
		SyncStatus:         string(models.SyncStatusUnverified),
		Rail:               "nmi",
		RailSubscriptionID: "sched_unverified",
		PeriodEnd:          &end,
	}
	if d := Decide(unverified, EvidenceBundle{}, now, DefaultDunningWindow); d.Kind != TransitionNone {
		t.Fatalf("unverified active past grace must stay TransitionNone, got %+v", d)
	}
}
