package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"
)

const shards = 8 // ci.yaml's CRITICAL_SHARDS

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
	tests, err := s.topLevel()
	if err != nil {
		t.Fatal(err)
	}
	for _, count := range []int{1, shards} {
		covered := map[string]int{}
		for k := 1; k <= count; k++ {
			sel := selection{shard: fmt.Sprintf("%d/%d", k, count)}
			if err := s.plan(&sel); err != nil {
				t.Fatal(err)
			}
			if want := map[bool]string{true: "-skip", false: "-run"}[k == count]; sel.testArgs[0] != want {
				t.Fatalf("shard %d/%d selects with %s; want %s", k, count, sel.testArgs[0], want)
			}
			re := regexp.MustCompile(sel.testArgs[1])
			for test := range tests {
				if re.MatchString(test) != (k == count) {
					covered[test]++
				}
			}
		}
		for test := range tests {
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

// Each shard's report proves its own cases; only all of them together prove
// the suite, and a test that ran twice fails it.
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
	all, err := s.all()
	if err != nil {
		t.Fatal(err)
	}
	if err := s.check(all, reports); err != nil {
		t.Fatal(err)
	}
	if s.check(all, reports[1:]) == nil {
		t.Fatal("a missing shard passed")
	}
	var any string
	for name := range s.owners {
		any = name
		break
	}
	again := report(t, filepath.Join(dir, "again"), map[string]bool{any: true})
	if s.check(all, append(reports, again)) == nil {
		t.Fatal("a test that ran twice passed")
	}
}

// report writes a passing go test -json report of names and their parents.
func report(t *testing.T, dir string, names map[string]bool) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	tests := map[string]bool{}
	for name := range names {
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
