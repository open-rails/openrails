package collection

import (
	"errors"
	"testing"
	"time"

	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/decline"
)

// A soft decline keeps the policy's schedule unless the networks' advice
// forbids charging the card again; a usage invoice's wait has no end.
func TestDeclineReadsAdviceAndPolicy(t *testing.T) {
	now := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)
	policy := Policy{Tiers: []Tier{{Offsets: []time.Duration{12 * time.Hour}}}}
	open := Case{Due: now, PeriodStart: now.Add(-720 * time.Hour), PeriodEnd: now}
	soft := decline.ClassifyEvidence(decline.Evidence{Rail: "stripe", Code: "insufficient_funds"})
	d, err := Decline(policy, open, Answer{Decline: soft, At: now})
	if err != nil || d.Outcome != Retry || d.Case.Declines != 1 || d.Case.NextAttemptAt == nil || !d.Case.NextAttemptAt.Equal(now.Add(12*time.Hour)) || d.Case.RetryReason != "fixed_schedule" || d.Case.ScheduledWindow == "" {
		t.Fatalf("soft decline: %+v, %v; want a retry 12h on with fixed_schedule metadata", d, err)
	}
	for _, advice := range []decline.Evidence{
		{Rail: "stripe", Code: "insufficient_funds", Advice: "do_not_try_again"},
		{Rail: "stripe", Code: "insufficient_funds", NetworkAdvice: "03"},
		{Rail: "stripe", Code: "insufficient_funds", IssuerCode: "14"},
	} {
		d, err := Decline(policy, open, Answer{Decline: decline.ClassifyEvidence(advice), At: now})
		if err != nil || d.Outcome != AwaitMethod || d.Case.NextAttemptAt != nil || d.Case.Wait != WaitPaymentMethod || d.Case.EndsAt != nil || d.Terminal() {
			t.Fatalf("%+v: %+v, %v; want a wait for a new card", advice, d, err)
		}
	}
}

// Open cases follow the current policy: a lowered one leaves a case
// already past it spent, a raised one schedules more retries, and a changed
// interval spaces the retries after the next.
func TestDeclineFollowsTheCurrentPolicy(t *testing.T) {
	due := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)
	week := Case{Due: due, PeriodStart: due, PeriodEnd: due.Add(7 * 24 * time.Hour), Renewal: true}
	four := Policy{Tiers: []Tier{{MaxCycle: 96 * time.Hour}, {Offsets: []time.Duration{12 * time.Hour, 24 * time.Hour, 36 * time.Hour, 48 * time.Hour}}}}
	three := Policy{Tiers: []Tier{{MaxCycle: 96 * time.Hour}, {Offsets: []time.Duration{12 * time.Hour, 24 * time.Hour, 36 * time.Hour}}}}
	five := Policy{Tiers: []Tier{{MaxCycle: 96 * time.Hour}, {Offsets: []time.Duration{12 * time.Hour, 24 * time.Hour, 30 * time.Hour, 40 * time.Hour, 50 * time.Hour}}}}
	hard := decline.ClassifyEvidence(decline.Evidence{Rail: "nmi", Code: "201"})
	c := week
	for i := range 4 {
		d, err := Decline(four, c, Answer{Decline: hard, At: due.Add(time.Duration(12*i) * time.Hour)})
		if err != nil || d.Outcome != Retry {
			t.Fatalf("decline %d: %+v, %v", i+1, d, err)
		}
		c = d.Case
	}
	if spent, _ := c.Spent(three); !spent {
		t.Fatalf("four charged declines spend three retries: %+v", c)
	}
	if spent, _ := c.Spent(four); spent {
		t.Fatalf("four charged declines leave the fourth retry of four: %+v", c)
	}
	// On retry 3, raised to five retries with new intervals: each decline
	// spaces the next retry by the new policy (ReplanDunningPolicy moves a retry
	// already scheduled).
	c = week
	for i := range 3 {
		d, _ := Decline(four, c, Answer{Decline: hard, At: due.Add(time.Duration(12*i) * time.Hour)})
		c = d.Case
	}
	if !c.NextAttemptAt.Equal(due.Add(36 * time.Hour)) {
		t.Fatalf("retry 3 at %v", c.NextAttemptAt)
	}
	for i, want := range []time.Duration{46 * time.Hour, 56 * time.Hour} {
		d, err := Decline(five, c, Answer{Decline: hard, At: *c.NextAttemptAt})
		if err != nil || d.Outcome != Retry || !d.Case.NextAttemptAt.Equal(due.Add(want)) {
			t.Fatalf("retry %d: %+v, %v; want the next at %v", i+3, d, err, want)
		}
		c = d.Case
	}
	if d, _ := Decline(five, c, Answer{Decline: hard, At: *c.NextAttemptAt}); d.Outcome != Exhausted {
		t.Fatalf("retry 5's decline: %+v; want the case spent", d)
	}
}

