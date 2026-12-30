//go:build integration

package critical_test

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func hostCLI(t *testing.T, w *world, args ...string) string {
	t.Helper()
	output, err := hostCLIResult(t, w, args...)
	require.NoError(t, err, "trusted operator CLI: %s", output)
	return output
}

func hostCLIResult(t *testing.T, w *world, args ...string) (string, error) {
	t.Helper()
	output, err := hostCLICommand(t, w, nil, args...).CombinedOutput()
	return string(output), err
}

func standaloneCLI(t *testing.T, w *standaloneWorld, args ...string) string {
	t.Helper()
	output, err := standaloneCLIResult(t, w, args...)
	require.NoError(t, err, "trusted operator CLI: %s", output)
	return output
}

func standaloneCLIResult(t *testing.T, w *standaloneWorld, args ...string) (string, error) {
	t.Helper()
	output, err := schemaCLICommand(t, w.schema, nil, args...).CombinedOutput()
	return string(output), err
}

// standaloneCLIStdout runs the operator CLI against w's schema and returns
// stdout alone so stderr log lines never interleave with structured JSON output.
func standaloneCLIStdout(t *testing.T, w *standaloneWorld, args ...string) string {
	t.Helper()
	output, err := schemaCLICommand(t, w.schema, nil, args...).Output()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			require.NoError(t, err, "trusted operator CLI: stdout=%s stderr=%s", string(output), string(exitErr.Stderr))
		}
		require.NoError(t, err, "trusted operator CLI: stdout=%s", string(output))
	}
	return string(output)
}

// hostCLICommand is the operator CLI on w's database, its configuration
// extended by extra.
func hostCLICommand(t *testing.T, w *world, extra map[string]any, args ...string) *exec.Cmd {
	t.Helper()
	return schemaCLICommand(t, w.schema, extra, args...)
}

func schemaCLICommand(t *testing.T, schema string, extra map[string]any, args ...string) *exec.Cmd {
	t.Helper()
	binary := os.Getenv("OPENRAILS_CRITICAL_CLI_BINARY")
	require.NotEmpty(t, binary, "build server/cmd/openrails once and set OPENRAILS_CRITICAL_CLI_BINARY")
	info, err := os.Stat(binary)
	require.NoError(t, err)
	require.NotZero(t, info.Mode()&0111, "operator CLI must be executable")
	config := filepath.Join(t.TempDir(), "config.yaml")
	settings := map[string]any{"database": map[string]string{"url": os.Getenv("OPENRAILS_CRITICAL_DSN"), "schema": schema}, "public_url": "http://localhost:3053"}
	for key, value := range extra {
		settings[key] = value
	}
	data, err := json.Marshal(settings)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(config, data, 0600))
	command := exec.CommandContext(t.Context(), binary, append([]string{"--config", config}, args...)...)
	for _, item := range os.Environ() {
		if strings.HasPrefix(item, "DB_") || strings.HasPrefix(item, "DATABASE_") {
			continue
		}
		command.Env = append(command.Env, item)
	}
	return command
}
