package signals

import (
	"testing"
	"time"

	"github.com/open-rails/openrails/internal/incidents"
)

func TestDeploymentIncidentTypesRegistered(t *testing.T) {
	for _, name := range []string{incidents.DeploymentPortalDegraded, incidents.DeploymentPaymentsFailing} {
		typ, ok := incidents.Lookup(name)
		if !ok {
			t.Fatalf("incident type %s is not registered", name)
		}
		if typ.Severity != incidents.Critical {
			t.Errorf("%s severity = %q, want %q", name, typ.Severity, incidents.Critical)
		}
		if typ.Audience != incidents.AudienceOps {
			t.Errorf("%s audience = %q, want %q", name, typ.Audience, incidents.AudienceOps)
		}
		if !typ.Deployment {
			t.Errorf("%s Deployment = false, want true", name)
		}
		if typ.Resolver != incidents.ByCondition {
			t.Errorf("%s resolver = %q, want %q", name, typ.Resolver, incidents.ByCondition)
		}
	}
}

func TestFastRulesSubset(t *testing.T) {
	got := map[string]bool{}
	for _, r := range FastRules() {
		got[r.Name] = true
	}
	for _, want := range []string{"system_errors", "portal_client_failures"} {
		if !got[want] {
			t.Errorf("FastRules missing %q", want)
		}
	}
	if len(got) != 2 {
		t.Errorf("FastRules has %d rules, want 2: %v", len(got), got)
	}
}

func TestDeploymentPortalThresholds(t *testing.T) {
	cases := []struct {
		name      string
		reading   deploymentPortalReading
		wantRaise bool
		wantClear bool
	}{
		{
			name:      "multi-merchant triggers even when each merchant below per-merchant threshold",
			reading:   deploymentPortalReading{Driver: "collect_js", Reason: "elements_mount_timeout", TotalFailures: 5, DistinctMerchants: 2},
			wantRaise: true,
			wantClear: false,
		},
		{
			name:      "multi-merchant below 5 total does not raise",
			reading:   deploymentPortalReading{Driver: "collect_js", Reason: "elements_mount_timeout", TotalFailures: 4, DistinctMerchants: 2},
			wantRaise: false,
			wantClear: false,
		},
		{
			name:      "single merchant below fallback threshold (14) does not raise",
			reading:   deploymentPortalReading{Driver: "stripe_elements", Reason: "elements_script_failed", TotalFailures: 14, DistinctMerchants: 1},
			wantRaise: false,
			wantClear: false,
		},
		{
			name:      "single merchant fallback threshold (15) raises",
			reading:   deploymentPortalReading{Driver: "stripe_elements", Reason: "elements_script_failed", TotalFailures: 15, DistinctMerchants: 1},
			wantRaise: true,
			wantClear: false,
		},
		{
			name:      "2 failures holds open incident",
			reading:   deploymentPortalReading{Driver: "iframe", Reason: "iframe_load_timeout", TotalFailures: 2, DistinctMerchants: 1},
			wantRaise: false,
			wantClear: false,
		},
		{
			name:      "1 failure clears open incident",
			reading:   deploymentPortalReading{Driver: "iframe", Reason: "iframe_load_timeout", TotalFailures: 1, DistinctMerchants: 1},
			wantRaise: false,
			wantClear: true,
		},
		{
			name:      "0 failures clears open incident",
			reading:   deploymentPortalReading{},
			wantRaise: false,
			wantClear: true,
		},
	}
	for _, tc := range cases {
		if got := tc.reading.shouldRaise(); got != tc.wantRaise {
			t.Errorf("%s: shouldRaise() = %v, want %v", tc.name, got, tc.wantRaise)
		}
		if got := tc.reading.shouldClear(); got != tc.wantClear {
			t.Errorf("%s: shouldClear() = %v, want %v", tc.name, got, tc.wantClear)
		}
	}
}

