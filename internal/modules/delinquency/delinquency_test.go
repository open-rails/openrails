package delinquency

import (
	"testing"
	"time"

	"github.com/google/uuid"
)

// The default floor is one unit of the debt's currency, whatever its scale.
func TestDefaultAmountFloorIsOneUnit(t *testing.T) {
	for code, want := range map[string]int64{"USD": 1_000_000, "JPY": 10_000, "SOL": 1_000_000_000} {
		if got := DefaultAmountFloor(code); got != want {
			t.Errorf("DefaultAmountFloor(%s) = %d, want %d", code, got, want)
		}
	}
}

// Compute's state and onset: grace from the oldest due date, delinquent from
// its grace end or the due date that reached the floor, whichever is later.
func TestComputeOnsets(t *testing.T) {
	day := 24 * time.Hour
	t0 := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	a, b := uuid.MustParse("00000000-0000-7000-8000-00000000000a"), uuid.MustParse("00000000-0000-7000-8000-00000000000b")
	open := []Invoice{{ID: b, DueAt: t0.Add(3 * day), Due: 30}, {ID: a, DueAt: t0, Due: 10}}
	for _, tc := range []struct {
		name   string
		policy Policy
		at     time.Time
		state  State
		since  time.Time
		cause  uuid.UUID
	}{
		{"not yet due", Policy{GraceDays: 0, AmountFloor: 0}, t0, StateCurrent, time.Time{}, uuid.Nil},
		{"due, in grace", Policy{GraceDays: 2, AmountFloor: 0}, t0.Add(day), StateGrace, t0, a},
		{"at the grace end, still grace", Policy{GraceDays: 2, AmountFloor: 0}, t0.Add(2 * day), StateGrace, t0, a},
		{"past the grace end", Policy{GraceDays: 2, AmountFloor: 0}, t0.Add(2*day + time.Second), StateDelinquent, t0.Add(2 * day), a},
		{"below the floor past grace", Policy{GraceDays: 0, AmountFloor: 20}, t0.Add(2 * day), StateGrace, t0, a},
		{"the second due date reaches the floor", Policy{GraceDays: 0, AmountFloor: 20}, t0.Add(4 * day), StateDelinquent, t0.Add(3 * day), b},
		{"grace ends after the floor is reached", Policy{GraceDays: 5, AmountFloor: 20}, t0.Add(6 * day), StateDelinquent, t0.Add(5 * day), a},
	} {
		st := Compute(tc.policy, open, tc.at)
		if st.State != tc.state || !st.Since.Equal(tc.since) || st.Cause != tc.cause {
			t.Errorf("%s: got %s since %s by %s, want %s since %s by %s", tc.name, st.State, st.Since, st.Cause, tc.state, tc.since, tc.cause)
		}
	}
}
