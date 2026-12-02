//go:build integration

package critical_test

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/merchantdocs"
	"github.com/stretchr/testify/require"
)

// merchantConfigState is GET /v1/merchant/configuration as alpha's staff
// read it.
func merchantConfigState(t *testing.T, a *authorityWorld) map[string]any {
	t.Helper()
	status, raw := a.request(t, http.MethodGet, "/v1/merchant/configuration", a.alphaKey.Secret, nil)
	require.Equal(t, http.StatusOK, status, string(raw))
	var state map[string]any
	require.NoError(t, json.Unmarshal(raw, &state))
	return state
}

// vaultCLISettings points the operator CLI at the world's Vault.
func vaultCLISettings(a *authorityWorld) map[string]any {
	return map[string]any{"vault": map[string]any{"address": a.deps.Vault.Address(), "token": a.deps.Vault.Token(), "kv_mount": a.cfg.Vault.KVMount}}
}

func TestMerchantConfigEdits(t *testing.T) {
	t.Run("OR-J06-S143/day-settings-past-3650-days-are-refused-and-3650-is-accepted", func(t *testing.T) {
		a, _ := newPSPWorld(t)
		for _, tc := range []struct {
			field   string
			invalid int
		}{
			{"arrears_grace_days", 3651},
			// Days past a time.Duration's range would wrap negative.
			{"reprice_notice_window_days", 200_000},
			{"delinquency_grace_days", 3651},
		} {
			patch := func(days int) map[string]any {
				if tc.field == "delinquency_grace_days" {
					return map[string]any{"billing_policies": []any{map[string]any{"name": "day-policy", tc.field: days}}}
				}
				return map[string]any{tc.field: days}
			}
			before := merchantConfigState(t, a)
			status, raw := a.request(t, http.MethodPatch, "/v1/merchant/configuration", a.alphaKey.Secret, patch(tc.invalid))
			require.Equal(t, http.StatusBadRequest, status, "%s=%d: %s", tc.field, tc.invalid, raw)
			require.Contains(t, string(raw), `"code":"invalid_param"`)
			require.Contains(t, string(raw), tc.field)
			require.Equal(t, before, merchantConfigState(t, a), "a refused edit changes nothing")

			status, raw = a.request(t, http.MethodPatch, "/v1/merchant/configuration", a.alphaKey.Secret, patch(3650))
			require.Equal(t, http.StatusOK, status, "%s=3650: %s", tc.field, raw)
			require.Contains(t, string(raw), `"`+tc.field+`":3650`)
		}
	})

	t.Run("OR-J06-S144/a-local-cli-configuration-write-is-the-clis-and-a-running-engine-serves-it-at-once", func(t *testing.T) {
		a, _ := newPSPWorld(t)
		started := time.Now()
		merchantConfigState(t, a)
		patch := filepath.Join(t.TempDir(), "patch.yaml")
		require.NoError(t, os.WriteFile(patch, []byte("display_name: CLI shop\n"), 0o600))
		output, err := hostCLICommand(t, a.world, vaultCLISettings(a), "apply-merchant-config", "--merchant", "alpha", "-f", patch).CombinedOutput()
		require.NoError(t, err, "%s", output)
		require.Eventually(t, func() bool {
			return merchantConfigState(t, a)["display_name"] == "CLI shop"
		}, 5*time.Second, 20*time.Millisecond)
		// Inside Recheck the engine never reloads alpha by itself: only the
		// CLI's announcement does.
		require.Less(t, time.Since(started), merchantdocs.Recheck)

		var written []billing.LogEntry
		for _, e := range historyOf(t, a.alphaRemote, billing.LogListParams{ObjectType: billing.LogObjectMerchant, ObjectID: a.alpha.MerchantID().String()}) {
			var sides map[string]any
			if raw, ok := changeOf(t, e).Fields["display_name"]; ok {
				require.NoError(t, json.Unmarshal(raw, &sides))
			}
			if sides["after"] == "CLI shop" {
				written = append(written, e)
			}
		}
		require.Len(t, written, 1, "the write is recorded once, by the CLI, not again by the engine's reload")
		require.Equal(t, billing.LogSourceCLI, written[0].Source)
		require.NotEqual(t, billing.LogActorVault, written[0].Actor)
	})
}
