package main

import (
	"strings"
	"testing"
)

// plan is a Scope result for tier with every suite on or off.
func plan(tier string, suites bool, critical string) map[string]need {
	on := map[bool]string{true: "true", false: "false"}[suites]
	results := map[string]need{"scope": {Result: "success", Outputs: map[string]string{
		"tier": tier, "core": on, "runtime": on, "browser": on, "chart": on, "security": on, "artifacts": on,
		"critical": critical, "base_sha": "base",
	}}}
	run := map[bool]string{true: "success", false: "skipped"}
	for _, job := range []string{"go", "lint", "chart", "sql", "browser", "security", "artifact-release", "artifact-image"} {
		results[job] = need{Result: run[suites]}
	}
	for _, job := range []string{"source", "critical", "critical-coverage", "critical-cache", "sast"} {
		results[job] = need{Result: "skipped"}
	}
	results["injection-scan"], results["guards"] = need{Result: "success"}, need{Result: "success"}
	return results
}

func TestTheGateRequiresTheSelectedSuites(t *testing.T) {
	pr := gateEvent{name: "pull_request", baseRef: "rc/1.2.0", baseSHA: "base"}
	if err := gate(plan("light", true, ""), pr, &strings.Builder{}); err != nil {
		t.Fatal(err)
	}
	if err := gate(plan("light", false, ""), pr, &strings.Builder{}); err != nil {
		t.Fatal(err)
	}
	failed := plan("light", true, "")
	failed["sql"] = need{Result: "failure"}
	if err := gate(failed, pr, &strings.Builder{}); err == nil || !strings.Contains(err.Error(), "sql: failure") {
		t.Fatalf("a failed suite passed: %v", err)
	}
	ran := plan("light", false, "")
	ran["go"] = need{Result: "success"}
	if gate(ran, pr, &strings.Builder{}) == nil {
		t.Fatal("an unselected suite that ran passed")
	}
	if gate(plan("full", true, ""), pr, &strings.Builder{}) == nil {
		t.Fatal("a pull request into an RC passed as the full tier")
	}
	other := pr
	other.baseSHA = "other"
	if gate(plan("light", true, ""), other, &strings.Builder{}) == nil {
		t.Fatal("a base other than the event's passed")
	}
}

func TestAFullRunRunsEverything(t *testing.T) {
	master := gateEvent{name: "pull_request", baseRef: "master", baseSHA: "base"}
	full := plan("full", true, "all")
	for _, job := range []string{"source", "critical", "critical-coverage", "sast"} {
		full[job] = need{Result: "success"}
	}
	if err := gate(full, master, &strings.Builder{}); err != nil {
		t.Fatal(err)
	}
	unscanned := plan("full", true, "all")
	for _, job := range []string{"source", "critical", "critical-coverage"} {
		unscanned[job] = need{Result: "success"}
	}
	if err := gate(unscanned, master, &strings.Builder{}); err == nil || !strings.Contains(err.Error(), "sast: skipped") {
		t.Fatalf("a full run without gosec passed: %v", err)
	}
	partial := plan("full", true, "all")
	partial["scope"].Outputs["chart"] = "false"
	if gate(partial, master, &strings.Builder{}) == nil {
		t.Fatal("a full run that skipped a suite passed")
	}
	refused := plan("full", true, "all")
	refused["source"] = need{Result: "failure"}
	if err := gate(refused, master, &strings.Builder{}); err == nil || !strings.Contains(err.Error(), "master takes") {
		t.Fatalf("a refused source branch passed: %v", err)
	}
}

func TestAPushReportsItsRedJobsAndCallsNoPublisher(t *testing.T) {
	push := gateEvent{name: "push", pushedFrom: "0123456789abcdef", sha: "fedcba9876543210", refName: "rc/1.2.0"}
	red := plan("push", true, "")
	red["artifact-release"], red["artifact-image"] = need{Result: "skipped"}, need{Result: "skipped"}
	red["scope"].Outputs["artifacts"] = "false"
	red["critical-cache"] = need{Result: "success"}
	var summary strings.Builder
	if err := gate(red, push, &summary); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(summary.String(), "012345678..fedcba987: passed") {
		t.Fatalf("summary: %q", summary.String())
	}
	red["lint"] = need{Result: "failure"}
	summary.Reset()
	if gate(red, push, &summary) == nil || !strings.Contains(summary.String(), "- lint: failure") {
		t.Fatalf("a red push passed or went unreported: %q", summary.String())
	}
	publishing := plan("push", true, "")
	if gate(publishing, push, &strings.Builder{}) == nil {
		t.Fatal("a push that called the publishing workflows passed")
	}
}
