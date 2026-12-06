package signals

import (
	"testing"
	"time"

	"github.com/open-rails/openrails/internal/incidents"
)

func TestRulesRaiseRegisteredTypes(t *testing.T) {
	for _, r := range Rules() {
		if _, ok := incidents.Lookup(r.Type); !ok {
			t.Errorf("rule %s raises unregistered type %s", r.Name, r.Type)
		}
	}
	for _, s := range Signals() {
		if s.Name == "" || s.Subject == "" || (s.Audience != Merchant && s.Audience != Deployment) {
			t.Errorf("signal %+v needs a name, a subject and an audience", s)
		}
	}
}

func TestConditionsHoldToTheirClearLevel(t *testing.T) {
	threshold := Rule{Condition: Threshold, Raise: 10, Clear: 3}
	settling := Rule{Condition: Threshold, Raise: 10, Clear: 3, Settle: 24 * time.Hour}
	ratio := Rule{Condition: Ratio, Raise: 25, Clear: 20, MinVolume: 50}
	rise := Rule{Condition: Rise, Raise: 10, Clear: 5, MinVolume: 50}
	absence := Rule{Condition: Absence, Window: 24 * time.Hour, Baseline: 7 * 24 * time.Hour, Raise: 3, Clear: 1}
	for _, c := range []struct {
		name   string
		rule   Rule
		v      Reading
		raised bool
		holds  bool
	}{
		{"under the raise level", threshold, Reading{Recent: Value{N: 9}}, false, false},
		{"at the raise level", threshold, Reading{Recent: Value{N: 10}}, false, true},
		{"raised, at the clear level", threshold, Reading{Recent: Value{N: 3}}, true, true},
		{"raised, under the clear level", threshold, Reading{Recent: Value{N: 2}}, true, false},
		{"raised, an hour of the day at the clear level", settling, Reading{Peak: 3}, true, true},
		{"raised, every hour of the day under it", settling, Reading{Peak: 2}, true, false},
		{"not raised, a past peak raises nothing", settling, Reading{Recent: Value{N: 9}, Peak: 10}, false, false},

		{"a share over its level", ratio, Reading{Recent: Value{N: 26, Of: 100}}, false, true},
		{"a share at its level", ratio, Reading{Recent: Value{N: 25, Of: 100}}, false, false},
		{"a share under its volume", ratio, Reading{Recent: Value{N: 40, Of: 49}}, false, false},
		{"raised, over the clear level", ratio, Reading{Recent: Value{N: 21, Of: 100}}, true, true},
		{"raised, at the clear level", ratio, Reading{Recent: Value{N: 20, Of: 100}}, true, false},

		{"risen ten points", rise, Reading{Recent: Value{N: 20, Of: 100}, Baseline: Value{N: 10, Of: 100}}, false, true},
		{"risen nine points", rise, Reading{Recent: Value{N: 19, Of: 100}, Baseline: Value{N: 10, Of: 100}}, false, false},
		{"a baseline under its volume", rise, Reading{Recent: Value{N: 90, Of: 100}, Baseline: Value{N: 0, Of: 49}}, false, false},
		{"raised, five points up", rise, Reading{Recent: Value{N: 15, Of: 100}, Baseline: Value{N: 10, Of: 100}}, true, true},
		{"raised, four points up", rise, Reading{Recent: Value{N: 14, Of: 100}, Baseline: Value{N: 10, Of: 100}}, true, false},

		{"silent after a busy week", absence, Reading{Baseline: Value{N: 21}}, false, true},
		{"silent after a quiet week", absence, Reading{Baseline: Value{N: 20}}, false, false},
		{"not silent", absence, Reading{Recent: Value{N: 1}, Baseline: Value{N: 100}}, false, false},
		{"raised, still silent", absence, Reading{Baseline: Value{N: 1}}, true, true},
		{"raised, silent with no baseline left", absence, Reading{}, true, false},
		{"raised, arriving again", absence, Reading{Recent: Value{N: 1}, Baseline: Value{N: 1}}, true, false},
	} {
		if got := c.rule.Holds(c.v, c.raised); got != c.holds {
			t.Errorf("%s: holds %v, want %v", c.name, got, c.holds)
		}
	}
}

