package main

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func TestMasterTakesOnlyTheCandidateAndTheRelease(t *testing.T) {
	const repo = "open-rails/openrails"
	for _, c := range []struct {
		headRepo, ref string
		admitted      bool
	}{
		{repo, "rc/1.2.0", true}, {repo, "rc/0.280.0", true}, {repo, "chore/release-v1.2.3", true},
		{repo, "chore/release-v1.2.3-rc.1", true}, {"fork/openrails", "rc/1.2.0", false},
		{repo, "feat/thing", false}, {repo, "release/v1.2.3", false}, {repo, "chore/release-notes", false},
		{repo, "rc/", false}, {repo, "rc/a/b", false}, {repo, "xrc/1.2.0", false},
		{repo, "rc/audit-2026-11", false}, {repo, "rc/v1.2.0", false}, {repo, "rc/1.2", false},
		{repo, "rc/01.2.0", false},
	} {
		if err := source(repo, c.headRepo, c.ref); (err == nil) != c.admitted {
			t.Errorf("%s:%s admitted %v; want %v (%v)", c.headRepo, c.ref, err == nil, c.admitted, err)
		}
	}
}

var (
	imageKey   = regexp.MustCompile(`(?m)^\s*(?:-\s+)?image:\s*(.+)$`)
	imageOpt   = regexp.MustCompile(`\bimage=(\$\{\{[^}]*\}\}|[^,\s]+)`)
	dockerUses = regexp.MustCompile(`\buses:\s*docker://(\S+)`)
	envRef     = regexp.MustCompile(`^\$\{\{\s*env\.([A-Za-z_][A-Za-z0-9_]*)\s*\}\}$`)
)

// Every image a workflow or action pulls is pinned by digest, so a moved tag
// cannot change what a job runs: image: keys, image= options (an
// ${{ env.NAME }} through NAME in the same file) and docker:// actions.
func TestEveryImageIsPinnedByDigest(t *testing.T) {
	files, _ := filepath.Glob("../../.github/workflows/*.y*ml")
	actions, _ := filepath.Glob("../../.github/actions/*/action.y*ml")
	files = append(files, actions...)
	if len(files) == 0 {
		t.Fatal("no workflows")
	}
	checked := 0
	for _, file := range files {
		raw, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		text := string(raw)
		var refs []string
		for _, re := range []*regexp.Regexp{imageKey, imageOpt, dockerUses} {
			for _, m := range re.FindAllStringSubmatch(text, -1) {
				refs = append(refs, m[1])
			}
		}
		for _, ref := range refs {
			ref, _, _ = strings.Cut(ref, "#")
			ref = strings.Trim(ref, " \t\"'")
			if m := envRef.FindStringSubmatch(ref); m != nil {
				def := regexp.MustCompile(`(?m)^\s*` + m[1] + `:\s*([^\s#]+)`).FindStringSubmatch(text)
				ref = ""
				if def != nil {
					ref = def[1]
				}
			}
			checked++
			if !strings.Contains(ref, "@sha256:") {
				t.Errorf("%s: image %q is not pinned by @sha256 digest", filepath.Base(file), ref)
			}
		}
	}
	if checked == 0 {
		t.Fatal("no image found: the patterns no longer match the workflows")
	}
}
