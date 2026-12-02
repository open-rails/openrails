//go:build integration

package critical_test

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"sync"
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

// vaultGate sits between the engine and Vault and holds the requests hold
// names until release, or until their caller gives up.
type vaultGate struct {
	mu    sync.Mutex
	held  func(*http.Request) bool
	opens chan struct{}
}

func (g *vaultGate) hold(held func(*http.Request) bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.held, g.opens = held, make(chan struct{})
}

func (g *vaultGate) release() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.held != nil {
		close(g.opens)
		g.held = nil
	}
}

// pass reports whether r goes on to Vault.
func (g *vaultGate) pass(r *http.Request) bool {
	g.mu.Lock()
	held, opens := g.held, g.opens
	g.mu.Unlock()
	if held == nil || !held(r) {
		return true
	}
	select {
	case <-opens:
		return true
	case <-r.Context().Done():
		return false
	}
}

// gateVault routes the world's Vault client through a gate.
func gateVault(t *testing.T, w *world) *vaultGate {
	t.Helper()
	gate := &vaultGate{}
	target, err := url.Parse(w.deps.Vault.Address())
	require.NoError(t, err)
	proxy := httputil.NewSingleHostReverseProxy(target)
	server := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		if gate.pass(r) {
			proxy.ServeHTTP(out, r)
		}
	}))
	t.Cleanup(server.Close)
	t.Cleanup(gate.release)
	client, err := w.deps.Vault.Clone()
	require.NoError(t, err)
	client.SetToken(w.deps.Vault.Token())
	require.NoError(t, client.SetAddress(server.URL))
	w.deps.Vault = client
	return gate
}

// timedEdit is one configuration edit as alpha's staff, with its
// Retry-After and how long it took to answer.
func timedEdit(t *testing.T, a *authorityWorld, method, path string, body any) (status int, raw []byte, retryAfter string, took time.Duration) {
	t.Helper()
	data, err := json.Marshal(body)
	require.NoError(t, err)
	request, err := http.NewRequestWithContext(t.Context(), method, a.server.URL+path, bytes.NewReader(data))
	require.NoError(t, err)
	present(a.tb, a.auth, request, a.alphaKey.Secret)
	request.Header.Set("Content-Type", "application/json")
	started := time.Now()
	response, err := (&http.Client{Timeout: 30 * time.Second}).Do(request)
	require.NoError(t, err)
	defer response.Body.Close()
	raw, err = io.ReadAll(response.Body)
	require.NoError(t, err)
	return response.StatusCode, raw, response.Header.Get("Retry-After"), time.Since(started)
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

	t.Run("OR-J06-S145/with-vault-out-of-reach-reads-answer-from-memory-and-edits-answer-503-with-retry-after-within-the-bound", func(t *testing.T) {
		var gate *vaultGate
		a, _ := newPSPWorld(t, func(w *world) { gate = gateVault(t, w) })
		before := merchantConfigState(t, a)
		refused := func(method, path string, body any) {
			t.Helper()
			status, raw, retryAfter, took := timedEdit(t, a, method, path, body)
			require.Equal(t, http.StatusServiceUnavailable, status, "%s %s: %s", method, path, raw)
			require.Contains(t, string(raw), `"code":"service_unavailable"`)
			require.Equal(t, "5", retryAfter)
			require.Less(t, took, 15*time.Second, "%s %s answers within the bound", method, path)
			started := time.Now()
			require.Equal(t, before, merchantConfigState(t, a), "reads answer from memory")
			require.Less(t, time.Since(started), time.Second)
		}

		// Vault answers nothing.
		gate.hold(func(*http.Request) bool { return true })
		refused(http.MethodPatch, "/v1/merchant/configuration", map[string]any{"display_name": "Recovered shop"})
		refused(http.MethodPost, "/v1/merchant/alert-webhooks", map[string]any{"name": "operations", "url": "https://alerts.example/hook"})
		gate.release()

		// Vault answers reads but no write.
		gate.hold(func(r *http.Request) bool { return r.Method != http.MethodGet })
		refused(http.MethodPatch, "/v1/merchant/configuration", map[string]any{"display_name": "Recovered shop"})
		gate.release()

		status, raw := a.request(t, http.MethodPatch, "/v1/merchant/configuration", a.alphaKey.Secret, map[string]any{"display_name": "Recovered shop"})
		require.Equal(t, http.StatusOK, status, string(raw))
		require.Equal(t, "Recovered shop", merchantConfigState(t, a)["display_name"])
	})
}
