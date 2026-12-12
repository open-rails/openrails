package invariants

import (
	"strings"
	"testing"

	"github.com/open-rails/openrails/internal/incidents"
)

func TestAllChecksMetadata(t *testing.T) {
	checks := AllChecks()
	if len(checks) != 8 {
		t.Fatalf("AllChecks() returned %d checks, want 8", len(checks))
	}

	seen := make(map[string]bool, len(checks))
	wantTripHold := map[string]bool{
		CheckSubscriptionPerpetualAccess:        true,
		CheckEndedSubLiveAccess:                 true,
		CheckPaidTargetOpenManualRebill:         true,
		CheckDeclinedActiveSubscription:         false,
		CheckEndedMissingEndedAt:                false,
		CheckFutureEndedSplitBrain:              false,
		CheckHistoricalInvoiceCompletedAfterPay: false,
		CheckProviderHistoryZeroPayments:        false,
	}
	wantSeverity := map[string]incidents.Severity{
		CheckSubscriptionPerpetualAccess:        incidents.Critical,
		CheckEndedSubLiveAccess:                 incidents.Critical,
		CheckPaidTargetOpenManualRebill:         incidents.Critical,
		CheckDeclinedActiveSubscription:         incidents.High,
		CheckEndedMissingEndedAt:                incidents.High,
		CheckFutureEndedSplitBrain:              incidents.High,
		CheckHistoricalInvoiceCompletedAfterPay: incidents.Medium,
		CheckProviderHistoryZeroPayments:        incidents.Medium,
	}

	for _, c := range checks {
		if seen[c.Name] {
			t.Errorf("duplicate check name %q", c.Name)
		}
		seen[c.Name] = true
		if c.Description == "" {
			t.Errorf("check %q missing description", c.Name)
		}
		if !c.Severity.Valid() {
			t.Errorf("check %q has invalid severity %q", c.Name, c.Severity)
		}
		if want, ok := wantSeverity[c.Name]; !ok || c.Severity != want {
			t.Errorf("check %q severity = %q, want %q", c.Name, c.Severity, want)
		}
		if want, ok := wantTripHold[c.Name]; !ok || c.TripHold != want {
			t.Errorf("check %q trip_hold = %v, want %v", c.Name, c.TripHold, want)
		}
		if strings.TrimSpace(c.SQL) == "" {
			t.Errorf("check %q has empty SQL", c.Name)
		}
		if !strings.Contains(c.SQL, "$1::uuid") {
			t.Errorf("check %q SQL missing $1::uuid merchant predicate", c.Name)
		}
		if c.NeedsNow {
			if !strings.Contains(c.SQL, "$2::timestamptz") || !strings.Contains(c.SQL, "$3::int") {
				t.Errorf("check %q (NeedsNow=true) must use $2::timestamptz and $3::int", c.Name)
			}
		} else {
			if !strings.Contains(c.SQL, "$2::int") || strings.Contains(c.SQL, "$3") {
				t.Errorf("check %q (NeedsNow=false) must use $2::int and not $3", c.Name)
			}
		}
		if strings.Contains(strings.ToLower(c.SQL), "now()") {
			t.Errorf("check %q SQL must take explicit $2::timestamptz rather than SQL now()", c.Name)
		}
	}

	for name := range wantTripHold {
		if !seen[name] {
			t.Errorf("missing expected check %q", name)
		}
	}
}

func TestShouldFail(t *testing.T) {
	tests := []struct {
		name    string
		results []Result
		strict  bool
		want    bool
	}{
		{
			name:    "all clean",
			results: []Result{{Name: "a", Severity: incidents.Critical, ViolationCount: 0}},
			strict:  false,
			want:    false,
		},
		{
			name:    "medium violation non-strict passes",
			results: []Result{{Name: "a", Severity: incidents.Medium, ViolationCount: 2}},
			strict:  false,
			want:    false,
		},
		{
			name:    "medium violation strict fails",
			results: []Result{{Name: "a", Severity: incidents.Medium, ViolationCount: 2}},
			strict:  true,
			want:    true,
		},
		{
			name:    "high violation non-strict fails",
			results: []Result{{Name: "a", Severity: incidents.High, ViolationCount: 1}},
			strict:  false,
			want:    true,
		},
		{
			name:    "critical violation non-strict fails",
			results: []Result{{Name: "a", Severity: incidents.Critical, ViolationCount: 1}},
			strict:  false,
			want:    true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := ShouldFail(tc.results, tc.strict); got != tc.want {
				t.Fatalf("ShouldFail(..., strict=%v) = %v, want %v", tc.strict, got, tc.want)
			}
		})
	}
}

func TestInvariantViolationIncidentRegisteredAsHold(t *testing.T) {
	typ, ok := incidents.Lookup(incidents.InvariantViolation)
	if !ok {
		t.Fatalf("incident type %q is not registered", incidents.InvariantViolation)
	}
	if typ.Severity != incidents.Critical {
		t.Errorf("severity = %q, want %q", typ.Severity, incidents.Critical)
	}
	if typ.Hold != incidents.HoldsWrites {
		t.Errorf("hold = %q, want %q", typ.Hold, incidents.HoldsWrites)
	}
	if activeItemKey == "" {
		t.Fatal("activeItemKey must be non-empty")
	}
	for _, c := range AllChecks() {
		if c.Name == activeItemKey {
			t.Errorf("check name %q collides with activeItemKey", c.Name)
		}
	}
}
