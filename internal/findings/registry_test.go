package findings

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// typeLiteral is a finding type as source names it.
var typeLiteral = regexp.MustCompile(`["'](pull|derive|life|consistency|notify|catalog|credits|fees|mrr|card|import)\.[a-z0-9_]+(\.[a-z0-9_]+)?["']`)

// raisedTypes are the finding types the module's Go and its queries name;
// with migrations, those its SQL functions raise.
func raisedTypes(t *testing.T, migrations bool) map[string][]string {
	t.Helper()
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	skip := []string{".git", "web", "docs", "critical", "testdata", filepath.Join("internal", "db", "gen"), filepath.Join("internal", "findings")}
	found := map[string][]string{}
	err = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, path)
		if d.IsDir() {
			if slices.Contains(skip, rel) || strings.HasPrefix(d.Name(), ".") && rel != "." || d.Name() == "node_modules" {
				return filepath.SkipDir
			}
			return nil
		}
		goSource := strings.HasSuffix(path, ".go") && !strings.HasSuffix(path, "_test.go")
		query := strings.HasSuffix(path, ".sql") && (strings.HasPrefix(rel, filepath.Join("internal", "db", "queries")) || strings.HasPrefix(rel, filepath.Join("internal", "migrate")))
		if !goSource && !query {
			return nil
		}
		if strings.HasPrefix(rel, filepath.Join("internal", "migrate")) != migrations {
			return nil
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		for _, m := range typeLiteral.FindAllString(string(b), -1) {
			name := m[1 : len(m)-1]
			found[name] = append(found[name], rel)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return found
}

func TestEveryRaisedTypeIsRegistered(t *testing.T) {
	raised := raisedTypes(t, false)
	for name, files := range raised {
		if _, ok := Lookup(name); !ok {
			t.Errorf("finding type %s (%s) is not registered in internal/findings", name, strings.Join(files, ", "))
		}
	}
	// SQL functions in the migrations raise some; a migration also names types
	// it deletes, so it only answers whether a type is raised anywhere.
	functions := raisedTypes(t, true)
	for _, s := range Specs() {
		if _, ok := raised[s.Type]; !ok {
			if _, ok := functions[s.Type]; !ok {
				t.Errorf("registered finding type %s is raised nowhere: delete it", s.Type)
			}
		}
	}
}

func TestEveryTypeIsComplete(t *testing.T) {
	for _, s := range Specs() {
		if !typeLiteral.MatchString(`"` + s.Type + `"`) {
			t.Errorf("%s: not a finding type", s.Type)
		}
		if s.Label == "" {
			t.Errorf("%s: no label", s.Type)
		}
		if !slices.Contains([]string{SeverityCritical, SeverityHigh, SeverityMedium, SeverityLow}, s.Severity) {
			t.Errorf("%s: severity %q", s.Type, s.Severity)
		}
		if !slices.Contains([]Resolver{ResolvedByPass, ResolvedByRecovery, ResolvedByRead, ResolvedByPerson}, s.Resolver) {
			t.Errorf("%s: no resolver", s.Type)
		}
		if !slices.Contains([]Alert{AlertNone, AlertWebhook, AlertEmail}, s.Alert) {
			t.Errorf("%s: alert %q", s.Type, s.Alert)
		}
		switch s.Class {
		case ClassIssue:
		case ClassInfo:
			if s.Alert != AlertNone {
				t.Errorf("%s: informational, yet it alerts", s.Type)
			}
		case ClassProposal:
			if s.Cause != CauseSubject {
				t.Errorf("%s: a proposal is one change, its own cause", s.Type)
			}
		default:
			t.Errorf("%s: class %q", s.Type, s.Class)
		}
		if (s.Class == ClassProposal) != strings.HasPrefix(s.Type, "pull.") {
			t.Errorf("%s: pull.* types are the proposals, and only they", s.Type)
		}
	}
}
