// Command critical runs the critical suite and proves what ran: the reviewed
// executable cases of critical/coverage.json (bound in
// critical/executables.json), not incidental nested passes.
//
//	go -C tools run ./critical [-case OR-JNN-SNN]... [-journey JNN]... | [-shard K/N]
//	go -C tools run ./critical prove [-want N] REPORT...
//	go -C tools run ./critical durations REPORT... | -run RUN
//
// A selection (-case, -journey) runs only those scenarios and qualifies
// nothing. -shard K/N runs the top-level tests critical/durations.json
// balances onto shard K; the last shard runs every test the others do not, so
// the shards cover the package once. Each run checks its own cases. prove
// checks that the shards' reports together are one complete run.
// durations rewrites the balance from complete-run reports, or with -run
// takes it from a complete CI run's critical-durations artifact.
package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
)

const pkg = "github.com/open-rails/openrails/critical"

var (
	scenario = regexp.MustCompile(`(?:^|/)(OR-J\d{2}-S\d{2,})(?:/|$)`)
	testFunc = regexp.MustCompile(`(?m)^func (Test\w+)\(\w+ \*testing\.T\)`)
	shardArg = regexp.MustCompile(`^([1-9][0-9]*)/([1-9][0-9]*)$`)
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "critical:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	top, err := exec.Command("git", "rev-parse", "--show-toplevel").Output()
	if err != nil {
		return fmt.Errorf("not in a checkout: %w", err)
	}
	if err := os.Chdir(strings.TrimSpace(string(top))); err != nil {
		return err
	}
	if len(args) > 0 && args[0] == "durations" {
		flags := flag.NewFlagSet("durations", flag.ExitOnError)
		run := flags.String("run", "", "a complete CI run whose "+durationsArtifact+" artifact replaces the file")
		_ = flags.Parse(args[1:])
		if *run != "" {
			return fetchDurations(*run)
		}
		if flags.NArg() == 0 {
			return errors.New("give the reports or -run RUN")
		}
		return durations(flags.Args())
	}
	if len(args) > 0 && args[0] == "prove" {
		flags := flag.NewFlagSet("prove", flag.ExitOnError)
		want := flags.Int("want", 0, "the number of shard reports a complete run has")
		_ = flags.Parse(args[1:])
		if flags.NArg() == 0 {
			return errors.New("give the reports")
		}
		if *want > 0 && flags.NArg() != *want {
			return fmt.Errorf("%d shard reports; expected %d", flags.NArg(), *want)
		}
		s, err := load()
		if err != nil {
			return err
		}
		sel, err := s.all()
		if err != nil {
			return err
		}
		return s.check(sel, flags.Args())
	}
	var sel selection
	flags := flag.NewFlagSet("critical", flag.ExitOnError)
	flags.Func("case", "a scenario to run (OR-JNN-SNN)", func(v string) error { sel.cases = append(sel.cases, v); return nil })
	flags.Func("journey", "a journey to run (JNN)", func(v string) error { sel.journeys = append(sel.journeys, v); return nil })
	flags.StringVar(&sel.shard, "shard", "", "K/N: shard K of N")
	_ = flags.Parse(args)
	s, err := load()
	if err != nil {
		return err
	}
	if err := s.plan(&sel); err != nil {
		return err
	}
	return s.runSuite(sel)
}

// suite is the manifest and its executable bindings.
type suite struct {
	ids      map[string]bool
	journeys map[string]string // scenario to journey
	bindings map[string][]string
	owners   map[string]string // executable name to scenario
}

// selection is what one run requires: the scenarios expected and the
// executable names that must each run and pass once, with the go test
// selection that runs them.
type selection struct {
	cases, journeys []string
	shard           string
	expected        map[string]bool
	required        map[string]bool
	testArgs        []string
	scope           string
}

func load() (*suite, error) {
	var manifest struct {
		Scenarios []struct{ ID, Journey string } `json:"scenarios"`
	}
	var executables struct {
		Scenarios map[string][]string `json:"scenarios"`
	}
	if err := readJSON("critical/coverage.json", &manifest); err != nil {
		return nil, err
	}
	if err := readJSON("critical/executables.json", &executables); err != nil {
		return nil, err
	}
	s := &suite{ids: map[string]bool{}, journeys: map[string]string{}, bindings: executables.Scenarios, owners: map[string]string{}}
	for _, row := range manifest.Scenarios {
		if s.ids[row.ID] {
			return nil, errors.New("critical manifest has duplicated scenario identities")
		}
		s.ids[row.ID], s.journeys[row.ID] = true, row.Journey
	}
	for id, names := range s.bindings {
		if !s.ids[id] {
			return nil, errors.New("executable map names unknown scenarios")
		}
		if len(names) == 0 {
			return nil, fmt.Errorf("empty executable binding: %s", id)
		}
		for _, name := range names {
			m := scenario.FindStringSubmatch(name)
			if _, dup := s.owners[name]; m == nil || m[1] != id || dup {
				return nil, fmt.Errorf("invalid or duplicate executable binding: %s", name)
			}
			s.owners[name] = id
		}
	}
	return s, nil
}

