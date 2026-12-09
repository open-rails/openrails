package lifecycle_test

import (
	"errors"
	"testing"
	"time"

	"github.com/open-rails/openrails/internal/lifecycle"
)

func TestRenewalReanchored(t *testing.T) {
	end := time.Date(2026, time.December, 1, 0, 0, 0, 0, time.UTC)
	now := end.AddDate(0, 1, 1)
	for _, tc := range []struct {
		name string
		snap lifecycle.Snapshot
		at   time.Time
		ok   bool
	}{
		{"active", lifecycle.Snapshot{Owner: lifecycle.Engine, Status: lifecycle.Active}, now, true},
		{"past due", lifecycle.Snapshot{Owner: lifecycle.Engine, Status: lifecycle.PastDue, SubStatus: lifecycle.SubRetrying}, now, true},
		{"ended", lifecycle.Snapshot{Owner: lifecycle.Engine, Status: lifecycle.Ended}, now, false},
		{"scheduled cancel", lifecycle.Snapshot{Owner: lifecycle.Engine, Status: lifecycle.Active, CancelAtPeriodEnd: true}, now, false},
		{"provider owned", lifecycle.Snapshot{Owner: lifecycle.Provider, Status: lifecycle.Active}, now, false},
		{"same boundary", lifecycle.Snapshot{Owner: lifecycle.Engine, Status: lifecycle.Active}, end, false},
		{"earlier boundary", lifecycle.Snapshot{Owner: lifecycle.Engine, Status: lifecycle.Active}, end.Add(-time.Hour), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.snap.PaidThrough = end
			got, effects, err := lifecycle.Apply(tc.snap, lifecycle.RenewalReanchored{At: tc.at})
			if !tc.ok {
				if !errors.Is(err, lifecycle.ErrIllegal) || got != tc.snap || len(effects) != 0 {
					t.Fatalf("want an illegal transition without effects, got %+v, %v, %v", got, effects, err)
				}
				return
			}
			if err != nil || got.Status != lifecycle.Active || got.SubStatus != "" || !got.PaidThrough.Equal(now) {
				t.Fatalf("want an active subscription due now, got %+v, %v", got, err)
			}
			if tc.snap.Status == lifecycle.PastDue {
				if len(effects) != 1 || effects[0] != (lifecycle.CloseDunning{}) {
					t.Fatalf("want only CloseDunning, got %v", effects)
				}
			} else if len(effects) != 0 {
				t.Fatalf("want no effects, got %v", effects)
			}
		})
	}
}

// A provider's charge after a member's cancel restores it only on a schedule
// the provider charges, and never once OpenRails ended it there.
func TestRenewalPaidRestoresOnlyAProviderOwnedMembersCancel(t *testing.T) {
	end := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	paid := lifecycle.RenewalPaid{PeriodStart: end, PeriodEnd: end.AddDate(0, 1, 0)}
	for _, tc := range []struct {
		name     string
		snap     lifecycle.Snapshot
		restored bool
	}{
		{"provider-owned member cancel", lifecycle.Snapshot{Owner: lifecycle.Provider, CancelKind: lifecycle.CancelUser}, true},
		{"a chargeback", lifecycle.Snapshot{Owner: lifecycle.Provider, CancelKind: lifecycle.CancelChargeback}, false},
		{"an NMI schedule's member cancel", lifecycle.Snapshot{Owner: lifecycle.NMISchedule, CancelKind: lifecycle.CancelUser}, false},
		{"a lapse", lifecycle.Snapshot{Owner: lifecycle.NMISchedule, CancelKind: lifecycle.CancelExpired}, true},
	} {
		tc.snap.Status, tc.snap.SubStatus, tc.snap.PaidThrough, tc.snap.EndedAt = lifecycle.Ended, lifecycle.EndedSubStatus(tc.snap.CancelKind), end, end
		next, _, err := lifecycle.Apply(tc.snap, paid)
		if tc.restored && (err != nil || next.Status != lifecycle.Active) {
			t.Errorf("%s: want restored, got %s, %v", tc.name, next.Status, err)
		}
		if !tc.restored && !errors.Is(err, lifecycle.ErrTerminal) {
			t.Errorf("%s: want ErrTerminal, got %s, %v", tc.name, next.Status, err)
		}
	}
}

