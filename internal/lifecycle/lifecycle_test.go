package lifecycle_test

import (
	"errors"
	"testing"
	"time"

	"github.com/open-rails/openrails/internal/lifecycle"
)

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
		{"one OpenRails ended at the provider", lifecycle.Snapshot{Owner: lifecycle.Provider, CancelKind: lifecycle.CancelUser, ProviderEnded: true}, false},
		{"a chargeback", lifecycle.Snapshot{Owner: lifecycle.Provider, CancelKind: lifecycle.CancelChargeback}, false},
		{"an NMI schedule's member cancel", lifecycle.Snapshot{Owner: lifecycle.NMISchedule, CancelKind: lifecycle.CancelUser}, false},
		{"a lapse", lifecycle.Snapshot{Owner: lifecycle.NMISchedule, CancelKind: lifecycle.CancelExpired}, true},
	} {
		tc.snap.Status, tc.snap.PaidThrough, tc.snap.EndedAt = lifecycle.Canceled, end, end
		next, _, err := lifecycle.Apply(tc.snap, paid)
		if tc.restored && (err != nil || next.Status != lifecycle.Active) {
			t.Errorf("%s: want restored, got %s, %v", tc.name, next.Status, err)
		}
		if !tc.restored && !errors.Is(err, lifecycle.ErrTerminal) {
			t.Errorf("%s: want ErrTerminal, got %s, %v", tc.name, next.Status, err)
		}
	}
}
