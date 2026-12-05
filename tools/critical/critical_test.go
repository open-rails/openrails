package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
)

const shards = 28 // ci.yaml's CRITICAL_SHARDS

func repo(t *testing.T) *suite {
	t.Helper()
	t.Chdir("../..")
	s, err := load()
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// The shards' -run sets and the last shard's -skip complement cover the
// package's top-level tests exactly once.
func TestShardsCoverThePackageOnce(t *testing.T) {
	s := repo(t)
	for _, count := range []int{1, shards} {
		covered := map[string]int{}
		for k := 1; k <= count; k++ {
			sel := selection{shard: fmt.Sprintf("%d/%d", k, count)}
			if err := s.plan(&sel); err != nil {
				t.Fatal(err)
			}
			// The last shard skips the others' tests; the only one runs all.
			runs := func(string) bool { return true }
			args := sel.testArgs(nil)
			want := map[bool]string{true: "-skip", false: "-run"}[k == count]
			switch {
			case len(args) == 2 && args[0] == want:
				re := regexp.MustCompile(args[1])
				runs = func(test string) bool { return re.MatchString(test) != (k == count) }
			case len(args) != 0 || count != 1:
				t.Fatalf("shard %d/%d selects with %v; want %s", k, count, args, want)
			}
			for test := range s.tests {
				if runs(test) {
					covered[test]++
				}
			}
		}
		for test := range s.tests {
			if covered[test] != 1 {
				t.Errorf("%d shards run %s %d times", count, test, covered[test])
			}
		}
	}
}

// An unmeasured test weighs its scenarios at the measured seconds per
// scenario: twenty unmeasured scenarios outweigh a measured ten.
func TestAnUnmeasuredTestWeighsItsScenarios(t *testing.T) {
	tests := map[string]int{"TestTen": 10, "TestOne": 1, "TestNewTwenty": 20, "TestNewOne": 1}
	seconds := map[string]float64{"TestTen": 100, "TestOne": 10, "TestGone": 500}
	shards := balance(2, tests, seconds)
	alone := map[string]bool{"TestNewTwenty": true}
	if !reflect.DeepEqual(shards[0], alone) && !reflect.DeepEqual(shards[1], alone) {
		t.Fatalf("TestNewTwenty (200s by its scenarios) shares a shard: %v", shards)
	}
}

// shards prints each shard's seconds, heaviest first, with its longest test.
func TestShardsPrintsThePlan(t *testing.T) {
	tests := map[string]int{"TestA": 1, "TestB": 1, "TestC": 1}
	seconds := map[string]float64{"TestA": 30, "TestB": 20, "TestC": 15}
	want := []string{"2/2\t35s\ttests 2\tlongest TestB 20s", "1/2\t30s\ttests 1\tlongest TestA 30s"}
	if got := plan(2, tests, seconds); !reflect.DeepEqual(got, want) {
		t.Fatalf("plan: %q; want %q", got, want)
	}
}

// Each shard's report proves its own cases; only all of them together prove
// the suite, and a test that ran twice or a scenario the source does not
// declare fails it.
func TestOnlyEveryShardTogetherProvesTheSuite(t *testing.T) {
	s := repo(t)
	dir := t.TempDir()
	var reports []string
	for k := 1; k <= shards; k++ {
		sel := selection{shard: fmt.Sprintf("%d/%d", k, shards)}
		if err := s.plan(&sel); err != nil {
			t.Fatal(err)
		}
		path := report(t, filepath.Join(dir, fmt.Sprintf("critical-results-%d", k)), sel.required)
		if err := s.check(sel, []string{path}); err != nil {
			t.Fatalf("shard %d: %v", k, err)
		}
		reports = append(reports, path)
	}
	all := s.all()
	if err := s.check(all, reports); err != nil {
		t.Fatal(err)
	}
	if s.check(all, reports[1:]) == nil {
		t.Fatal("a missing shard passed")
	}
	var any executable
	for x := range all.required {
		any = x
		break
	}
	again := report(t, filepath.Join(dir, "again"), map[executable]bool{any: true})
	if s.check(all, append(reports, again)) == nil {
		t.Fatal("a test that ran twice passed")
	}
	stray := report(t, filepath.Join(dir, "stray"), map[executable]bool{{name: "TestStray/OR-J99-S01"}: true})
	if err := s.check(all, append(reports, stray)); err == nil || !strings.Contains(err.Error(), "unregistered scenario ran") {
		t.Fatalf("a scenario the source does not declare: %v", err)
	}
}

// report writes a passing go test -json report of executables and their
// Tests; an open one runs as one computed name.
func report(t *testing.T, dir string, exes map[executable]bool) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	tests := map[string]bool{}
	for x := range exes {
		name := x.name
		if x.open {
			name += "computed"
		}
		tests[name], tests[top(name)] = true, true
	}
	var b strings.Builder
	for _, name := range sortedKeys(tests) {
		for _, action := range []string{"run", "pass"} {
			line, _ := json.Marshal(event{Action: action, Package: pkg, Test: name, Elapsed: 1})
			b.Write(append(line, '\n'))
		}
	}
	line, _ := json.Marshal(event{Action: "pass", Package: pkg, Elapsed: 1})
	b.Write(append(line, '\n'))
	path := filepath.Join(dir, "events.jsonl")
	if err := os.WriteFile(path, []byte(b.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

const fixture = `//go:build integration

package critical_test

import (
	"fmt"
	"testing"
)

func TestAlpha(t *testing.T) {
	shared(t)
	t.Run("OR-J01-S01/literal", func(t *testing.T) {
		t.Run("child", func(t *testing.T) {
			t.Run("grandchild", func(t *testing.T) {})
		})
		for _, v := range []string{"x", "y"} {
			t.Run(v, func(t *testing.T) { t.Run("under-a-computed-name", func(t *testing.T) {}) })
			t.Run("repeated", func(t *testing.T) {})
		}
	})
	for _, profile := range []string{"a", "b"} {
		t.Run("OR-J01-S02/"+profile, func(t *testing.T) {})
	}
	t.Run(fmt.Sprintf("OR-J02-S01/%d-days", 3), func(t *testing.T) {})
	t.Run("OR-J02-S02/by name", byName)
	t.Run("no-scenario", func(t *testing.T) {})
}

func shared(t *testing.T) {
	t.Run("OR-J03-S10", func(t *testing.T) {})
}

func byName(t *testing.T) {
	t.Run("inside", func(t *testing.T) {})
}

func TestBeta(t *testing.T) { t.Helper() }

func TestMain(m *testing.M) { m.Run() }
`

// The source is the registry: each scenario's executables follow its Test's
// t.Run nesting, through package functions, and a computed name is a prefix.
func TestTheSourceIsTheRegistry(t *testing.T) {
	s, err := scan(source{
		"alpha_test.go": []byte(fixture),
		"untagged_test.go": []byte(`//go:build !integration

package critical_test

import "testing"

func TestUntagged(t *testing.T) { t.Run("OR-J09-S09/never-built", func(t *testing.T) {}) }
`),
	})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string][]executable{
		"OR-J01-S01": {{name: "TestAlpha/OR-J01-S01/literal"}, {name: "TestAlpha/OR-J01-S01/literal/child"}, {name: "TestAlpha/OR-J01-S01/literal/child/grandchild"}},
		"OR-J01-S02": {{name: "TestAlpha/OR-J01-S02/", open: true}},
		"OR-J02-S01": {{name: "TestAlpha/OR-J02-S01/", open: true}},
		"OR-J02-S02": {{name: "TestAlpha/OR-J02-S02/by_name"}, {name: "TestAlpha/OR-J02-S02/by_name/inside"}},
		"OR-J03-S10": {{name: "TestAlpha/OR-J03-S10"}},
	}
	if !reflect.DeepEqual(s.scenarios, want) {
		t.Errorf("scenarios:\n got %v\nwant %v", s.scenarios, want)
	}
	if tests := map[string]int{"TestAlpha": 5, "TestBeta": 0}; !reflect.DeepEqual(s.tests, tests) {
		t.Errorf("tests: got %v, want %v", s.tests, tests)
	}
}

// What the scan cannot place it refuses, naming where.
func TestTheScanRefusesWhatItCannotPlace(t *testing.T) {
	for refusal, body := range map[string]string{
		"OR-J01-S01 is at 2 call sites": `func TestA(t *testing.T) {
	t.Run("OR-J01-S01/one", func(t *testing.T) {})
	t.Run("OR-J01-S01/two", func(t *testing.T) {})
}`,
		"a scenario id outside the start of a t.Run name: \"OR-J01-S02/in-a-table\"": `func TestA(t *testing.T) {
	for _, c := range []struct{ name string }{{"OR-J01-S02/in-a-table"}} {
		t.Run(c.name, func(t *testing.T) {})
	}
}`,
		"OR-J01-S03 runs below another test (TestA/group)": `func TestA(t *testing.T) {
	t.Run("group", func(t *testing.T) { t.Run("OR-J01-S03/nested", func(t *testing.T) {}) })
}`,
		"a_test.go:10:8: OR-J01-S04 runs under no Test": `type world struct{}

func (world) run(t *testing.T) {
	t.Run("OR-J01-S04/in-a-method", func(t *testing.T) {})
}`,
		"a scenario id outside the start of a t.Run name: \"see-OR-J01-S05\"": `func TestA(t *testing.T) {
	t.Run("see-OR-J01-S05", func(t *testing.T) {})
}`,
	} {
		_, err := scan(source{"a_test.go": []byte("//go:build integration\n\npackage critical_test\n\nimport \"testing\"\n\n" + body + "\n")})
		if err == nil || !strings.Contains(err.Error(), refusal) {
			t.Errorf("want %q, got %v", refusal, err)
		}
	}
}

// next is one past the highest id any origin branch or the checkout names,
// fetching first; scenarios lists the checkout's ids and those it adds and
// removes since a base.
func TestNextAndScenariosReadEveryBranch(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	root := t.TempDir()
	origin, work, other := filepath.Join(root, "origin.git"), filepath.Join(root, "work"), filepath.Join(root, "other")
	// An id with a "table:" prefix is in a table, as before the registry.
	scenarioFile := func(dir, name string, ids ...string) {
		t.Helper()
		var runs, table strings.Builder
		for _, id := range ids {
			if id, ok := strings.CutPrefix(id, "table:"); ok {
				fmt.Fprintf(&table, "var _ = []string{%q}\n", id+"/case")
				continue
			}
			fmt.Fprintf(&runs, "\tt.Run(%q, func(t *testing.T) {})\n", id+"/case")
		}
		src := "//go:build integration\n\npackage critical_test\n\nimport \"testing\"\n\n" + table.String() + "func Test" + strings.ToUpper(name[:1]) + name[1:] + "(t *testing.T) {\n" + runs.String() + "}\n"
		if err := os.MkdirAll(filepath.Join(dir, "critical"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "critical", name+"_test.go"), []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	commit := func(dir, branch string) {
		gitIn(t, dir, "add", "-A")
		gitIn(t, dir, "commit", "-q", "-m", branch)
		gitIn(t, dir, "push", "-q", "origin", "HEAD:refs/heads/"+branch)
	}
	gitIn(t, root, "init", "-q", "--bare", origin)
	gitIn(t, root, "clone", "-q", origin, work)
	scenarioFile(work, "alpha", "OR-J04-S07", "OR-J04-S08", "table:OR-J04-S09")
	commit(work, "master")
	gitIn(t, root, "clone", "-q", origin, other)
	scenarioFile(other, "beta", "OR-J04-S41")
	commit(other, "feature")

	t.Chdir(work)
	for journey, want := range map[string]string{"J04": "OR-J04-S42", "J05": "OR-J05-S01"} {
		if got, err := next(journey); err != nil || got != want {
			t.Errorf("next %s: got %s, %v; want %s", journey, got, err, want)
		}
	}
	scenarioFile(work, "alpha", "OR-J04-S08", "OR-J04-S09")
	scenarioFile(work, "gamma", "OR-J04-S99")
	if got, err := next("J04"); err != nil || got != "OR-J04-S100" {
		t.Errorf("next J04 past the checkout: got %s, %v", got, err)
	}
	for base, want := range map[string][]string{"": {"OR-J04-S08", "OR-J04-S09", "OR-J04-S99"}, "HEAD": {"-OR-J04-S07", "+OR-J04-S99"}, "origin/feature": {"-OR-J04-S07", "-OR-J04-S41", "+OR-J04-S99"}} {
		if got, err := scenarios(base); err != nil || !slices.Equal(got, want) {
			t.Errorf("scenarios -base %q: got %v, %v; want %v", base, got, err, want)
		}
	}
}

func gitIn(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.name=critical", "-c", "user.email=critical@localhost", "-c", "commit.gpgsign=false", "-c", "core.hooksPath=" + os.DevNull}, args...)...)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
}

func TestADuplicatedKeyIsRefused(t *testing.T) {
	for _, doc := range []string{`{"a": 1, "a": 2}`, `{"s": [{"id": 1, "id": 2}]}`} {
		if uniqueKeys(json.NewDecoder(strings.NewReader(doc))) == nil {
			t.Errorf("%s passed", doc)
		}
	}
	if err := uniqueKeys(json.NewDecoder(strings.NewReader(`{"a": {"a": [1, {"b": 2}]}}`))); err != nil {
		t.Error(err)
	}
}

// A test past its limit is stopped with every goroutine's stack and fails;
// the tests after it still run, and none runs twice: under go test, and with
// a test binary built beforehand, run through test2json.
func TestTheWatchdogStopsAStuckTestAndRunsTheRest(t *testing.T) {
	t.Run("go-test", func(t *testing.T) { watchdogStopsAStuckTest(t, false) })
	t.Run("test-binary", func(t *testing.T) { watchdogStopsAStuckTest(t, true) })
}

func watchdogStopsAStuckTest(t *testing.T, prebuilt bool) {
	dir := t.TempDir()
	for name, body := range map[string]string{
		"go.mod": "module " + pkg + "\n\ngo 1.24\n",
		"stuck_test.go": `package critical

import (
	"testing"
	"time"
)

func TestBefore(t *testing.T) {}

func TestStuck(t *testing.T) { time.Sleep(time.Hour) }

func TestAfter(t *testing.T) {}
`,
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	binary := filepath.Join(dir, "critical.test")
	if prebuilt {
		build := exec.Command("go", "test", "-c", "-o", binary, ".")
		build.Dir, build.Env = dir, append(os.Environ(), "GOWORK=off")
		if out, err := build.CombinedOutput(); err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
	}
	var report, log strings.Builder
	w := &watch{dir: dir, report: &report, out: io.Discard, log: &log, limit: func(test string) time.Duration {
		return map[bool]time.Duration{true: 2 * time.Second, false: time.Minute}[test == "TestStuck"]
	}}
	stopped, err := w.run(func(timeout time.Duration, done map[string]bool) []string {
		if prebuilt {
			return testBinary(binary, timeout, selection{skip: map[string]bool{}}.testArgs(done))
		}
		return append(append([]string{"go", "test", "-json", "-count=1", "-timeout", timeout.String()}, selection{skip: map[string]bool{}}.testArgs(done)...), ".")
	}, time.Now().Add(5*time.Minute))
	if !slices.Equal(stopped, []string{"TestStuck"}) || err == nil {
		t.Fatalf("stopped %v, err %v; want TestStuck stopped and an error", stopped, err)
	}
	results := map[string][]string{}
	dump := false
	for _, line := range strings.Split(strings.TrimSpace(report.String()), "\n") {
		var e struct{ Action, Package, Test, Output string }
		if err := json.Unmarshal([]byte(line), &e); err != nil {
			t.Fatalf("%q: %v", line, err)
		}
		if e.Package != pkg {
			t.Fatalf("an event of package %q: %s", e.Package, line)
		}
		if e.Action == "pass" || e.Action == "fail" {
			results[e.Test] = append(results[e.Test], e.Action)
		}
		dump = dump || strings.Contains(e.Output, "critical.TestStuck(")
	}
	// The rerun's package result passes, as check requires (test2json reports
	// none for the stopped run; go test a fail).
	if n := len(results[""]); n == 0 || results[""][n-1] != "pass" {
		t.Errorf("package results %v; want the last to pass", results[""])
	}
	for test, want := range map[string][]string{"TestBefore": {"pass"}, "TestStuck": {"fail"}, "TestAfter": {"pass"}} {
		if !slices.Equal(results[test], want) {
			t.Errorf("%s: %v; want %v", test, results[test], want)
		}
	}
	if !dump {
		t.Error("no goroutine dump names TestStuck")
	}
	if !strings.Contains(log.String(), "::error title=TestStuck stopped::") {
		t.Errorf("the log does not name the stopped test:\n%s", log.String())
	}
	for seconds, want := range map[float64]time.Duration{12: 2 * time.Minute, 100: 5 * time.Minute, -1: 10 * time.Minute} {
		measured := map[string]float64{}
		if seconds >= 0 {
			measured["TestX"] = seconds
		}
		if got := limit(measured, "TestX"); got != want {
			t.Errorf("limit after %vs: %s; want %s", seconds, got, want)
		}
	}
}

// durations keeps each test's longest pass across reports, keeps the
// measurement of a test that only failed, and drops tests the source lost.
func TestDurationsKeepTheLongestPass(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	if err := os.MkdirAll("critical", 0o755); err != nil {
		t.Fatal(err)
	}
	src := "//go:build integration\n\npackage critical_test\n\nimport \"testing\"\n\nfunc TestAlpha(t *testing.T) {}\n\nfunc TestBeta(t *testing.T) {}\n"
	if err := os.WriteFile("critical/a_test.go", []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile("critical/durations.json", []byte(`{"seconds": {"TestAlpha": 5, "TestBeta": 7, "TestGone": 9}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	var reports []string
	for i, events := range [][]event{
		{{Action: "pass", Package: pkg, Test: "TestAlpha", Elapsed: 10}, {Action: "fail", Package: pkg, Test: "TestBeta", Elapsed: 99}},
		{{Action: "pass", Package: pkg, Test: "TestAlpha", Elapsed: 12.04}, {Action: "pass", Package: pkg, Test: "TestAlpha/case", Elapsed: 50}},
	} {
		var b strings.Builder
		for _, e := range events {
			line, _ := json.Marshal(e)
			b.Write(append(line, '\n'))
		}
		path := filepath.Join(dir, fmt.Sprintf("run%d.jsonl", i))
		if err := os.WriteFile(path, []byte(b.String()), 0o644); err != nil {
			t.Fatal(err)
		}
		reports = append(reports, path)
	}
	if err := durations(reports); err != nil {
		t.Fatal(err)
	}
	got, err := readDurations()
	if err != nil {
		t.Fatal(err)
	}
	if want := map[string]float64{"TestAlpha": 12, "TestBeta": 7}; !reflect.DeepEqual(got, want) {
		t.Fatalf("durations: %v; want %v", got, want)
	}
}