// A valid sub-hour usage invoice (such as a 10-minute threshold invoice) floors
// to MinRetryCycleHours instead of truncating to 0 and failing with
// ErrUnknownCycle. Degenerate periods still report 0 / ErrUnknownCycle.
func TestSubHourUsageInvoiceCycleHoursAndDecline(t *testing.T) {
	start := time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC)
	end := start.Add(10 * time.Minute)
	soft := decline.ClassifyEvidence(decline.Evidence{Rail: "stripe", Code: "insufficient_funds"})

	threshold := Case{Due: end, PeriodStart: start, PeriodEnd: end}
	if got := threshold.CycleHours(); got != MinRetryCycleHours {
		t.Fatalf("10m usage invoice CycleHours() = %d, want %d", got, MinRetryCycleHours)
	}
	d, err := Decline(DefaultPolicy, threshold, Answer{Decline: soft, At: end})
	if err != nil {
		t.Fatalf("10m usage invoice Decline: unexpected error %v", err)
	}
	if d.Outcome != Retry || d.Case.Declines != 1 || d.Case.NextAttemptAt == nil || !d.Case.NextAttemptAt.Equal(end.Add(24*time.Hour)) {
		t.Fatalf("10m usage invoice Decline = %+v, want Retry at +24h", d)
	}

	// Absent period (merchant invoice) still defaults to MonthlyCycleHours.
	merchantBill := Case{Due: end}
	if got := merchantBill.CycleHours(); got != MonthlyCycleHours {
		t.Fatalf("absent-period invoice CycleHours() = %d, want %d", got, MonthlyCycleHours)
	}

	// Degenerate periods and sub-hour renewals remain unknown (ErrUnknownCycle).
	for _, tc := range []struct {
		name string
		c    Case
	}{
		{"equal endpoints", Case{Due: start, PeriodStart: start, PeriodEnd: start}},
		{"inverted endpoints", Case{Due: start, PeriodStart: end, PeriodEnd: start}},
		{"missing start", Case{Due: end, PeriodEnd: end}},
		{"missing end", Case{Due: start, PeriodStart: start}},
		{"sub-hour renewal", Case{Due: end, PeriodStart: start, PeriodEnd: end, Renewal: true}},
	} {
		if got := tc.c.CycleHours(); got != 0 {
			t.Errorf("%s: CycleHours() = %d, want 0", tc.name, got)
		}
		if _, err := Decline(DefaultPolicy, tc.c, Answer{Decline: soft, At: end}); !errors.Is(err, ErrUnknownCycle) {
			t.Errorf("%s: Decline error = %v, want ErrUnknownCycle", tc.name, err)
		}
	}
}

