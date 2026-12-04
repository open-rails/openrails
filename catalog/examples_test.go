package catalog

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// Every catalog document the repository ships parses.
func TestExampleDocumentsParse(t *testing.T) {
	document := regexp.MustCompile(`(?m)^schema_version: 1\b`)
	var parsed int
	require.NoError(t, filepath.WalkDir("..", func(path string, d fs.DirEntry, err error) error {
		switch {
		case err != nil:
			return err
		case d.IsDir() && (strings.HasPrefix(d.Name(), ".") && path != ".." || d.Name() == "node_modules" || d.Name() == "testdata"):
			return filepath.SkipDir
		case d.IsDir() || !strings.HasSuffix(path, ".yaml") && !strings.HasSuffix(path, ".yml"):
			return nil
		}
		raw, err := os.ReadFile(path)
		if err != nil || !document.Match(raw) {
			return err
		}
		_, err = ParseApplicationYAML(raw)
		require.NoError(t, err, path)
		parsed++
		return nil
	}))
	require.GreaterOrEqual(t, parsed, 8, "the example catalogs")
}
