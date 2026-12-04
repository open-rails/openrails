package bootstrap

import (
	"os"
	"os/exec"
	"regexp"
	"strings"
	"testing"
)

// Every merchant manifest the repository ships loads.
func TestExampleManifestsLoad(t *testing.T) {
	out, err := exec.Command("git", "ls-files", "--full-name", ":/*.yaml", ":/*.yml").Output()
	if err != nil {
		t.Fatal(err)
	}
	root, err := exec.Command("git", "rev-parse", "--show-toplevel").Output()
	if err != nil {
		t.Fatal(err)
	}
	manifest := regexp.MustCompile(`(?m)^version: 1\b[\s\S]*^merchants:`)
	var loaded int
	for _, name := range strings.Fields(string(out)) {
		raw, err := os.ReadFile(strings.TrimSpace(string(root)) + "/" + name)
		if err != nil {
			t.Fatal(err)
		}
		if !manifest.Match(raw) {
			continue
		}
		if _, err := LoadMerchantConfigManifest(raw); err != nil {
			t.Errorf("%s: %v", name, err)
		}
		loaded++
	}
	if loaded == 0 {
		t.Fatal("no merchant manifest found")
	}
}
