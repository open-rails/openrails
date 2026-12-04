package catalog

import (
	"os"
	"os/exec"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// Every catalog document the repository ships parses.
func TestExampleDocumentsParse(t *testing.T) {
	out, err := exec.Command("git", "ls-files", "--full-name", ":/*.yaml", ":/*.yml").Output()
	require.NoError(t, err)
	root, err := exec.Command("git", "rev-parse", "--show-toplevel").Output()
	require.NoError(t, err)
	var parsed int
	for _, name := range strings.Fields(string(out)) {
		raw, err := os.ReadFile(strings.TrimSpace(string(root)) + "/" + name)
		require.NoError(t, err)
		if !regexp.MustCompile(`(?m)^schema_version: 1\b`).Match(raw) {
			continue
		}
		_, err = ParseApplicationYAML(raw)
		require.NoError(t, err, name)
		parsed++
	}
	require.GreaterOrEqual(t, parsed, 8, "the example catalogs")
}