func TestWithinNMIDunningCutoffAndOutlookBefore(t *testing.T) {
	nextBill := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)

	if WithinNMIDunningCutoff(nextBill.Add(-5*24*time.Hour), nextBill) {
		t.Fatal("5 days before next bill must be outside cutoff")
	}
	if WithinNMIDunningCutoff(nextBill.Add(-NMIDunningCutoffBeforeNextBill-time.Second), nextBill) {
		t.Fatal("72h+1s before next bill must be outside cutoff")
	}
	if !WithinNMIDunningCutoff(nextBill.Add(-NMIDunningCutoffBeforeNextBill), nextBill) {
		t.Fatal("exact 72h boundary must be inside cutoff")
	}
	if !WithinNMIDunningCutoff(nextBill.Add(-48*time.Hour), nextBill) {
		t.Fatal("2 days before next bill must be inside cutoff")
	}
	if !WithinNMIDunningCutoff(nextBill.Add(time.Hour), nextBill) {
		t.Fatal("past next bill must be inside cutoff")
	}
	if WithinNMIDunningCutoff(nextBill, time.Time{}) {
		t.Fatal("zero next bill must not trigger cutoff")
	}

	cutoff := nextBill.Add(-NMIDunningCutoffBeforeNextBill) // Feb 26 12:00
	// Monthly offsets: +2d, +4d, +6d, +9d (gaps 2d, 2d, 2d, 3d).
	// Starting at Feb 23 12:00 with 1 decline: retries at Feb 23 (+2d->Feb 25, +2d->Feb 27 >= Feb 26).
	left, final, err := DefaultPolicy.OutlookBefore(30*24, 1, time.Date(2026, 2, 23, 12, 0, 0, 0, time.UTC), cutoff)
	if err != nil {
		t.Fatalf("OutlookBefore: %v", err)
	}
	if left != 2 || !final.Equal(time.Date(2026, 2, 25, 12, 0, 0, 0, time.UTC)) {
		t.Fatalf("OutlookBefore = (%d, %v), want (2, 2026-02-25 12:00)", left, final)
	}

	// Next attempt already at/past cutoff leaves 0 retries.
	left, final, err = DefaultPolicy.OutlookBefore(30*24, 1, cutoff, cutoff)
	if err != nil || left != 0 || !final.IsZero() {
		t.Fatalf("OutlookBefore at cutoff = (%d, %v, %v), want (0, zero, nil)", left, final, err)
	}
}

func TestDeriveDunningState(t *testing.T) {
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		name    string
		status  models.SubscriptionStatus
		policy  models.CollectionPolicy
		c       Case
		hasCase bool
		want    models.DunningState
	}{
		{"active", models.StatusActive, models.CollectionPolicyEngine, Case{Wait: WaitPaymentMethod}, true, ""},
		{"ended", models.StatusEnded, models.CollectionPolicyNMISchedule, Case{Wait: WaitAdvice}, true, ""},
		{"past_due engine no case (paid enrollment awaiting method)", models.StatusPastDue, models.CollectionPolicyEngine, Case{}, false, models.DunningStateAwaitingMethod},
		{"past_due nmi no case", models.StatusPastDue, models.CollectionPolicyNMISchedule, Case{}, false, models.DunningStateRetrying},
		{"past_due provider no case", models.StatusPastDue, models.CollectionPolicyProvider, Case{}, false, models.DunningStateRetrying},
		{"wait payment_method", models.StatusPastDue, models.CollectionPolicyNMISchedule, Case{Wait: WaitPaymentMethod}, true, models.DunningStateAwaitingMethod},
		{"wait advice", models.StatusPastDue, models.CollectionPolicyEngine, Case{Wait: WaitAdvice}, true, models.DunningStateIssuerDeferred},
		{"wait held", models.StatusPastDue, models.CollectionPolicyEngine, Case{Wait: WaitHeld}, true, models.DunningStateRetrying},
		{"wait provider", models.StatusPastDue, models.CollectionPolicyNMISchedule, Case{Wait: WaitProvider}, true, models.DunningStateRetrying},
		{"resumed unattempted", models.StatusPastDue, models.CollectionPolicyNMISchedule, Case{ResumedAt: &now}, true, models.DunningStateResumedBacklog},
		{"resumed with decline", models.StatusPastDue, models.CollectionPolicyNMISchedule, Case{ResumedAt: &now, Declines: 1}, true, models.DunningStateRetrying},
		{"resumed with transient decline", models.StatusPastDue, models.CollectionPolicyNMISchedule, Case{ResumedAt: &now, TransientDeclines: 1}, true, models.DunningStateRetrying},
		{"resumed waiting payment_method", models.StatusPastDue, models.CollectionPolicyNMISchedule, Case{ResumedAt: &now, Wait: WaitPaymentMethod}, true, models.DunningStateAwaitingMethod},
		{"active retry schedule", models.StatusPastDue, models.CollectionPolicyEngine, Case{Declines: 1, NextAttemptAt: &now}, true, models.DunningStateRetrying},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := DeriveDunningState(tc.status, tc.policy, tc.c, tc.hasCase); got != tc.want {
				t.Fatalf("DeriveDunningState() = %q, want %q", got, tc.want)
			}
		})
	}
}