func TestCancelAtPeriodEndLifecycle(t *testing.T) {
	now := time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC)
	periodEnd := now.Add(15 * 24 * time.Hour)
	active := lifecycle.Snapshot{Status: lifecycle.Active, Owner: lifecycle.Engine, PaidThrough: periodEnd}

	// Period-end cancel keeps status active with cancel_at_period_end = true
	// and emits NoticeCanceled instead of NoticeEnded.
	scheduled, effects, err := lifecycle.Apply(active, lifecycle.Cancel{Kind: lifecycle.CancelUser, At: now})
	if err != nil {
		t.Fatalf("period-end cancel: %v", err)
	}
	if scheduled.Status != lifecycle.Active || !scheduled.CancelAtPeriodEnd || !scheduled.EndedAt.IsZero() || scheduled.CancelKind != lifecycle.CancelUser {
		t.Fatalf("unexpected scheduled snapshot: %+v", scheduled)
	}
	var sawCanceled, sawEnded bool
	for _, e := range effects {
		if n, ok := e.(lifecycle.Notify); ok {
			if n.Kind == lifecycle.NoticeCanceled {
				sawCanceled = true
			}
			if n.Kind == lifecycle.NoticeEnded {
				sawEnded = true
			}
		}
	}
	if !sawCanceled || sawEnded {
		t.Fatalf("want NoticeCanceled without NoticeEnded, got canceled=%v ended=%v", sawCanceled, sawEnded)
	}

	// Overdue and late declines do not touch a period-end-canceling row.
	if next, effs, err := lifecycle.Apply(scheduled, lifecycle.RenewalOverdue{}); err != nil || next != scheduled || len(effs) != 0 {
		t.Fatalf("RenewalOverdue should be no-op: next=%+v effs=%v err=%v", next, effs, err)
	}
	if next, effs, err := lifecycle.Apply(scheduled, lifecycle.RenewalDeclined{PeriodStart: periodEnd, At: periodEnd}); err != nil || next != scheduled || len(effs) != 0 {
		t.Fatalf("RenewalDeclined should be no-op: next=%+v effs=%v err=%v", next, effs, err)
	}

	// PeriodEnded before PaidThrough is a no-op.
	if next, effs, err := lifecycle.Apply(scheduled, lifecycle.PeriodEnded{At: periodEnd.Add(-time.Second)}); err != nil || next != scheduled || len(effs) != 0 {
		t.Fatalf("early PeriodEnded should be no-op: next=%+v effs=%v err=%v", next, effs, err)
	}

	// Resume before period end clears cancel_at_period_end and stays active.
	resumed, _, err := lifecycle.Apply(scheduled, lifecycle.Resume{At: now.Add(time.Hour)})
	if err != nil {
		t.Fatalf("resume: %v", err)
	}
	if resumed.Status != lifecycle.Active || resumed.CancelAtPeriodEnd || resumed.CancelKind != "" || !resumed.EndedAt.IsZero() {
		t.Fatalf("unexpected resumed snapshot: %+v", resumed)
	}

	// PeriodEnded at PaidThrough finalizes to Canceled with EndedAt = PaidThrough and emits NoticeEnded.
	finalized, effects, err := lifecycle.Apply(scheduled, lifecycle.PeriodEnded{At: periodEnd})
	if err != nil {
		t.Fatalf("PeriodEnded: %v", err)
	}
	if finalized.Status != lifecycle.Ended || finalized.SubStatus != lifecycle.SubUserCancel || finalized.CancelAtPeriodEnd || !finalized.EndedAt.Equal(periodEnd) || finalized.CancelKind != lifecycle.CancelUser {
		t.Fatalf("unexpected finalized snapshot: %+v", finalized)
	}
	sawCanceled, sawEnded = false, false
	for _, e := range effects {
		if n, ok := e.(lifecycle.Notify); ok {
			if n.Kind == lifecycle.NoticeCanceled {
				sawCanceled = true
			}
			if n.Kind == lifecycle.NoticeEnded {
				sawEnded = true
			}
		}
	}
	if sawCanceled || !sawEnded {
		t.Fatalf("want NoticeEnded without NoticeCanceled on PeriodEnded, got canceled=%v ended=%v", sawCanceled, sawEnded)
	}

	// Immediate revoke of a period-end-canceling subscription ends it now.
	revokeAt := now.Add(2 * time.Hour)
	revoked, _, err := lifecycle.Apply(scheduled, lifecycle.Cancel{Kind: lifecycle.CancelMerchant, Immediate: true, At: revokeAt})
	if err != nil {
		t.Fatalf("immediate revoke: %v", err)
	}
	if revoked.Status != lifecycle.Ended || revoked.SubStatus != lifecycle.SubMerchantCancel || revoked.CancelAtPeriodEnd || !revoked.EndedAt.Equal(revokeAt) || revoked.CancelKind != lifecycle.CancelMerchant {
		t.Fatalf("unexpected revoked snapshot: %+v", revoked)
	}

	// ProviderCanceled preserves CancelUser when finalizing a period-end-canceling provider subscription.
	providerScheduled := scheduled
	providerScheduled.Owner = lifecycle.Provider
	providerEnded, _, err := lifecycle.Apply(providerScheduled, lifecycle.ProviderCanceled{At: periodEnd})
	if err != nil {
		t.Fatalf("ProviderCanceled: %v", err)
	}
	if providerEnded.Status != lifecycle.Ended || providerEnded.SubStatus != lifecycle.SubUserCancel || providerEnded.CancelAtPeriodEnd || providerEnded.CancelKind != lifecycle.CancelUser || !providerEnded.EndedAt.Equal(periodEnd) {
		t.Fatalf("unexpected providerEnded snapshot: %+v", providerEnded)
	}

	// DunningExhausted and TerminalHeld are no-ops on a scheduled period-end
	// cancellation (never overwrite cancel_type, never move to past_due/unverified).
	for _, tc := range []struct {
		name  string
		snap  lifecycle.Snapshot
		event lifecycle.Event
	}{
		{"engine-dunning-exhausted", scheduled, lifecycle.DunningExhausted{At: now.Add(time.Hour)}},
		{"provider-dunning-exhausted", providerScheduled, lifecycle.DunningExhausted{At: now.Add(time.Hour)}},
		{"engine-terminal-held", scheduled, lifecycle.TerminalHeld{}},
		{"provider-terminal-held", providerScheduled, lifecycle.TerminalHeld{}},
	} {
		got, eff, err := lifecycle.Apply(tc.snap, tc.event)
		if err != nil {
			t.Fatalf("%s: unexpected error: %v", tc.name, err)
		}
		if len(eff) != 0 || got != tc.snap {
			t.Fatalf("%s: want no-op (%+v), got (%+v, effects=%v)", tc.name, tc.snap, got, eff)
		}
	}

	// Canceling a past_due subscription transitions directly to Canceled (never
	// promotes a delinquent subscription back to Active with cancel_at_period_end).
	pastDue := lifecycle.Snapshot{Owner: lifecycle.Provider, Status: lifecycle.PastDue, SubStatus: lifecycle.SubRetrying, PaidThrough: periodEnd}
	canceledPastDue, _, err := lifecycle.Apply(pastDue, lifecycle.Cancel{Kind: lifecycle.CancelUser, At: now})
	if err != nil {
		t.Fatalf("cancel past_due: %v", err)
	}
	if canceledPastDue.Status != lifecycle.Ended || canceledPastDue.SubStatus != lifecycle.SubUserCancel || canceledPastDue.CancelAtPeriodEnd || !canceledPastDue.EndedAt.Equal(periodEnd) || canceledPastDue.CancelKind != lifecycle.CancelUser {
		t.Fatalf("unexpected canceled past_due snapshot: %+v", canceledPastDue)
	}
}

