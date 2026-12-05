// Command critical runs the critical suite and proves what ran. The registry
// is the source: each t.Run("OR-JNN-SNN/…") in critical/*_test.go is a
// scenario, and the t.Run names beneath it are the executables it must run.
//
//	go -C tools run ./critical [-case OR-JNN-SNN]... [-journey JNN]... | [-shard K/N] [-binary FILE]
//	go -C tools run ./critical prove [-want N] REPORT...
//	go -C tools run ./critical durations REPORT... | -run RUN
//	go -C tools run ./critical shards N
//	go -C tools run ./critical next JNN
//	go -C tools run ./critical scenarios [-base REF]
//
// A selection (-case, -journey) runs only those scenarios and qualifies
// nothing. -shard K/N runs the top-level tests critical/durations.json
// balances onto shard K; the last shard runs every test the others do not, so
// the shards cover the package once. -binary runs a test binary already built
// from critical (go test -race -tags=integration -c) instead of go test, so CI
// compiles it while its services start. A watchdog stops a top-level test that
// outlives its limit (see limit) with a goroutine dump, fails it and runs the
// rest. Each run checks its own cases. prove checks that the shards' reports
// together are one complete run. durations updates the measurements from
// reports, or with -run takes a complete CI run's critical-durations
// artifact. shards prints the plan they balance onto N shards. next prints a journey's next scenario id, past every origin
// branch's; scenarios lists the checkout's scenario ids, or with -base those
// it adds (+) and removes (-).
package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
)

const pkg = "github.com/open-rails/openrails/critical"

var (
	scenario   = regexp.MustCompile(`(?:^|/)(OR-J\d{2}-S\d{2,})(?:/|$)`)
	shardArg   = regexp.MustCompile(`^([1-9][0-9]*)/([1-9][0-9]*)$`)
	journeyArg = regexp.MustCompile(`^J\d{2}$`)
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "critical:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	wd, err := os.Getwd()
	if err != nil {
		return err
	}
	top, err := exec.Command("git", "rev-parse", "--show-toplevel").Output()
	if err != nil {
		return fmt.Errorf("not in a checkout: %w", err)
	}
	if err := os.Chdir(strings.TrimSpace(string(top))); err != nil {
		return err
	}
	command := ""
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		command, args = args[0], args[1:]
	}
	switch command {
	case "durations":
		flags := flag.NewFlagSet("durations", flag.ExitOnError)
		run := flags.String("run", "", "a complete CI run whose "+durationsArtifact+" artifact replaces the file")
		_ = flags.Parse(args)
		if *run != "" {
			return fetchDurations(*run)
		}
		if flags.NArg() == 0 {
			return errors.New("give the reports or -run RUN")
		}
		return durations(flags.Args())
	case "shards":
		count, err := strconv.Atoi(strings.Join(args, " "))
		if err != nil || count < 1 {
			return errors.New("shards takes a count: shards N")
		}
		s, err := load()
		if err != nil {
			return err
		}
		seconds, err := readDurations()
		if err != nil {
			return err
		}
		for _, l := range plan(count, s.tests, seconds) {
			fmt.Println(l)
		}
		return nil
	case "prove":
		flags := flag.NewFlagSet("prove", flag.ExitOnError)
		want := flags.Int("want", 0, "the number of shard reports a complete run has")
		_ = flags.Parse(args)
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
		return s.check(s.all(), flags.Args())
	case "next":
		if len(args) != 1 || !journeyArg.MatchString(args[0]) {
			return errors.New("next takes a journey: next JNN")
		}
		id, err := next(args[0])
		if err != nil {
			return err
		}
		fmt.Println(id)
		return nil
	case "scenarios":
		flags := flag.NewFlagSet("scenarios", flag.ExitOnError)
		base := flags.String("base", "", "a revision: list the scenarios added (+) and removed (-) since it")
		_ = flags.Parse(args)
		lines, err := scenarios(*base)
		for _, l := range lines {
			fmt.Println(l)
		}
		return err
	case "":
	default:
		return fmt.Errorf("unknown command %q", command)
	}
	var sel selection
	flags := flag.NewFlagSet("critical", flag.ExitOnError)
	flags.Func("case", "a scenario to run (OR-JNN-SNN)", func(v string) error { sel.cases = append(sel.cases, v); return nil })
	flags.Func("journey", "a journey to run (JNN)", func(v string) error { sel.journeys = append(sel.journeys, v); return nil })
	flags.StringVar(&sel.shard, "shard", "", "K/N: shard K of N")
	binary := flags.String("binary", "", "a test binary built from critical with go test -race -tags=integration -c, run instead of go test")
	_ = flags.Parse(args)
	if *binary != "" && !filepath.IsAbs(*binary) {
		*binary = filepath.Join(wd, *binary)
	}
	s, err := load()
	if err != nil {
		return err
	}
	if err := s.plan(&sel); err != nil {
		return err
	}
	return s.runSuite(sel, *binary)
}

// suite is the registry the checkout's source declares.
type suite struct {
	scenarios map[string][]executable // each scenario's executables
	tests     map[string]int          // each top-level test's scenarios
}

