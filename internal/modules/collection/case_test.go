package collection

import (
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/decline"
)

// A soft decline schedules a smart retry unless the networks' advice forbids
// charging the card again; a usage invoice's wait has no end.
func TestDeclineReadsAdviceAndPolicy(t *testing.T) {
	now := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)
	open := Case{Due: now, PeriodStart: now.Add(-720 * time.Hour), PeriodEnd: now}
	soft := decline.ClassifyEvidence(decline.Evidence{Rail: "stripe", Code: "insufficient_funds"})
	d, err := Decline(DefaultPolicy, open, Answer{Decline: soft, At: now})
	if err != nil || d.Outcome != Retry || d.Case.Declines != 1 || d.Case.NextAttemptAt == nil || !d.Case.NextAttemptAt.After(now.Add(24*time.Hour)) || d.Case.RetryReason != "payday_window" || d.Case.ScheduledWindow == "" {
		t.Fatalf("soft decline: %+v, %v; want a smart payday retry >24h on with payday_window metadata", d, err)
	}
	for _, advice := range []decline.Evidence{
		{Rail: "stripe", Code: "insufficient_funds", Advice: "do_not_try_again"},
		{Rail: "stripe", Code: "insufficient_funds", NetworkAdvice: "03"},
		{Rail: "stripe", Code: "insufficient_funds", IssuerCode: "14"},
	} {
		d, err := Decline(DefaultPolicy, open, Answer{Decline: decline.ClassifyEvidence(advice), At: now})
		if err != nil || d.Outcome != AwaitMethod || d.Case.NextAttemptAt != nil || d.Case.Wait != WaitPaymentMethod || d.Case.EndsAt != nil || d.Terminal() {
			t.Fatalf("%+v: %+v, %v; want a wait for a new card", advice, d, err)
		}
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
	if d.Outcome != Retry || d.Case.Declines != 1 || d.Case.NextAttemptAt == nil || d.Case.NextAttemptAt.Before(end.Add(24*time.Hour)) || d.Case.RetryReason != "business_hours_shift" {
		t.Fatalf("10m usage invoice Decline = %+v, want smart business_hours_shift Retry >= +24h", d)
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

func TestAuthorizationRetryAt(t *testing.T) {
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	var sends []time.Time
	for i := range 10 {
		sends = append(sends, at.Add(time.Duration(i)*time.Minute))
	}
	require.True(t, AuthorizationRetryAt(sends[:9], at.Add(time.Hour)).IsZero())
	require.True(t, AuthorizationRetryAt(sends, at.Add(time.Hour)).Equal(at.Add(24*time.Hour)))
	require.True(t, AuthorizationRetryAt(sends, at.Add(24*time.Hour)).IsZero())

	sends = nil
	for i := range 16 {
		sends = append(sends, at.Add(time.Duration(i)*24*time.Hour))
	}
	require.True(t, AuthorizationRetryAt(sends[:15], sends[15]).IsZero(), "Visa exempts the first authorization")
	firstAllowed := sends[1].Add(30 * 24 * time.Hour)
	require.True(t, AuthorizationRetryAt(sends, sends[15]).Equal(firstAllowed))
	require.True(t, AuthorizationRetryAt(sends, firstAllowed).IsZero())
}

func TestAuthorizationLimitExhaustsOnlyOutsideCase(t *testing.T) {
	due := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	next := due.Add(time.Hour)
	c := Case{Due: due, PeriodStart: due, PeriodEnd: due.Add(30 * 24 * time.Hour), Renewal: true, NextAttemptAt: &next, TransientDeclines: 1}
	until := due.Add(24 * time.Hour)
	exhausted, err := c.LimitAuthorizationRetry(DefaultPolicy, until)
	require.NoError(t, err)
	require.False(t, exhausted)
	require.True(t, c.NextAttemptAt.Equal(until))
	exhausted, err = c.LimitAuthorizationRetry(DefaultPolicy, c.PeriodEnd)
	require.NoError(t, err)
	require.True(t, exhausted)
	require.Nil(t, c.NextAttemptAt)
	require.Equal(t, 1, c.TransientDeclines)
	require.Zero(t, c.Declines)
}
