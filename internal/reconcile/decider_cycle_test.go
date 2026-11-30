package reconcile

import (
	"testing"
	"time"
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