// selection is what one run requires: the scenarios expected and the
// executables that must each run and pass, with the go test selection that
// runs them.
type selection struct {
	cases, journeys []string
	shard           string
	expected        map[string]bool
	required        map[executable]bool
	run             string          // go test -run; empty runs every test
	skip            map[string]bool // top-level tests go test skips
	scope           string
}

// testArgs selects the tests, skipping also those in done.
func (sel selection) testArgs(done map[string]bool) []string {
	var args []string
	if sel.run != "" {
		args = append(args, "-run", sel.run)
	}
	skip := maps.Clone(sel.skip)
	if skip == nil {
		skip = map[string]bool{}
	}
	maps.Copy(skip, done)
	if len(skip) > 0 {
		args = append(args, "-skip", alternation(skip))
	}
	return args
}

func load() (*suite, error) {
	src, err := readSource()
	if err != nil {
		return nil, err
	}
	return scan(src)
}

// all is the complete suite's requirement: every scenario and executable.
func (s *suite) all() selection {
	sel := selection{expected: map[string]bool{}, required: map[executable]bool{}, scope: "complete critical suite"}
	for id, exes := range s.scenarios {
		sel.expected[id] = true
		for _, e := range exes {
			sel.required[e] = true
		}
	}
	return sel
}

// plan fills sel's requirement and its go test selection.
func (s *suite) plan(sel *selection) error {
	focused := len(sel.cases)+len(sel.journeys) > 0
	sel.expected, sel.required = map[string]bool{}, map[executable]bool{}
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
		seconds, err := readDurations()
		if err != nil {
			return err
		}
		shards := balance(count, s.tests, seconds)
		others := map[string]bool{}
		for i, shard := range shards {
			if i != index-1 {
				for t := range shard {
					others[t] = true
				}
			}
		}
		owned := func(test string) bool { return !others[test] }
		sel.skip = others
		if index < count {
			owned = func(test string) bool { return shards[index-1][test] }
			sel.run, sel.skip = alternation(shards[index-1]), nil
		}
		for id, exes := range s.scenarios {
			for _, e := range exes {
				if owned(top(e.name)) {
					sel.required[e], sel.expected[id] = true, true
				}
			}
		}
		sel.scope = "shard " + sel.shard + ": qualifies nothing alone"
		return nil
	}
	journeys := map[string]bool{}
	for id := range s.scenarios {
		journeys[journey(id)] = true
	}
	seen := map[string]bool{}
	for _, c := range sel.cases {
		if _, ok := s.scenarios[c]; seen[c] || !ok {
			return errors.New("a selection names unique, known scenario IDs and journeys")
		}
		seen[c], sel.expected[c] = true, true
	}
	for _, j := range sel.journeys {
		if seen[j] || !journeys[j] {
			return errors.New("a selection names unique, known scenario IDs and journeys")
		}
		seen[j] = true
		for id := range s.scenarios {
			if journey(id) == j {
				sel.expected[id] = true
			}
		}
	}
	if !focused {
		*sel = s.all()
		return nil
	}
	tops := map[string]bool{}
	for id := range sel.expected {
		for _, e := range s.scenarios[id] {
			sel.required[e], tops[top(e.name)] = true, true
		}
	}
	sel.run = "^(" + strings.Join(sortedKeys(tops), "|") + ")$/^(" + strings.Join(sortedKeys(sel.expected), "|") + ")$"
	sel.scope = "focused: qualifies nothing"
	return nil
}

// runSuite runs the selection, its events to the report directory, and checks
// them: with go test, or with binary through test2json as go test runs it.
func (s *suite) runSuite(sel selection, binary string) error {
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
	seconds, err := readDurations()
	if err != nil {
		return err
	}
	// The run's own limit, behind the watchdog: a shard runs part of the
	// suite, and stops inside its job's 30 minutes with its report.
	deadline := time.Now().Add(60 * time.Minute)
	if sel.shard != "" {
		deadline = time.Now().Add(22 * time.Minute)
	}
	// critical is its own module, so the library never requires its dependencies.
	w := &watch{dir: "critical", report: f, out: os.Stdout, log: os.Stderr, limit: func(test string) time.Duration { return limit(seconds, test) }}
	stopped, ran := w.run(func(timeout time.Duration, done map[string]bool) []string {
		if binary != "" {
			return testBinary(binary, timeout, sel.testArgs(done))
		}
		args := []string{"go", "test", "-race", "-json", "-tags=integration", "-count=1", "-p", "2", "-parallel", "2", "-timeout", timeout.String()}
		return append(append(args, sel.testArgs(done)...), ".")
	}, deadline)
	if err := f.Close(); err != nil {
		return err
	}
	if stopped != nil {
		ran = errors.Join(ran, fmt.Errorf("the watchdog stopped %s past its limit; each one's goroutine dump is in the log", strings.Join(stopped, ", ")))
	}
	return errors.Join(s.check(sel, []string{report}), ran)
}