func TestDunningStaleIgnoresAwaitingMethod(t *testing.T) {
	periodEnd := time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC)
	awaiting := lifecycle.Snapshot{
		Owner:       lifecycle.Provider,
		Status:      lifecycle.PastDue,
		SubStatus:   lifecycle.SubAwaitingMethod,
		PaidThrough: periodEnd,
	}
	got, eff, err := lifecycle.Apply(awaiting, lifecycle.DunningStale{})
	if err != nil {
		t.Fatalf("DunningStale on awaiting_method: %v", err)
	}
	if got != awaiting || len(eff) != 0 {
		t.Fatalf("DunningStale must be a no-op on awaiting_method: got=%+v eff=%v", got, eff)
	}
}

func TestResumeRevivesMerchantCancelInsidePaidPeriod(t *testing.T) {
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	periodEnd := now.Add(15 * 24 * time.Hour)
	active := lifecycle.Snapshot{Status: lifecycle.Active, Owner: lifecycle.Provider, PaidThrough: periodEnd}

	// Period-end merchant cancel inside the paid period is revived by Resume.
	scheduled, _, err := lifecycle.Apply(active, lifecycle.Cancel{Kind: lifecycle.CancelMerchant, At: now})
	if err != nil {
		t.Fatalf("period-end merchant cancel: %v", err)
	}
	resumed, effs, err := lifecycle.Apply(scheduled, lifecycle.Resume{At: now.Add(time.Hour)})
	if err != nil {
		t.Fatalf("resume period-end merchant cancel: %v", err)
	}
	if resumed.Status != lifecycle.Active || resumed.CancelAtPeriodEnd || resumed.CancelKind != "" || !resumed.EndedAt.IsZero() {
		t.Fatalf("unexpected resumed snapshot: %+v", resumed)
	}
	if len(effs) != 1 {
		t.Fatalf("want 1 effect (ReopenAccess), got %v", effs)
	}
	if _, ok := effs[0].(lifecycle.ReopenAccess); !ok {
		t.Fatalf("want ReopenAccess effect, got %T", effs[0])
	}

	// An ended row with EndedAt == PaidThrough inside the paid period (e.g.
	// provider confirmed a period-end merchant cancel before reactivation) is
	// also revived by Resume.
	endedAtPeriodEnd := lifecycle.Snapshot{
		Status:      lifecycle.Ended,
		SubStatus:   lifecycle.SubMerchantCancel,
		Owner:       lifecycle.Provider,
		CancelKind:  lifecycle.CancelMerchant,
		PaidThrough: periodEnd,
		EndedAt:     periodEnd,
	}
	resumedEnded, _, err := lifecycle.Apply(endedAtPeriodEnd, lifecycle.Resume{At: now.Add(time.Hour)})
	if err != nil {
		t.Fatalf("resume ended merchant cancel inside paid period: %v", err)
	}
	if resumedEnded.Status != lifecycle.Active || resumedEnded.CancelAtPeriodEnd || resumedEnded.CancelKind != "" || !resumedEnded.EndedAt.IsZero() {
		t.Fatalf("unexpected resumed ended snapshot: %+v", resumedEnded)
	}

	// Immediate merchant revocation (EndedAt < PaidThrough) and past-period
	// resumes remain refused.
	revoked, _, err := lifecycle.Apply(active, lifecycle.Cancel{Kind: lifecycle.CancelMerchant, Immediate: true, At: now})
	if err != nil {
		t.Fatalf("immediate merchant revoke: %v", err)
	}
	if _, _, err := lifecycle.Apply(revoked, lifecycle.Resume{At: now.Add(time.Hour)}); !errors.Is(err, lifecycle.ErrIllegal) {
		t.Fatalf("immediate revoke resume: want ErrIllegal, got %v", err)
	}
	if _, _, err := lifecycle.Apply(scheduled, lifecycle.Resume{At: periodEnd}); !errors.Is(err, lifecycle.ErrIllegal) {
		t.Fatalf("resume at period end: want ErrIllegal, got %v", err)
	}
}