func TestRuleValidity(t *testing.T) {
	action := func(string, Reading) string { return "" }
	for _, r := range []Rule{
		{Name: "a", Window: time.Hour, Condition: Threshold, Raise: 3, Clear: 4, Action: action},
		{Name: "a", Window: time.Hour, Condition: Ratio, Raise: 3, Clear: 1, Action: action},
		{Name: "a", Window: time.Hour, Condition: Rise, Raise: 3, Clear: 1, MinVolume: 5, Action: action},
		{Name: "a", Window: time.Hour, Condition: Absence, Raise: 3, Clear: 1, Action: action},
		{Name: "a:b", Window: time.Hour, Condition: Threshold, Raise: 3, Clear: 1, Action: action},
		{Name: "a", Signal: NewCardDeclines, Window: time.Hour, Condition: Threshold, Raise: 3, Clear: 1, Settle: time.Hour, Action: action},
	} {
		if r.valid() == nil {
			t.Errorf("%+v is valid", r)
		}
	}
	for _, r := range rules {
		if err := r.valid(); err != nil {
			t.Errorf("rule %s: %v", r.Name, err)
		}
	}
}

func TestCodesNameTheFix(t *testing.T) {
	got := codes(Value{Codes: map[string]int64{"411": 1, "410": 2, "999": 1}})
	if want := "410 invalid merchant configuration ×2, 411 inactive merchant account ×1, 999 ×1"; got != want {
		t.Errorf("codes = %q, want %q", got, want)
	}
}

func TestPSPOfSubject(t *testing.T) {
	for subject, psp := range map[string]bool{
		"psp_0192e0c5-0b6e-7b4a-9f7b-3d2f1c0a9b8e":        true,
		"psp_0192e0c5-0b6e-7b4a-9f7b-3d2f1c0a9b8e:engine": true,
		"custodian:0192e0c5-0b6e-7b4a-9f7b-3d2f1c0a9b8e":  false,
		"engine": false,
	} {
		if got := pspOf(subject) != nil; got != psp {
			t.Errorf("%s names a PSP: %v, want %v", subject, got, psp)
		}
	}
}

func TestPortalClientFailuresRule(t *testing.T) {
	sig, ok := Lookup(SignalPortalClientFailure)
	if !ok {
		t.Fatalf("signal %s not registered", SignalPortalClientFailure)
	}
	if !sig.Counted() || sig.Audience != Merchant || sig.Subject != SubjectPortalFailure {
		t.Fatalf("unexpected signal metadata: %+v", sig)
	}
	var rule Rule
	var found bool
	for _, r := range Rules() {
		if r.Name == "portal_client_failures" {
			rule, found = r, true
			break
		}
	}
	if !found {
		t.Fatal("portal_client_failures rule not registered")
	}
	if rule.Type != incidents.PortalDegraded || rule.Window != time.Hour || rule.Raise != 5 || rule.Clear != 2 {
		t.Fatalf("unexpected rule config: %+v", rule)
	}
	if rule.Holds(Reading{Recent: Value{N: 4}}, false) {
		t.Error("4 failures should not raise portal.degraded")
	}
	if !rule.Holds(Reading{Recent: Value{N: 5}}, false) {
		t.Error("5 failures should raise portal.degraded")
	}
	if !rule.Holds(Reading{Recent: Value{N: 2}}, true) {
		t.Error("2 failures should hold raised portal.degraded")
	}
	if rule.Holds(Reading{Recent: Value{N: 1}}, true) {
		t.Error("1 failure should clear raised portal.degraded")
	}
}

func TestSystemErrorClassification(t *testing.T) {
	for _, tc := range []struct {
		name, rail, code, outcome, cause string
		want                             bool
	}{
		{"nmi processor error 400", "nmi", "400", "error", "processing", true},
		{"nmi merchant config 410", "nmi", "410", "refused", "merchant", true},
		{"nmi issuer malfunction behind generic 200", "nmi", "200", "error", "processing", false},
		{"empty response code timeout error", "nmi", "", "error", "processing", true},
		{"empty response code vault refusal", "stripe", "", "refused", "merchant", true},
		{"empty response code error outcome without cause", "nmi", "", "error", "", true},
		{"unmapped response code with error outcome", "nmi", "new_gateway_err", "error", "processing", true},
		{"approved attempt with empty code", "stripe", "", "approved", "", false},
		{"issuer decline with empty code", "stripe", "", "declined", "issuer", false},
	} {
		if got := systemError(tc.rail, tc.code, tc.outcome, tc.cause); got != tc.want {
			t.Errorf("%s: systemError(%q, %q, %q, %q) = %v, want %v", tc.name, tc.rail, tc.code, tc.outcome, tc.cause, got, tc.want)
		}
	}
}