// testBinary runs a test binary as go test -json runs one: through test2json,
// in the package's directory, its go test flags spelled -test.*.
func testBinary(binary string, timeout time.Duration, selection []string) []string {
	args := []string{"go", "tool", "test2json", "-t", "-p", pkg, binary, "-test.v=test2json", "-test.paniconexit0", "-test.count=1", "-test.parallel=2", "-test.timeout=" + timeout.String()}
	for _, a := range selection {
		if strings.HasPrefix(a, "-") {
			a = "-test." + strings.TrimPrefix(a, "-")
		}
		args = append(args, a)
	}
	return args
}

type event struct {
	Action, Package, Test string
	Elapsed               float64
}

// check proves the reports ran and passed every required executable: one run
// and pass of a named one, at least one run of an open one and every run
// passed. Several reports are the shards of one complete run.
func (s *suite) check(sel selection, reports []string) error {
	runs, passes, ranIn := map[executable]int{}, map[executable]int{}, map[string][]string{}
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
			exes, ok := s.scenarios[m[1]]
			if !ok {
				failures = append(failures, "unregistered scenario ran: "+e.Test)
				return
			}
			if !slices.ContainsFunc(exes, func(x executable) bool { return x.covers(e.Test) }) {
				failures = append(failures, "unregistered executable case: "+e.Test)
			}
			for _, x := range exes {
				if x.name == e.Test || x.open && strings.HasPrefix(e.Test, x.name) {
					switch e.Action {
					case "run":
						runs[x]++
					case "pass":
						passes[x]++
					}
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
	required := slices.SortedFunc(func(yield func(executable) bool) {
		for x := range sel.required {
			if !yield(x) {
				return
			}
		}
	}, func(a, b executable) int { return strings.Compare(a.String(), b.String()) })
	for _, x := range required {
		if x.open && (runs[x] == 0 || passes[x] != runs[x]) {
			failures = append(failures, fmt.Sprintf("%s: expected runs that all pass; got %d runs, %d passes", x, runs[x], passes[x]))
		}
		if !x.open && (runs[x] != 1 || passes[x] != 1) {
			failures = append(failures, fmt.Sprintf("%s: expected one run and pass; got %d runs, %d passes", x, runs[x], passes[x]))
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

// durations updates critical/durations.json from reports: each top-level
// test's longest passing run among them (a failing run measures nothing),
// and drops the tests the source no longer declares.
func durations(reports []string) error {
	s, err := load()
	if err != nil {
		return err
	}
	seconds, err := readDurations()
	if err != nil {
		return err
	}
	measured := map[string]float64{}
	for _, report := range reports {
		err := eachEvent(report, func(e event) {
			if e.Package == pkg && e.Test != "" && !strings.Contains(e.Test, "/") && e.Action == "pass" {
				measured[e.Test] = max(measured[e.Test], float64(int(e.Elapsed*10+0.5))/10)
			}
		})
		if err != nil {
			return err
		}
	}
	maps.Copy(seconds, measured)
	maps.DeleteFunc(seconds, func(test string, _ float64) bool { _, ok := s.tests[test]; return !ok })
	out, err := json.MarshalIndent(map[string]any{
		"meaning": "Seconds each top-level critical test's longest measured pass took. They balance the CI shards and set each test's watchdog limit, three times them and at least 2m. Refresh with go -C tools run ./critical durations -run RUN",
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

// weigh is each test's seconds: its measurement, or its scenarios at the
// measured seconds per scenario.
func weigh(tests map[string]int, seconds map[string]float64) func(string) float64 {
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
	return func(t string) float64 {
		if v, ok := seconds[t]; ok {
			return v
		}
		return float64(max(tests[t], 1)) * perScenario
	}
}

// balance puts the longest test first onto the least loaded shard.
func balance(count int, tests map[string]int, seconds map[string]float64) []map[string]bool {
	of := weigh(tests, seconds)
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

// plan is each shard's line of the balance: its seconds, its tests and its
// longest, loaded heaviest first.
func plan(count int, tests map[string]int, seconds map[string]float64) []string {
	of := weigh(tests, seconds)
	type shard struct {
		index           int
		load            float64
		tests           int
		longest         string
		longestDuration float64
	}
	var shards []shard
	for i, names := range balance(count, tests, seconds) {
		s := shard{index: i + 1, tests: len(names)}
		for _, t := range sortedKeys(names) {
			s.load += of(t)
			if of(t) > s.longestDuration {
				s.longest, s.longestDuration = t, of(t)
			}
		}
		shards = append(shards, s)
	}
	slices.SortStableFunc(shards, func(a, b shard) int { return cmpFloat(b.load, a.load) })
	lines := make([]string, len(shards))
	for i, s := range shards {
		lines[i] = fmt.Sprintf("%d/%d\t%.0fs\ttests %d\tlongest %s %.0fs", s.index, count, s.load, s.tests, s.longest, s.longestDuration)
	}
	return lines
}

func cmpFloat(a, b float64) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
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
	if d.Seconds == nil {
		d.Seconds = map[string]float64{}
	}
	if errors.Is(err, os.ErrNotExist) {
		return d.Seconds, nil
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