func TestDeploymentPaymentsThresholds(t *testing.T) {
	cases := []struct {
		name      string
		reading   deploymentRailReading
		wantRaise bool
		wantClear bool
	}{
		{
			name:      "multi-merchant triggers at >=20 total and >5% error rate even when each merchant <20",
			reading:   deploymentRailReading{Rail: "nmi", Total: 20, ErrorCount: 2, DistinctMerchants: 2},
			wantRaise: true,
			wantClear: false,
		},
		{
			name:      "below MinVolume 20 does not raise",
			reading:   deploymentRailReading{Rail: "nmi", Total: 19, ErrorCount: 10, DistinctMerchants: 3},
			wantRaise: false,
			wantClear: false,
		},
		{
			name:      "exact 5% boundary (1/20) does not raise",
			reading:   deploymentRailReading{Rail: "nmi", Total: 20, ErrorCount: 1, DistinctMerchants: 2},
			wantRaise: false,
			wantClear: true,
		},
		{
			name:      "single merchant at 15% boundary (3/20) does not raise",
			reading:   deploymentRailReading{Rail: "stripe", Total: 20, ErrorCount: 3, DistinctMerchants: 1},
			wantRaise: false,
			wantClear: false,
		},
		{
			name:      "single merchant fallback >15% (4/20) raises",
			reading:   deploymentRailReading{Rail: "stripe", Total: 20, ErrorCount: 4, DistinctMerchants: 1},
			wantRaise: true,
			wantClear: false,
		},
		{
			name:      "holds open incident at exact 2% with >=2 errors",
			reading:   deploymentRailReading{Rail: "nmi", Total: 100, ErrorCount: 2, DistinctMerchants: 2},
			wantRaise: false,
			wantClear: false,
		},
		{
			name:      "clears open incident when error_rate < 2%",
			reading:   deploymentRailReading{Rail: "nmi", Total: 200, ErrorCount: 3, DistinctMerchants: 2},
			wantRaise: false,
			wantClear: true,
		},
		{
			name:      "clears open incident when error_count < 2 even if rate >= 2%",
			reading:   deploymentRailReading{Rail: "nmi", Total: 25, ErrorCount: 1, DistinctMerchants: 1},
			wantRaise: false,
			wantClear: true,
		},
		{
			name:      "clears open incident when zero traffic",
			reading:   deploymentRailReading{},
			wantRaise: false,
			wantClear: true,
		},
	}
	for _, tc := range cases {
		if got := tc.reading.shouldRaise(); got != tc.wantRaise {
			t.Errorf("%s: shouldRaise() = %v, want %v", tc.name, got, tc.wantRaise)
		}
		if got := tc.reading.shouldClear(); got != tc.wantClear {
			t.Errorf("%s: shouldClear() = %v, want %v", tc.name, got, tc.wantClear)
		}
	}
}

func TestParseDeploymentHealthWindow(t *testing.T) {
	for _, tc := range []struct {
		in       string
		wantLbl  string
		wantDur  time.Duration
		wantFail bool
	}{
		{"", "24h", 24 * time.Hour, false},
		{"24h", "24h", 24 * time.Hour, false},
		{"1h", "1h", time.Hour, false},
		{"7d", "7d", 7 * 24 * time.Hour, false},
		{"30d", "", 0, true},
		{"invalid", "", 0, true},
	} {
		lbl, dur, err := ParseDeploymentHealthWindow(tc.in)
		if tc.wantFail {
			if err == nil {
				t.Errorf("ParseDeploymentHealthWindow(%q) succeeded, want error", tc.in)
			}
			continue
		}
		if err != nil || lbl != tc.wantLbl || dur != tc.wantDur {
			t.Errorf("ParseDeploymentHealthWindow(%q) = (%q, %s, %v), want (%q, %s, nil)", tc.in, lbl, dur, err, tc.wantLbl, tc.wantDur)
		}
	}
}
