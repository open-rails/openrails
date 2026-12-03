package collection

import (
	"testing"
	"time"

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
	if err != nil || d.Outcome != Retry || d.Case.Declines != 1 || d.Case.NextAttemptAt == nil || !d.Case.NextAttemptAt.Equal(now.Add(12*time.Hour)) {
		t.Fatalf("soft decline: %+v, %v; want a retry 12h on", d, err)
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