// all is the complete suite's requirement: every scenario, each bound.
func (s *suite) all() (selection, error) {
	sel := selection{expected: map[string]bool{}, required: map[string]bool{}, scope: "complete critical suite"}
	for id := range s.ids {
		sel.expected[id] = true
	}
	for name := range s.owners {
		sel.required[name] = true
	}
	return sel, s.bound(sel.expected)
}

// bound refuses an expected scenario no executable is bound to.
func (s *suite) bound(expected map[string]bool) error {
	var missing []string
	for id := range expected {
		if _, ok := s.bindings[id]; !ok {
			missing = append(missing, id)
		}
	}
	if missing != nil {
		slices.Sort(missing)
		return errors.New("missing reviewed executable bindings: " + strings.Join(missing, ", "))
	}
	return nil
}

// plan fills sel's requirement and its go test selection.
func (s *suite) plan(sel *selection) error {
	focused := len(sel.cases)+len(sel.journeys) > 0
	sel.expected, sel.required = map[string]bool{}, map[string]bool{}
	if sel.shard != "" {
		m := shardArg.FindStringSubmatch(sel.shard)
		if m == nil || focused {
			return errors.New("-shard is K/N with 1 <= K <= N, without -case or -journey")
		}
		index, _ := strconv.Atoi(m[1])
		count, _ := strconv.Atoi(m[2])
		if index > count {
			return errors.New("-shard is K/N with 1 <= K <= N")
		}
		tests, err := s.topLevel()
		if err != nil {
			return err
		}
		seconds, err := readDurations()
		if err != nil {
			return err
		}
		shards := balance(count, tests, seconds)
		others := map[string]bool{}
		for i, shard := range shards {
			if i != index-1 {
				for t := range shard {
					others[t] = true
				}
			}
		}
		owned := func(test string) bool { return !others[test] }
		sel.testArgs = []string{"-skip", alternation(others)}
		if index < count {
			owned = func(test string) bool { return shards[index-1][test] }
			sel.testArgs = []string{"-run", alternation(shards[index-1])}
		}
		for name, id := range s.owners {
			if owned(top(name)) {
				sel.required[name], sel.expected[id] = true, true
			}
		}
		sel.scope = "shard " + sel.shard + ": qualifies nothing alone"
		return nil
	}
	journeys := map[string]bool{}
	for _, j := range s.journeys {
		journeys[j] = true
	}
	seen := map[string]bool{}
	for _, c := range sel.cases {
		if seen[c] || !s.ids[c] {
			return errors.New("a selection names unique, known scenario IDs and journeys")
		}
		seen[c], sel.expected[c] = true, true
	}
	for _, j := range sel.journeys {
		if !journeys[j] {
			return errors.New("a selection names unique, known scenario IDs and journeys")
		}
		for id, journey := range s.journeys {
			if journey == j {
				sel.expected[id] = true
			}
		}
	}
	if !focused {
		all, err := s.all()
		*sel = all
		return err
	}
	if err := s.bound(sel.expected); err != nil {
		return err
	}
	tops := map[string]bool{}
	for name, id := range s.owners {
		if sel.expected[id] {
			sel.required[name], tops[top(name)] = true, true
		}
	}
	ids := slices.Sorted(func(yield func(string) bool) {
		for id := range sel.expected {
			if !yield(id) {
				return
			}
		}
	})
	sel.testArgs = []string{"-run", "^(" + strings.Join(sortedKeys(tops), "|") + ")$/^(" + strings.Join(ids, "|") + ")$"}
	sel.scope = "focused: qualifies nothing"
	return nil
}

