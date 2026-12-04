package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
)

// need is one job's result in the gate's needs context.
type need struct {
	Result  string            `json:"result"`
	Outputs map[string]string `json:"outputs"`
}

// gateEvent is what the gate knows of the run.
type gateEvent struct {
	name, baseRef, baseSHA, pushedFrom, sha, refName string
}

// gate requires every suite the Scope job selected to pass and every other
// to be skipped, and the plan to be the tier the event allows. A push also
// reports its failed jobs in the summary.
func gate(results map[string]need, e gateEvent, summary *strings.Builder) error {
	if e.name == "push" {
		// Red on the RC: whoever pushed the range fixes it first.
		var failed []string
		for _, job := range slices.Sorted(func(yield func(string) bool) {
			for job := range results {
				if !yield(job) {
					return
				}
			}
		}) {
			if r := results[job].Result; r != "success" && r != "skipped" {
				failed = append(failed, job+": "+r)
			}
		}
		pushed := short(e.pushedFrom) + ".." + short(e.sha)
		fmt.Fprintf(summary, "## Push check of %s %s: ", e.refName, pushed)
		if failed == nil {
			summary.WriteString("passed\n")
		} else {
			summary.WriteString("failed\n\n- " + strings.Join(failed, "\n- ") + "\n")
		}
		for _, line := range failed {
			fmt.Printf("::error title=Push check %s is red::%s\n", pushed, line)
		}
	}
	if results["source"].Result == "failure" {
		return errors.New("master takes pull requests only from rc/X.Y.Z and chore/release-vX.Y.Z; see the Source branch job")
	}
	if results["scope"].Result != "success" {
		return errors.New("scope verification failed or did not run")
	}
	plan := results["scope"].Outputs
	tier := map[string]string{"merge_group": "queue", "push": "push", "workflow_dispatch": "full"}[e.name]
	switch {
	case e.name == "pull_request" && strings.HasPrefix(e.baseRef, "rc/"):
		tier = "light"
	case e.name == "pull_request" && e.baseRef == "master":
		tier = "full"
	}
	if tier == "" || plan["tier"] != tier {
		return fmt.Errorf("tier: %s; expected %s for %s %s", plan["tier"], tier, e.name, e.baseRef)
	}
	on := map[string]bool{}
	for _, suite := range []string{"core", "runtime", "browser", "chart", "security", "artifacts"} {
		if v := plan[suite]; v != "true" && v != "false" {
			return errors.New("missing suite selection")
		}
		on[suite] = plan[suite] == "true"
	}
	critical := plan["critical"]
	everything := critical == "all"
	for _, selected := range on {
		everything = everything && selected
	}
	if tier == "full" && !everything {
		return errors.New("a full run skips no suite and runs every critical scenario")
	}
	if (critical != "" && critical != "all") || (critical != "" && tier != "full" && tier != "queue") {
		return fmt.Errorf("unexpected critical selection for the %s tier: %s", tier, critical)
	}
	if tier == "push" && on["artifacts"] {
		return errors.New("a push never calls the publishing workflows")
	}
	expected := map[string]bool{
		"source":         e.name == "pull_request" && e.baseRef == "master",
		"injection-scan": true, "guards": true, "go": on["core"], "lint": on["core"], "chart": on["chart"],
		"sql": on["runtime"], "browser": on["browser"], "security": on["security"], "sast": on["security"] && tier == "full",
		"artifact-release": on["artifacts"], "artifact-image": on["artifacts"],
		"critical": critical == "all", "critical-coverage": critical == "all",
		"critical-cache": tier == "push" && (on["core"] || on["runtime"]),
	}
	for _, job := range slices.Sorted(func(yield func(string) bool) {
		for job := range expected {
			if !yield(job) {
				return
			}
		}
	}) {
		want := map[bool]string{true: "success", false: "skipped"}[expected[job]]
		if got := results[job].Result; got != want {
			return fmt.Errorf("%s: %s; expected %s", job, got, want)
		}
	}
	if e.name == "pull_request" && plan["base_sha"] != e.baseSHA {
		return errors.New("tested base differs from the PR event")
	}
	return nil
}

func runGate() error {
	var results map[string]need
	if err := json.Unmarshal([]byte(os.Getenv("RESULTS")), &results); err != nil {
		return fmt.Errorf("RESULTS: %w", err)
	}
	var summary strings.Builder
	err := gate(results, gateEvent{
		name: os.Getenv("EVENT_NAME"), baseRef: os.Getenv("EVENT_BASE_REF"), baseSHA: os.Getenv("EVENT_BASE_SHA"),
		pushedFrom: os.Getenv("PUSHED_FROM"), sha: os.Getenv("GITHUB_SHA"), refName: os.Getenv("GITHUB_REF_NAME"),
	}, &summary)
	if path := os.Getenv("GITHUB_STEP_SUMMARY"); path != "" && summary.Len() > 0 {
		f, ferr := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
		if ferr != nil {
			return errors.Join(err, ferr)
		}
		_, werr := f.WriteString(summary.String())
		return errors.Join(err, werr, f.Close())
	}
	return err
}

func short(sha string) string { return sha[:min(len(sha), 9)] }