// runSuite runs the selection, its events to the report directory, and checks them.
func (s *suite) runSuite(sel selection) error {
	for _, v := range []string{"OPENRAILS_CRITICAL_DSN", "OPENRAILS_CRITICAL_CLICKHOUSE_ADDR"} {
		if os.Getenv(v) == "" {
			return fmt.Errorf("set %s to an owned disposable server", v)
		}
	}
	dir := os.Getenv("OPENRAILS_CRITICAL_REPORT_DIR")
	if dir == "" {
		var err error
		if dir, err = os.MkdirTemp("", "openrails-critical-"); err != nil {
			return err
		}
		os.Setenv("OPENRAILS_CRITICAL_REPORT_DIR", dir)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	report := filepath.Join(dir, "events.jsonl")
	f, err := os.Create(report)
	if err != nil {
		return err
	}
	// A shard runs part of the suite: a hung test fails it, with its stack,
	// well inside the job's limit.
	timeout := "60m"
	if sel.shard != "" {
		timeout = "35m"
	}
	args := append([]string{"test", "-race", "-json", "-tags=integration", "-count=1", "-p", "2", "-parallel", "2", "-timeout", timeout}, sel.testArgs...)
	cmd := exec.Command("go", append(args, "./critical")...)
	cmd.Env = append(os.Environ(), "GOWORK=off")
	cmd.Stdout, cmd.Stderr = io.MultiWriter(os.Stdout, f), os.Stderr
	ran := cmd.Run()
	if err := f.Close(); err != nil {
		return err
	}
	return errors.Join(s.check(sel, []string{report}), ran)
}

type event struct {
	Action, Package, Test string
	Elapsed               float64
}

// check proves the reports ran and passed every required case exactly once.
// Several reports are the shards of one complete run.
func (s *suite) check(sel selection, reports []string) error {
	runs, passes, ranIn := map[string]int{}, map[string]int{}, map[string][]string{}
	var failures []string
	for _, report := range reports {
		shard := filepath.Base(filepath.Dir(report))
		passed := false
		err := eachEvent(report, func(e event) {
			if e.Package != pkg {
				return
			}
			if e.Action == "pass" && e.Test == "" {
				passed = true
			}
			if e.Action == "fail" || e.Action == "build-fail" || e.Action == "skip" {
				failures = append(failures, fmt.Sprintf("%s: %s (%s)", e.Action, cmp(e.Test, "critical package"), shard))
			}
			if e.Action == "run" && e.Test != "" && !strings.Contains(e.Test, "/") {
				ranIn[e.Test] = append(ranIn[e.Test], shard)
			}
			m := scenario.FindStringSubmatch(e.Test)
			if m == nil {
				return
			}
			roots, ok := s.bindings[m[1]]
			if !s.ids[m[1]] || !ok {
				failures = append(failures, "unmapped executed scenario: "+m[1])
				return
			}
			if !slices.ContainsFunc(roots, func(root string) bool { return e.Test == root || strings.HasPrefix(e.Test, root+"/") }) {
				failures = append(failures, "unregistered executable case: "+e.Test)
			}
			if _, owned := s.owners[e.Test]; owned {
				switch e.Action {
				case "run":
					runs[e.Test]++
				case "pass":
					passes[e.Test]++
				}
			}
		})
		if err != nil {
			return err
		}
		if !passed {
			failures = append(failures, fmt.Sprintf("critical package did not pass (%s)", shard))
		}
	}
	for _, test := range sortedKeys(ranIn) {
		if in := ranIn[test]; len(in) > 1 {
			failures = append(failures, fmt.Sprintf("%s ran %d times: %s", test, len(in), strings.Join(in, ", ")))
		}
	}
	for _, name := range sortedKeys(sel.required) {
		if runs[name] != 1 || passes[name] != 1 {
			failures = append(failures, fmt.Sprintf("%s: expected one run and pass; got %d runs, %d passes", name, runs[name], passes[name]))
		}
	}
	if failures != nil {
		return errors.New("critical qualification failed:\n" + strings.Join(failures, "\n"))
	}
	scope := sel.scope
	if len(reports) > 1 {
		scope = fmt.Sprintf("complete critical suite across %d shards", len(reports))
	}
	out, _ := json.Marshal(map[string]any{"selected_scenarios": len(sel.expected), "required_executable_cases": len(sel.required), "passed_executable_cases": len(sel.required), "scope": scope})
	fmt.Println(string(out))
	return nil
}

// durations rewrites critical/durations.json from complete-run reports.
func durations(reports []string) error {
	seconds := map[string]float64{}
	for _, report := range reports {
		err := eachEvent(report, func(e event) {
			if e.Package == pkg && e.Test != "" && !strings.Contains(e.Test, "/") && (e.Action == "pass" || e.Action == "fail") {
				seconds[e.Test] = float64(int(e.Elapsed*10+0.5)) / 10
			}
		})
		if err != nil {
			return err
		}
	}
	out, err := json.MarshalIndent(map[string]any{
		"meaning": "Seconds each top-level critical test took in a complete run; they balance the CI shards. Refresh with go -C tools run ./critical durations -run RUN",
		"seconds": seconds,
	}, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile("critical/durations.json", append(out, '\n'), 0o644)
}

// durationsArtifact is the CI artifact of a complete run's durations.json.
const durationsArtifact = "critical-durations"

// fetchDurations replaces critical/durations.json with a complete CI run's.
func fetchDurations(run string) error {
	dir, err := os.MkdirTemp("", "critical-durations-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	cmd := exec.Command("gh", "run", "download", run, "-n", durationsArtifact, "-D", dir)
	cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("run %s: %w", run, err)
	}
	path := filepath.Join(dir, "durations.json")
	var d struct {
		Seconds map[string]float64 `json:"seconds"`
	}
	if err := readJSON(path, &d); err != nil {
		return err
	}
	if len(d.Seconds) == 0 {
		return fmt.Errorf("run %s measured no tests", run)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return os.WriteFile("critical/durations.json", raw, 0o644)
}

// topLevel is the critical package's top-level tests, from its tagged test
// files, and the tests the bindings name, each with its scenarios.
func (s *suite) topLevel() (map[string]int, error) {
	cmd := exec.Command("go", "list", "-find", "-tags", "integration", "-f", "{{range .TestGoFiles}}{{$.Dir}}/{{.}}\n{{end}}{{range .XTestGoFiles}}{{$.Dir}}/{{.}}\n{{end}}", "./critical")
	cmd.Env = append(os.Environ(), "GOWORK=off")
	cmd.Stderr = os.Stderr
	listed, err := cmd.Output()
	if err != nil {
		return nil, err
	}
	tests := map[string]int{}
	for _, path := range strings.Fields(string(listed)) {
		src, err := os.ReadFile(path)
		if err != nil {
			return nil, err
		}
		for _, m := range testFunc.FindAllSubmatch(src, -1) {
			tests[string(m[1])] += 0
		}
	}
	ids := map[string]map[string]bool{}
	for name, id := range s.owners {
		if ids[top(name)] == nil {
			ids[top(name)] = map[string]bool{}
		}
		ids[top(name)][id] = true
	}
	for t, set := range ids {
		tests[t] = len(set)
	}
	return tests, nil
}

// balance puts the longest test first onto the least loaded shard. A test
// without a measurement weighs its scenarios at the measured seconds per
// scenario.
func balance(count int, tests map[string]int, seconds map[string]float64) []map[string]bool {
	// In name order: every shard's job computes the same plan to the bit.
	measured, scenarios := 0.0, 0
	for _, t := range sortedKeys(tests) {
		if v, ok := seconds[t]; ok {
			measured, scenarios = measured+v, scenarios+tests[t]
		}
	}
	perScenario := 1.0
	if scenarios > 0 {
		perScenario = measured / float64(scenarios)
	}
	of := func(t string) float64 {
		if v, ok := seconds[t]; ok {
			return v
		}
		return float64(max(tests[t], 1)) * perScenario
	}
	order := sortedKeys(tests)
	sort.SliceStable(order, func(i, j int) bool { return of(order[i]) > of(order[j]) })
	loads, shards := make([]float64, count), make([]map[string]bool, count)
	for i := range shards {
		shards[i] = map[string]bool{}
	}
	for _, t := range order {
		least := 0
		for i := range loads {
			if loads[i] < loads[least] {
				least = i
			}
		}
		shards[least][t] = true
		loads[least] += of(t)
	}
	return shards
}

func alternation(names map[string]bool) string {
	quoted := sortedKeys(names)
	for i, n := range quoted {
		quoted[i] = regexp.QuoteMeta(n)
	}
	return "^(" + strings.Join(quoted, "|") + ")$"
}

func readDurations() (map[string]float64, error) {
	var d struct {
		Seconds map[string]float64 `json:"seconds"`
	}
	err := readJSON("critical/durations.json", &d)
	if errors.Is(err, os.ErrNotExist) {
		return map[string]float64{}, nil
	}
	return d.Seconds, err
}

// readJSON decodes path into v, refusing a duplicated key in any object.
func readJSON(path string, v any) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if err := uniqueKeys(json.NewDecoder(bytes.NewReader(raw))); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	return json.Unmarshal(raw, v)
}

func uniqueKeys(d *json.Decoder) error {
	t, err := d.Token()
	if err != nil {
		return err
	}
	switch t {
	case json.Delim('{'):
		seen := map[string]bool{}
		for d.More() {
			k, err := d.Token()
			if err != nil {
				return err
			}
			if seen[k.(string)] {
				return fmt.Errorf("duplicate JSON key: %s", k)
			}
			seen[k.(string)] = true
			if err := uniqueKeys(d); err != nil {
				return err
			}
		}
		_, err = d.Token()
	case json.Delim('['):
		for d.More() {
			if err := uniqueKeys(d); err != nil {
				return err
			}
		}
		_, err = d.Token()
	}
	return err
}

func eachEvent(path string, fn func(event)) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 64<<20)
	for sc.Scan() {
		var e event
		if err := json.Unmarshal(sc.Bytes(), &e); err != nil {
			return fmt.Errorf("%s: %w", path, err)
		}
		fn(e)
	}
	return sc.Err()
}

func top(name string) string { t, _, _ := strings.Cut(name, "/"); return t }

func cmp(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}
