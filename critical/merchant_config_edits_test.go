//go:build integration

package critical_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
	internalengine "github.com/open-rails/openrails/internal/engine"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/merchantdocs"
	"github.com/stretchr/testify/require"
)

// readMerchantConfig is GET /v1/configuration as alpha's staff
// read it.
func readMerchantConfig(ctx context.Context, a *authorityWorld) (map[string]any, error) {
	status, raw, err := a.do(ctx, http.MethodGet, "/v1/configuration", a.alphaKey.Secret, nil)
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK {
		return nil, fmt.Errorf("%d: %s", status, raw)
	}
	var state map[string]any
	return state, json.Unmarshal(raw, &state)
}

func merchantConfigState(t *testing.T, a *authorityWorld) map[string]any {
	t.Helper()
	state, err := readMerchantConfig(t.Context(), a)
	require.NoError(t, err)
	return state
}

// eventuallyServed waits until alpha serves a configuration ok accepts.
func eventuallyServed(t *testing.T, a *authorityWorld, ok func(map[string]any) bool, msg string) {
	t.Helper()
	eventually(t, func() bool {
		state, err := readMerchantConfig(t.Context(), a)
		return err == nil && ok(state)
	}, 5*time.Second, 20*time.Millisecond, msg)
}

// refusedDocuments are alpha's documents an open not-served incident names.
func refusedDocuments(ctx context.Context, a *authorityWorld) ([]string, error) {
	page, err := invoke[*billing.ListPage[billing.Incident]](ctx, a.alphaRemote, "ListIncidents", billing.IncidentListParams{Type: incidents.ConfigInvalid, PageRequest: billing.PageRequest{Limit: 100}})
	if err != nil {
		return nil, err
	}
	var names []string
	for _, f := range page.Items {
		if name, ok := strings.CutPrefix(f.Subject, merchantdocs.RefusedDocument); ok && f.NeedsPerson {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	return names, nil
}

// eventuallyRefused waits until exactly want are reported not served.
func eventuallyRefused(t *testing.T, a *authorityWorld, want ...string) {
	t.Helper()
	slices.Sort(want)
	eventually(t, func() bool {
		names, err := refusedDocuments(t.Context(), a)
		return err == nil && slices.Equal(names, want)
	}, 10*time.Second, 50*time.Millisecond, "documents reported not served: %v", want)
}

// vaultDocPath is alpha's document name in the world's KV mount, under its
// data or metadata.
func vaultDocPath(a *authorityWorld, kind, name string) string {
	return a.cfg.Vault.KVMount + "/" + kind + "/openrails/merchants/" + a.alpha.MerchantID().UUID().String() + "/" + name
}

// writeVaultDoc writes alpha's document name in Vault directly, as an
// operator would, announces it as an edit through OpenRails would be, and
// returns its version.
func writeVaultDoc(t *testing.T, a *authorityWorld, name string, data map[string]any) int64 {
	t.Helper()
	written, err := a.deps.Vault.Logical().WriteWithContext(t.Context(), vaultDocPath(a, "data", name), map[string]any{"data": data})
	require.NoError(t, err)
	version, err := written.Data["version"].(json.Number).Int64()
	require.NoError(t, err)
	announceReload(t, a)
	return version
}

// editVaultDoc rewrites alpha's document name in Vault directly with edit,
// announces it, and returns its version. Something has written it: OpenRails
// writes none until a configuration edit (servedMerchantDoc).
func editVaultDoc(t *testing.T, a *authorityWorld, name string, edit func(map[string]any)) int64 {
	t.Helper()
	held, err := a.deps.Vault.Logical().ReadWithContext(t.Context(), vaultDocPath(a, "data", name))
	require.NoError(t, err)
	require.NotNil(t, held, "alpha's %s document is not in Vault", name)
	data := held.Data["data"].(map[string]any)
	edit(data)
	return writeVaultDoc(t, a, name, data)
}

// servedMerchantDoc has OpenRails write alpha's merchant document to Vault
// with a configuration edit, which then serves.
func servedMerchantDoc(t *testing.T, a *authorityWorld) {
	t.Helper()
	status, raw := a.request(t, http.MethodPatch, "/v1/configuration", a.alphaKey.Secret, map[string]any{"display_name": "Alpha"})
	require.Equal(t, http.StatusOK, status, string(raw))
}

// vaultVersion is the newest version Vault holds of alpha's document name.
func vaultVersion(t *testing.T, a *authorityWorld, name string) int64 {
	t.Helper()
	held, err := a.deps.Vault.Logical().ReadWithContext(t.Context(), vaultDocPath(a, "data", name))
	require.NoError(t, err)
	version, err := held.Data["metadata"].(map[string]any)["version"].(json.Number).Int64()
	require.NoError(t, err)
	return version
}

// announceReload has the engine reload alpha now.
func announceReload(t *testing.T, a *authorityWorld) {
	t.Helper()
	_, err := a.pool.Exec(t.Context(), "SELECT pg_notify($1, $2)", merchantdocs.Channel(a.schema), a.alpha.MerchantID().UUID().String())
	require.NoError(t, err)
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
	fault func(http.ResponseWriter, *http.Request, http.Handler) bool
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

func (g *vaultGate) intercept(fault func(http.ResponseWriter, *http.Request, http.Handler) bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.fault = fault
}

func (g *vaultGate) failReadsAfterWrite(name string) *atomic.Int32 {
	writes := new(atomic.Int32)
	g.intercept(func(out http.ResponseWriter, r *http.Request, _ http.Handler) bool {
		if r.Method == http.MethodPut && strings.HasSuffix(r.URL.Path, "/"+name) {
			writes.Add(1)
		}
		if r.Method == http.MethodGet && writes.Load() > 0 {
			http.Error(out, "readback unavailable", http.StatusServiceUnavailable)
			return true
		}
		return false
	})
	return writes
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
		if !gate.pass(r) {
			return
		}
		gate.mu.Lock()
		fault := gate.fault
		gate.mu.Unlock()
		if fault == nil || !fault(out, r, proxy) {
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

// configurationActions are the states of alpha's configuration actions, in
// the order they were admitted: a scenario compares what its own edits add,
// whatever its world's setup admitted.
func configurationActions(t *testing.T, a *authorityWorld) []string {
	t.Helper()
	rows, err := a.pool.Query(t.Context(), "SELECT state FROM "+pgx.Identifier{a.schema, "destructive_actions"}.Sanitize()+
		" WHERE merchant_id = $1 AND kind = 'configuration_change' ORDER BY admission_sequence", a.alpha.MerchantID().UUID())
	require.NoError(t, err)
	states, err := pgx.CollectRows(rows, pgx.RowTo[string])
	require.NoError(t, err)
	return states
}

func TestMerchantConfigEdits(t *testing.T) {
	t.Run("OR-J06-S143/day-settings-past-3650-days-are-refused-and-3650-is-accepted", func(t *testing.T) {
		a, _ := newPSPWorld(t)
		for _, tc := range []struct {
			field   string
			invalid int
		}{
			// Days past a time.Duration's range would wrap negative.
			{"reprice_notice_window_days", 200_000},
			{"delinquency_grace_days", 3651},
		} {
			patch := func(days int) map[string]any {
				if tc.field == "delinquency_grace_days" {
					return map[string]any{"usage_billing": map[string]any{"billing_day": 1, "currencies": []any{
						map[string]any{"currency": "USD", "credit_limit": "0", tc.field: days}}}}
				}
				return map[string]any{tc.field: days}
			}
			before := merchantConfigState(t, a)
			status, raw := a.request(t, http.MethodPatch, "/v1/configuration", a.alphaKey.Secret, patch(tc.invalid))
			require.Equal(t, http.StatusBadRequest, status, "%s=%d: %s", tc.field, tc.invalid, raw)
			require.Contains(t, string(raw), `"code":"invalid_param"`)
			require.Contains(t, string(raw), tc.field)
			require.Equal(t, before, merchantConfigState(t, a), "a refused edit changes nothing")

			status, raw = a.request(t, http.MethodPatch, "/v1/configuration", a.alphaKey.Secret, patch(3650))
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
		output, err := hostCLICommand(t, a.world, vaultCLISettings(a), "apply-merchant-config", "--merchant", "alpha:test", "-f", patch).CombinedOutput()
		require.NoError(t, err, "%s", output)
		eventuallyServed(t, a, func(state map[string]any) bool { return state["display_name"] == "CLI shop" }, "the running engine serves the CLI's write")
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

	t.Run("OR-J06-S156/a-cli-configuration-file-with-a-misspelled-field-is-refused-naming-it-and-applies-nothing", func(t *testing.T) {
		a, _ := newPSPWorld(t)
		before := merchantConfigState(t, a)
		patch := filepath.Join(t.TempDir(), "patch.yaml")
		require.NoError(t, os.WriteFile(patch, []byte("display_nam: Misspelled shop\n"), 0o600))
		output, err := hostCLICommand(t, a.world, vaultCLISettings(a), "apply-merchant-config", "--merchant", "alpha:test", "-f", patch).CombinedOutput()
		require.Error(t, err, "an operator's file with a typo is refused: %s", output)
		require.Contains(t, string(output), `unknown field "display_nam"`)
		require.Contains(t, string(output), `did you mean "display_name"`)
		require.Equal(t, before, merchantConfigState(t, a), "nothing applied")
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
		refused(http.MethodPatch, "/v1/configuration", map[string]any{"display_name": "Recovered shop"})
		gate.release()

		// Vault answers reads but no write.
		gate.hold(func(r *http.Request) bool { return r.Method != http.MethodGet })
		refused(http.MethodPatch, "/v1/configuration", map[string]any{"display_name": "Recovered shop"})
		gate.release()

		status, raw := a.request(t, http.MethodPatch, "/v1/configuration", a.alphaKey.Secret, map[string]any{"display_name": "Recovered shop"})
		require.Equal(t, http.StatusOK, status, string(raw))
		require.Equal(t, "Recovered shop", merchantConfigState(t, a)["display_name"])
	})

	t.Run("OR-J06-S146/a-new-vault-document-that-does-not-decode-is-reported-until-fixed-or-deleted", func(t *testing.T) {
		a, _ := newPSPWorld(t)
		psp, err := invoke[*billing.PSP](t.Context(), a.alphaRemote, "CreatePSP", pspInput())
		require.NoError(t, err)
		served := func() {
			t.Helper()
			psps, err := invoke[*billing.ListPage[billing.PSP]](t.Context(), a.alphaRemote, "ListPSPs", billing.PSPListParams{})
			require.NoError(t, err)
			require.Len(t, psps.Items, 1)
			require.Equal(t, psp.ID, psps.Items[0].ID)
		}

		// Each gives a field a value of the wrong type, so neither decodes;
		// no served revision changes.
		writeVaultDoc(t, a, "psps/newpsp", map[string]any{"rail": "stripe", "environment": "test", "account_id": "acct_new", "archived": "maybe", "secrets": map[string]any{"secret_key": "sk_test_new"}})
		writeVaultDoc(t, a, "messages", map[string]any{"events": map[string]any{"subscription_renewed": map[string]any{"enabled": "yes"}}})
		eventuallyRefused(t, a, "messages", "psps/newpsp")
		served()

		writeVaultDoc(t, a, "messages", map[string]any{"events": map[string]any{"subscription_renewed": map[string]any{"enabled": true}}})
		eventuallyRefused(t, a, "psps/newpsp")

		_, err = a.deps.Vault.Logical().DeleteWithContext(t.Context(), vaultDocPath(a, "metadata", "psps/newpsp"))
		require.NoError(t, err)
		announceReload(t, a)
		eventuallyRefused(t, a)
		served()
	})

	t.Run("OR-J06-S147/a-refused-merchant-document-is-replaced-only-by-an-edit-naming-its-revision", func(t *testing.T) {
		a, _ := newPSPWorld(t)
		status, raw := a.request(t, http.MethodPatch, "/v1/configuration", a.alphaKey.Secret, map[string]any{"billing_period_boundary": "calendar_month"})
		require.Equal(t, http.StatusOK, status, string(raw))

		for _, bad := range []struct {
			name string
			edit func(map[string]any)
		}{
			{"fails-its-checks", func(doc map[string]any) { doc["billing_period_boundary"] = "broken" }},
			{"does-not-decode", func(doc map[string]any) { doc["billing_period_boundary"] = 5 }},
		} {
			served := merchantConfigState(t, a)
			require.Nil(t, served["refused_revision"], bad.name)
			refused := editVaultDoc(t, a, "merchant", bad.edit)
			eventuallyServed(t, a, func(state map[string]any) bool { return state["refused_revision"] == float64(refused) }, bad.name+": the refused revision is named")
			state := merchantConfigState(t, a)
			require.Equal(t, served["revision"], state["revision"], "%s: the served revision keeps serving", bad.name)
			require.Equal(t, "calendar_month", state["billing_period_boundary"], bad.name)
			eventuallyRefused(t, a, "merchant")

			// An edit merged into the served revision, or naming it, never
			// replaces the operator's newer one.
			for _, edit := range []struct {
				method, path string
				body         map[string]any
			}{
				{http.MethodPatch, "/v1/configuration", map[string]any{"display_name": "Merged"}},
				{http.MethodPatch, "/v1/configuration", map[string]any{"expected_revision": served["revision"], "display_name": "Stale"}},
			} {
				status, raw := a.request(t, edit.method, edit.path, a.alphaKey.Secret, edit.body)
				require.Equal(t, http.StatusConflict, status, "%s: %s %s: %s", bad.name, edit.method, edit.path, raw)
				require.Contains(t, string(raw), `"code":"revision_mismatch"`)
				require.Contains(t, string(raw), fmt.Sprintf(`"refused_revision":%d`, refused))
			}
			require.Equal(t, refused, vaultVersion(t, a, "merchant"), "%s: the refused revision is still the newest", bad.name)

			status, raw := a.request(t, http.MethodPatch, "/v1/configuration", a.alphaKey.Secret, map[string]any{"expected_revision": refused, "display_name": "Replaced " + bad.name})
			require.Equal(t, http.StatusOK, status, "%s: %s", bad.name, raw)
			var replaced map[string]any
			require.NoError(t, json.Unmarshal(raw, &replaced))
			require.Equal(t, float64(refused+1), replaced["revision"], bad.name)
			require.Nil(t, replaced["refused_revision"], bad.name)
			require.Equal(t, "calendar_month", replaced["billing_period_boundary"], "%s: the served document is what replaces it", bad.name)
			require.Equal(t, "Replaced "+bad.name, replaced["display_name"])
			eventuallyRefused(t, a)
		}
		for _, e := range historyOf(t, a.alphaRemote, billing.LogListParams{ObjectType: billing.LogObjectMerchant, ObjectID: a.alpha.MerchantID().String()}) {
			require.NotEqual(t, billing.LogActionDelete, e.Action, "a document that does not decode was never deleted")
		}
	})

	t.Run("OR-J06-S155/a-document-with-an-unknown-field-and-a-retired-key-loads-without-them-and-names-each", func(t *testing.T) {
		logs := &capturedLogs{}
		a, _ := newPSPWorld(t, func(w *world) { w.deps.Logger = slog.New(slog.NewJSONHandler(logs, nil)) })
		psp, err := invoke[*billing.PSP](t.Context(), a.alphaRemote, "CreatePSP", pspInput())
		require.NoError(t, err)
		status, raw := a.request(t, http.MethodPatch, "/v1/configuration", a.alphaKey.Secret, map[string]any{"billing_period_boundary": "calendar_month"})
		require.Equal(t, http.StatusOK, status, string(raw))
		ignored := func() map[string]billing.Incident {
			t.Helper()
			out := map[string]billing.Incident{}
			for _, f := range incidentsOf(t, a.alphaRemote, incidents.ConfigInvalid, merchantdocs.IgnoredField, "") {
				out[strings.TrimPrefix(f.Subject, merchantdocs.IgnoredField)] = f
			}
			return out
		}

		// Stale unknown fields on the merchant and its PSP, none a near miss
		// or removed key: each document loads without them.
		editVaultDoc(t, a, "merchant", func(doc map[string]any) { doc["monthly_floor"] = "5000000" })
		editVaultDoc(t, a, "psps/stripe", func(doc map[string]any) { doc["legacy_note"] = "set by the old importer" })
		want := []string{"merchant: monthly_floor", "psps/stripe: legacy_note"}
		eventually(t, func() bool { return slices.Equal(slices.Sorted(maps.Keys(ignored())), want) }, 10*time.Second, 50*time.Millisecond, "each ignored field is named")
		eventuallyRefused(t, a)
		require.Equal(t, "calendar_month", merchantConfigState(t, a)["billing_period_boundary"], "the rest of the merchant document serves")
		psps, err := invoke[*billing.ListPage[billing.PSP]](t.Context(), a.alphaRemote, "ListPSPs", billing.PSPListParams{})
		require.NoError(t, err)
		require.Len(t, psps.Items, 1)
		require.Equal(t, psp.ID, psps.Items[0].ID, "the PSP serves")
		require.Equal(t, "pk_test_critical", psps.Items[0].PublishableKey, "the rest of the PSP document serves")
		require.True(t, psps.Items[0].Credentials["secret_key"].Configured)
		eventually(t, func() bool {
			text := logs.text()
			return strings.Contains(text, "ignoring a field OpenRails does not read") && strings.Contains(text, "merchant: monthly_floor") && strings.Contains(text, "psps/stripe: legacy_note")
		}, 10*time.Second, 50*time.Millisecond, "a warning names each field")

		// Removing them resolves the incidents.
		editVaultDoc(t, a, "merchant", func(doc map[string]any) { delete(doc, "monthly_floor") })
		editVaultDoc(t, a, "psps/stripe", func(doc map[string]any) { delete(doc, "legacy_note") })
		eventually(t, func() bool { return len(ignored()) == 0 }, 10*time.Second, 50*time.Millisecond, "the incidents resolve")

		// A removed key refuses the document loudly and keeps the previous revision serving.
		editVaultDoc(t, a, "merchant", func(doc map[string]any) {
			doc["billing_period_boundary"] = "anniversary"
			doc["charge_psps"] = []any{"stripe"}
		})
		eventuallyRefused(t, a, "merchant")
		var refusedAction string
		for _, f := range incidentsOf(t, a.alphaRemote, incidents.ConfigInvalid, merchantdocs.RefusedDocument, "") {
			if f.Subject == merchantdocs.RefusedDocument+"merchant" && f.Action != nil {
				refusedAction = *f.Action
			}
		}
		require.Contains(t, refusedAction, "takes_new_payments", "a removed key names what replaced it")
		require.Equal(t, "calendar_month", merchantConfigState(t, a)["billing_period_boundary"], "the previous revision serves")
	})

	t.Run("OR-J06-S158/a-document-with-a-field-that-looks-like-a-typo-is-refused-and-its-previous-revision-serves", func(t *testing.T) {
		a, _ := newPSPWorld(t)
		psp, err := invoke[*billing.PSP](t.Context(), a.alphaRemote, "CreatePSP", pspInput())
		require.NoError(t, err)
		status, raw := a.request(t, http.MethodPatch, "/v1/configuration", a.alphaKey.Secret, map[string]any{"billing_period_boundary": "calendar_month"})
		require.Equal(t, http.StatusOK, status, string(raw))
		notServed := func(name string) billing.Incident {
			t.Helper()
			for _, f := range incidentsOf(t, a.alphaRemote, incidents.ConfigInvalid, merchantdocs.RefusedDocument, "") {
				if f.Subject == merchantdocs.RefusedDocument+name {
					return f
				}
			}
			t.Fatalf("no not-served incident for %s", name)
			return billing.Incident{}
		}

		// The PSP takes new payments (CreatePSP starts it off); an operator
		// meant to stop them, misspelled.
		on, err := invoke[*billing.PSP](t.Context(), a.alphaRemote, "UpdatePSP", psp.ID, billing.UpdatePSPParams{TakesNewPayments: ptr(true)})
		require.NoError(t, err)
		require.True(t, on.TakesNewPayments)
		served := on.Revision
		editVaultDoc(t, a, "psps/stripe", func(doc map[string]any) { doc["takes_new_payment"] = false })
		eventuallyRefused(t, a, "psps/stripe")
		incident := notServed("psps/stripe")
		require.Equal(t, "high", incident.Severity)
		require.Contains(t, *incident.Action, `did you mean "takes_new_payments"`)
		psps, err := invoke[*billing.ListPage[billing.PSP]](t.Context(), a.alphaRemote, "ListPSPs", billing.PSPListParams{})
		require.NoError(t, err)
		require.Len(t, psps.Items, 1)
		require.Equal(t, psp.ID, psps.Items[0].ID)
		require.Equal(t, served, psps.Items[0].Revision, "the previous revision serves")
		require.True(t, psps.Items[0].TakesNewPayments, "never one guessed from a typo")

		// A routing rule whose only condition is a field OpenRails does not
		// read would route every purchase: the merchant document is refused.
		editVaultDoc(t, a, "merchant", func(doc map[string]any) {
			doc["billing_period_boundary"] = "anniversary"
			doc["psp_routing"] = []any{map[string]any{"match": map[string]any{"region": "eu"}, "prefer": []any{"stripe"}}}
		})
		eventually(t, func() bool {
			names, err := refusedDocuments(t.Context(), a)
			return err == nil && slices.Contains(names, "merchant")
		}, 10*time.Second, 50*time.Millisecond)
		require.Contains(t, *notServed("merchant").Action, "psp_routing[0].match empty")
		require.Equal(t, "calendar_month", merchantConfigState(t, a)["billing_period_boundary"], "the merchant's previous revision serves")
	})
	t.Run("OR-J06-S152/a-saved-configuration-edit-returns-its-revision-while-reload-is-unavailable", func(t *testing.T) {
		t.Run("merchant", func(t *testing.T) {
			var gate *vaultGate
			a, _ := newPSPWorld(t, func(w *world) { gate = gateVault(t, w) })
			before := merchantConfigState(t, a)
			spent := configurationActions(t, a)
			var wrote atomic.Bool
			gate.hold(func(r *http.Request) bool {
				if r.Method != http.MethodGet {
					wrote.Store(true)
					return false
				}
				return wrote.Load()
			})
			defer gate.release()
			status, raw, retryAfter, _ := timedEdit(t, a, http.MethodPatch, "/v1/configuration", map[string]any{"billing_period_boundary": "calendar_month"})
			require.Equal(t, http.StatusOK, status, string(raw))
			require.Empty(t, retryAfter)
			require.Contains(t, string(raw), `"application_status":"pending"`)
			var saved billing.MerchantConfigurationState
			require.NoError(t, json.Unmarshal(raw, &saved))
			require.Equal(t, int64(before["revision"].(float64))+1, saved.Revision)
			gate.release()

			require.Equal(t, saved.Revision, vaultVersion(t, a, "merchant"))
			held, err := a.deps.Vault.Logical().ReadWithContext(t.Context(), vaultDocPath(a, "data", "merchant"))
			require.NoError(t, err)
			require.Equal(t, "calendar_month", held.Data["data"].(map[string]any)["billing_period_boundary"])
			require.Equal(t, append(spent, "succeeded"), configurationActions(t, a), "the write spent one action, which the window ended")
			eventuallyServed(t, a, func(state map[string]any) bool {
				return state["revision"] == float64(saved.Revision) && state["billing_period_boundary"] == "calendar_month"
			}, "the refresh serves the saved configuration after Vault reads resume")
		})
		t.Run("providers", func(t *testing.T) {
			var gate *vaultGate
			a := newGatedNMIConfigWorld(t, &gate)
			psp := takingPSP(t, a.alphaRemote, nmiAccount("receipt", "critical-gateway-receipt"))
			for _, tc := range []struct {
				method, path, doc string
				revision          int64
				body              map[string]any
			}{
				{http.MethodPatch, "/v1/psps/" + psp.ID.String(), "psps/receipt", psp.Revision,
					map[string]any{"expected_revision": psp.Revision, "takes_new_payments": false}},
				{http.MethodPut, "/v1/tax-providers/receipt", "tax_providers/receipt", 0,
					map[string]any{"expected_revision": 0, "kind": "http", "environment": "test",
						"settings": map[string]any{"endpoint_url": "https://tax.example"}, "credentials": map[string]any{"api_key": "tax-test-key"}}},
				{http.MethodPut, "/v1/shipping-providers/receipt", "shipping_providers/receipt", 0,
					map[string]any{"expected_revision": 0, "kind": "easypost", "environment": "test",
						"credentials": map[string]any{"api_key": "EZTK-test-key"}}},
			} {
				writes := gate.failReadsAfterWrite(tc.doc)
				spent := configurationActions(t, a)
				status, raw := a.request(t, tc.method, tc.path, a.alphaKey.Secret, tc.body)
				gate.intercept(nil)
				require.Equal(t, http.StatusOK, status, string(raw))
				require.Contains(t, string(raw), `"application_status":"pending"`)
				var saved struct{ Revision int64 }
				require.NoError(t, json.Unmarshal(raw, &saved))
				require.Equal(t, tc.revision+1, saved.Revision)
				require.Equal(t, saved.Revision, vaultVersion(t, a, tc.doc))
				require.EqualValues(t, 1, writes.Load())
				require.Equal(t, append(spent, "succeeded"), configurationActions(t, a))
				announceReload(t, a)
				rt := internalengine.Graph(a.engine).Runtime
				eventually(t, func() bool {
					set, err := rt.MerchantConfig.Get(t.Context(), a.alpha.MerchantID())
					return err == nil && set.Revisions()[tc.doc] == saved.Revision
				}, 5*time.Second, 20*time.Millisecond)
			}
		})
		t.Run("messages", func(t *testing.T) {
			var gate *vaultGate
			a, _ := newPSPWorld(t, func(w *world) { gate = gateVault(t, w) })
			rt := internalengine.Graph(a.engine).Runtime
			gate.failReadsAfterWrite("messages")
			ctx := merchantdocs.WithAutonomousWrites(t.Context(), "startup_configuration")
			saved, err := rt.MerchantConfig.PutMessages(ctx, a.alpha.MerchantID(), billing.MessageSettings{}, 0)
			gate.intercept(nil)
			require.NoError(t, err)
			require.EqualValues(t, 1, saved.Revision)
			require.Equal(t, billing.ConfigurationPending, saved.Status)
			require.Equal(t, saved.Revision, vaultVersion(t, a, "messages"))
			announceReload(t, a)
			eventually(t, func() bool {
				set, err := rt.MerchantConfig.Get(t.Context(), a.alpha.MerchantID())
				return err == nil && set.HasMessages && set.Messages.Revision == saved.Revision
			}, 5*time.Second, 20*time.Millisecond)
		})
		t.Run("admission finish fails", func(t *testing.T) {
			a, _ := newPSPWorld(t)
			servedMerchantDoc(t, a)
			rt := internalengine.Graph(a.engine).Runtime
			table := pgx.Identifier{a.schema, "destructive_actions"}.Sanitize()
			_, err := a.pool.Exec(t.Context(), "ALTER TABLE "+table+" ADD CONSTRAINT test_finish CHECK (state <> 'succeeded') NOT VALID")
			require.NoError(t, err)
			spent := configurationActions(t, a)
			before := vaultVersion(t, a, "merchant")
			status, raw := a.request(t, http.MethodPatch, "/v1/configuration", a.alphaKey.Secret,
				map[string]any{"reprice_notice_window_days": 31})
			require.Equal(t, http.StatusOK, status, string(raw))
			require.Contains(t, string(raw), `"application_status":"applied"`)
			require.Equal(t, before+1, vaultVersion(t, a, "merchant"))
			require.Equal(t, append(spent, "started"), configurationActions(t, a))
			_, err = a.pool.Exec(t.Context(), "ALTER TABLE "+table+" DROP CONSTRAINT test_finish")
			require.NoError(t, err)
			rt.MerchantConfig.Invalidate(a.alpha.MerchantID())
			status, raw = a.request(t, http.MethodPatch, "/v1/configuration", a.alphaKey.Secret,
				map[string]any{"reprice_notice_window_days": 31})
			require.Equal(t, http.StatusOK, status, string(raw))
			require.Equal(t, before+1, vaultVersion(t, a, "merchant"))
			require.Equal(t, append(spent, "succeeded"), configurationActions(t, a))
		})
		t.Run("response enrichment fails", func(t *testing.T) {
			a, _ := newPSPWorld(t)
			servedMerchantDoc(t, a)
			rt := internalengine.Graph(a.engine).Runtime
			table := pgx.Identifier{a.schema, "merchants"}.Sanitize()
			altered := make(chan error, 1)
			rt.MerchantConfig.SetAnnounce(func(ctx context.Context, _ billing.MerchantID) error {
				_, err := a.pool.Exec(ctx, "ALTER TABLE "+table+" RENAME COLUMN paired_merchant_id TO hidden_pair")
				altered <- err
				return err
			})
			before := vaultVersion(t, a, "merchant")
			status, raw := a.request(t, http.MethodPatch, "/v1/configuration", a.alphaKey.Secret,
				map[string]any{"display_name": "Saved Alpha"})
			require.NoError(t, <-altered)
			_, err := a.pool.Exec(t.Context(), "ALTER TABLE "+table+" RENAME COLUMN hidden_pair TO paired_merchant_id")
			require.NoError(t, err)
			require.Equal(t, http.StatusOK, status, string(raw))
			require.Contains(t, string(raw), `"application_status":"applied"`)
			require.Contains(t, string(raw), `"display_name":"Saved Alpha"`)
			require.Equal(t, before+1, vaultVersion(t, a, "merchant"))
		})
	})

	t.Run("OR-J06-S153/concurrent-edits-without-a-revision-each-merge-over-the-last", func(t *testing.T) {
		a, _ := newPSPWorld(t)
		before := merchantConfigState(t, a)
		profile := map[string]any{
			"logo_url":             "https://alpha.example/logo.png",
			"support_url":          "https://alpha.example/support",
			"subscribe_url":        "https://alpha.example/subscribe",
			"billing_url":          "https://alpha.example/billing",
			"terms_url":            "https://alpha.example/terms",
			"privacy_url":          "https://alpha.example/privacy",
			"statement_descriptor": "ALPHA SHOP",
			"from_email":           "billing@alpha.example",
		}
		patches := []map[string]any{
			{"display_name": "Alpha Shop"},
			{"billing_period_boundary": "calendar_month"},
		}
		for field, value := range profile {
			patches = append(patches, map[string]any{"profile": map[string]any{field: value}})
		}
		results := make([]struct {
			status int
			raw    []byte
			err    error
		}, len(patches))
		start := make(chan struct{})
		ctx := t.Context()
		var wg sync.WaitGroup
		for i, patch := range patches {
			wg.Go(func() {
				<-start
				results[i].status, results[i].raw, results[i].err = a.do(ctx, http.MethodPatch, "/v1/configuration", a.alphaKey.Secret, patch)
			})
		}
		close(start)
		wg.Wait()
		for _, result := range results {
			require.NoError(t, result.err)
			require.Equal(t, http.StatusOK, result.status, string(result.raw))
		}
		state := merchantConfigState(t, a)
		require.Equal(t, "Alpha Shop", state["display_name"])
		require.Equal(t, "calendar_month", state["billing_period_boundary"])
		require.Equal(t, profile, state["profile"])

		status, raw := a.request(t, http.MethodPatch, "/v1/configuration", a.alphaKey.Secret, map[string]any{"expected_revision": before["revision"], "display_name": "Stale"})
		require.Equal(t, http.StatusConflict, status, string(raw))
		require.Contains(t, string(raw), `"code":"revision_mismatch"`)

		t.Run("a referenced failover PSP cannot be deleted", func(t *testing.T) {
			var gate *vaultGate
			a, _ := newPSPWorld(t, func(w *world) { gate = gateVault(t, w) })
			psp := takingPSP(t, a.alphaRemote, pspInput())
			pspPath := "/v1/psps/" + psp.ID.String()
			setFailover := func(settings billing.PaymentFailoverSettings) {
				t.Helper()
				status, raw := a.request(t, http.MethodPatch, "/v1/configuration", a.alphaKey.Secret,
					map[string]any{"expected_revision": merchantConfigState(t, a)["revision"], "payment_failover": settings})
				require.Equal(t, http.StatusOK, status, string(raw))
			}
			refuseDelete := func(reference string) {
				t.Helper()
				status, raw := a.request(t, http.MethodDelete, pspPath, a.alphaKey.Secret, nil)
				require.Equal(t, http.StatusConflict, status, string(raw))
				require.Contains(t, string(raw), `"code":"resource_conflict"`)
				require.Contains(t, string(raw), reference)
				require.Equal(t, psp.Revision, vaultVersion(t, a, "psps/"+psp.Key))
				require.Contains(t, merchantConfigState(t, a), "payment_failover")
			}
			patch := map[string]any{"expected_revision": merchantConfigState(t, a)["revision"],
				"payment_failover": billing.PaymentFailoverSettings{Enabled: true, FailoverPSPKeys: []string{psp.Key}}}
			atVault := make(chan struct{})
			gate.hold(func(r *http.Request) bool {
				if r.Method != http.MethodPut || !strings.HasSuffix(r.URL.Path, "/merchant") {
					return false
				}
				close(atVault)
				return true
			})
			defer gate.release()
			type reply struct {
				status int
				raw    []byte
				err    error
			}
			call := func(method, path string, body any) <-chan reply {
				done := make(chan reply, 1)
				go func() {
					status, raw, err := a.do(t.Context(), method, path, a.alphaKey.Secret, body)
					done <- reply{status, raw, err}
				}()
				return done
			}
			edit := call(http.MethodPatch, "/v1/configuration", patch)
			select {
			case <-atVault:
			case <-time.After(5 * time.Second):
				t.Fatal("the failover edit did not reach its Vault write")
			}
			deletion := call(http.MethodDelete, pspPath, nil)
			lock := "openrails:merchant-configuration:" + a.schema + ":" + a.alpha.MerchantID().String()
			eventually(t, func() bool {
				select {
				case result := <-deletion:
					t.Fatalf("deletion answered before the failover edit committed: %d %s (%v)", result.status, result.raw, result.err)
				default:
				}
				var waiting bool
				require.NoError(t, a.pool.QueryRow(t.Context(), `SELECT EXISTS (SELECT FROM pg_locks
					WHERE locktype = 'advisory' AND NOT granted AND objsubid = 2
					AND classid::bigint = (hashtext(current_database())::bigint & 4294967295)
					AND objid::bigint = (hashtext($1)::bigint & 4294967295))`, lock).Scan(&waiting))
				return waiting
			}, 3*time.Second, 20*time.Millisecond, "deletion waits for the explicit-revision failover edit")
			gate.release()
			saved, refused := <-edit, <-deletion
			require.NoError(t, saved.err)
			require.Equal(t, http.StatusOK, saved.status, string(saved.raw))
			require.NoError(t, refused.err)
			require.Equal(t, http.StatusConflict, refused.status, string(refused.raw))
			require.Contains(t, string(refused.raw), `"code":"resource_conflict"`)
			require.Contains(t, string(refused.raw), "payment_failover.failover_psp_keys")
			refuseDelete("payment_failover.failover_psp_keys")
			setFailover(billing.PaymentFailoverSettings{Enabled: true, Rules: []billing.PaymentFailoverRule{
				{FailoverPSPKeys: []string{psp.Key}},
			}})
			refuseDelete("payment_failover.rules[0].failover_psp_keys")
			a.restart(t)
			refuseDelete("payment_failover.rules[0].failover_psp_keys")
			setFailover(billing.PaymentFailoverSettings{})
			status, raw := a.request(t, http.MethodDelete, pspPath, a.alphaKey.Secret, nil)
			require.Equal(t, http.StatusOK, status, string(raw))
			require.Contains(t, string(raw), `"deleted":true`)
		})

		t.Run("routing selectors must name a PSP or rail and protect named PSPs", func(t *testing.T) {
			a, _ := vaultNMIWorld(t)
			input := nmiAccount("primary", "critical-primary")
			delete(input.Credentials, "webhook_signing_secret")
			psp, err := invoke[*billing.PSP](t.Context(), a.alphaRemote, "CreatePSP", input)
			require.NoError(t, err)
			setRouting := func(rules ...billing.PSPRoutingRule) (int, []byte) {
				return a.request(t, http.MethodPatch, "/v1/configuration", a.alphaKey.Secret, map[string]any{"psp_routing": rules})
			}
			status, raw := setRouting(prefer("primray"))
			require.Equal(t, http.StatusBadRequest, status, string(raw))
			require.Contains(t, string(raw), `"code":"invalid_param"`)
			require.Contains(t, string(raw), "settings.psp_routing[0].prefer[0]")
			require.Contains(t, string(raw), "primray")

			status, raw = setRouting(prefer(" PRIMARY ", "stripe"))
			require.Equal(t, http.StatusOK, status, string(raw))
			path := "/v1/psps/" + psp.ID.String()
			status, raw = a.request(t, http.MethodDelete, path, a.alphaKey.Secret, nil)
			require.Equal(t, http.StatusConflict, status, string(raw))
			require.Contains(t, string(raw), `"code":"resource_conflict"`)
			require.Contains(t, string(raw), "referenced by psp_routing[0].prefer;")
			require.Equal(t, psp.Revision, vaultVersion(t, a, "psps/"+psp.Key))

			status, raw = setRouting(prefer("nmi"))
			require.Equal(t, http.StatusOK, status, string(raw))
			status, raw = a.request(t, http.MethodDelete, path, a.alphaKey.Secret, nil)
			require.Equal(t, http.StatusOK, status, string(raw))
			recreated, err := invoke[*billing.PSP](t.Context(), a.alphaRemote, "CreatePSP", input)
			require.NoError(t, err)
			require.Equal(t, psp.ID, recreated.ID)
			require.EqualValues(t, 1, recreated.Revision)
			repeated, err := invoke[*billing.PSP](t.Context(), a.alphaRemote, "CreatePSP", input)
			require.NoError(t, err)
			require.Equal(t, recreated.Revision, repeated.Revision)
		})

		t.Run("a referenced checkout PSP cannot be deleted", func(t *testing.T) {
			a, _ := vaultNMIWorld(t)
			primary := takingPSP(t, a.alphaRemote, nmiAccount("primary", "critical-primary"))
			fallback := takingPSP(t, a.alphaRemote, nmiAccount("fallback", "critical-fallback"))
			setCheckout := func(checkout billing.MerchantCheckoutSettings) {
				t.Helper()
				status, raw := a.request(t, http.MethodPatch, "/v1/configuration", a.alphaKey.Secret,
					map[string]any{"checkout": checkout})
				require.Equal(t, http.StatusOK, status, string(raw))
			}
			setCheckout(billing.MerchantCheckoutSettings{Fallbacks: map[string]billing.CheckoutFallback{
				fallback.Key: {For: []string{" " + strings.ToUpper(primary.Key) + " "}, AfterFailures: 2},
			}})
			path := "checkout.fallbacks." + fallback.Key
			for _, tc := range []struct {
				psp       *billing.PSP
				reference string
			}{
				{fallback, path},
				{primary, path + ".for"},
			} {
				status, raw := a.request(t, http.MethodDelete, "/v1/psps/"+tc.psp.ID.String(), a.alphaKey.Secret, nil)
				require.Equal(t, http.StatusConflict, status, string(raw))
				require.Contains(t, string(raw), `"code":"resource_conflict"`)
				require.Contains(t, string(raw), "referenced by "+tc.reference+";")
				require.Equal(t, tc.psp.Revision, vaultVersion(t, a, "psps/"+tc.psp.Key))
			}
			setCheckout(billing.MerchantCheckoutSettings{})
			for _, psp := range []*billing.PSP{fallback, primary} {
				status, raw := a.request(t, http.MethodDelete, "/v1/psps/"+psp.ID.String(), a.alphaKey.Secret, nil)
				require.Equal(t, http.StatusOK, status, string(raw))
				require.Contains(t, string(raw), `"deleted":true`)
			}
		})

		t.Run("PSP retries from the source after a stale revision", func(t *testing.T) {
			var gate *vaultGate
			a := newGatedNMIConfigWorld(t, &gate)
			psp := takingPSP(t, a.alphaRemote, nmiAccount("retry", "critical-gateway-retry"))
			name := "psps/retry"
			path := "/v1/psps/" + psp.ID.String()
			held, err := a.deps.Vault.Logical().ReadWithContext(t.Context(), vaultDocPath(a, "data", name))
			require.NoError(t, err)
			data := held.Data["data"].(map[string]any)
			data["takes_new_payments"] = false
			_, err = a.deps.Vault.Logical().WriteWithContext(t.Context(), vaultDocPath(a, "data", name),
				map[string]any{"data": data, "options": map[string]any{"cas": psp.Revision}})
			require.NoError(t, err)
			status, raw := a.request(t, http.MethodPatch, path, a.alphaKey.Secret,
				map[string]any{"expected_revision": psp.Revision, "tokenization_key": "new-public-key"})
			require.Equal(t, http.StatusConflict, status, string(raw))
			require.Contains(t, string(raw), `"code":"revision_mismatch"`)
			status, raw = a.request(t, http.MethodPatch, path, a.alphaKey.Secret,
				map[string]any{"tokenization_key": "new-public-key"})
			require.Equal(t, http.StatusOK, status, string(raw))
			var saved billing.PSP
			require.NoError(t, json.Unmarshal(raw, &saved))
			require.Equal(t, psp.Revision+2, saved.Revision)
			require.False(t, saved.TakesNewPayments)
			require.Contains(t, string(raw), `"tokenization_key":"new-public-key"`)
		})

		t.Run("uncertain retry requires the whole edit", func(t *testing.T) {
			for _, committed := range []bool{false, true} {
				var gate *vaultGate
				a, _ := newPSPWorld(t, func(w *world) { gate = gateVault(t, w) })
				servedMerchantDoc(t, a)
				before := vaultVersion(t, a, "merchant")
				spent := configurationActions(t, a)
				patch := map[string]any{"display_name": "New Alpha", "reprice_notice_window_days": 31,
					"profile": map[string]any{"logo_url": "https://alpha.example/new-logo.png"}}
				var forwarded atomic.Bool
				gate.intercept(func(out http.ResponseWriter, r *http.Request, proxy http.Handler) bool {
					if r.Method != http.MethodPut || !strings.HasSuffix(r.URL.Path, "/merchant") {
						return false
					}
					if committed && forwarded.CompareAndSwap(false, true) {
						proxy.ServeHTTP(httptest.NewRecorder(), r)
					}
					http.Error(out, "Vault response unavailable", http.StatusServiceUnavailable)
					return true
				})
				status, raw := a.request(t, http.MethodPatch, "/v1/configuration", a.alphaKey.Secret, patch)
				gate.intercept(nil)
				require.Equal(t, http.StatusServiceUnavailable, status, string(raw))
				require.Equal(t, append(spent, "uncertain"), configurationActions(t, a))
				if committed {
					require.Equal(t, before+1, vaultVersion(t, a, "merchant"))
				} else {
					require.Equal(t, before, vaultVersion(t, a, "merchant"))
					status, raw = a.request(t, http.MethodPatch, "/v1/configuration", a.alphaKey.Secret,
						map[string]any{"reprice_notice_window_days": 31})
					require.Equal(t, http.StatusOK, status, string(raw))
				}
				if !committed {
					patch["expected_revision"] = before
				}
				status, raw = a.request(t, http.MethodPatch, "/v1/configuration", a.alphaKey.Secret, patch)
				require.Equal(t, before+1, vaultVersion(t, a, "merchant"))
				if committed {
					require.Equal(t, http.StatusOK, status, string(raw))
					require.Contains(t, string(raw), `"display_name":"New Alpha"`)
					require.Contains(t, string(raw), `"logo_url":"https://alpha.example/new-logo.png"`)
					require.Equal(t, append(spent, "succeeded"), configurationActions(t, a))
				} else {
					require.Equal(t, http.StatusConflict, status, string(raw))
					require.Equal(t, "Alpha", merchantConfigState(t, a)["display_name"])
					require.Equal(t, append(spent, "no_effect", "succeeded"), configurationActions(t, a))
				}
			}
		})

		t.Run("replay cannot overtake its admission owner", func(t *testing.T) {
			var gate *vaultGate
			a, _ := newPSPWorld(t, func(w *world) { gate = gateVault(t, w) })
			servedMerchantDoc(t, a)
			before := vaultVersion(t, a, "merchant")
			spent := configurationActions(t, a)
			rt := internalengine.Graph(a.engine).Runtime
			ownerParked, resumeOwner, replayWrote := make(chan struct{}), make(chan struct{}), make(chan struct{})
			var release sync.Once
			unpark := func() { release.Do(func() { close(resumeOwner) }) }
			defer unpark()
			defer gate.release()
			var attempts atomic.Int32
			rt.MerchantConfig.SetRecord(func(ctx context.Context, mid billing.MerchantID, name string, held merchantdocs.Set, next any, put func() (int64, error)) error {
				if attempts.Add(1) == 1 {
					close(ownerParked)
					select {
					case <-resumeOwner:
					case <-ctx.Done():
						return ctx.Err()
					}
					return rt.Merchants.RecordConfigWrite(ctx, mid, name, held, next, put)
				}
				err := rt.Merchants.RecordConfigWrite(ctx, mid, name, held, next, put)
				gate.hold(func(r *http.Request) bool { return r.Method == http.MethodGet })
				close(replayWrote)
				return err
			})
			type reply struct {
				status int
				raw    []byte
				err    error
			}
			ctx := t.Context()
			patch := map[string]any{"expected_revision": before, "reprice_notice_window_days": 31}
			edit := func(out chan<- reply) {
				status, raw, err := a.do(ctx, http.MethodPatch, "/v1/configuration", a.alphaKey.Secret, patch)
				out <- reply{status, raw, err}
			}
			owner, replay := make(chan reply, 1), make(chan reply, 1)
			go edit(owner)
			select {
			case <-ownerParked:
			case <-time.After(5 * time.Second):
				t.Fatal("owner did not start its admission")
			}
			require.Equal(t, append(spent, "started"), configurationActions(t, a))
			go edit(replay)
			var follower, first reply
			select {
			case <-replayWrote:
				unpark()
				first = <-owner
				gate.release()
				follower = <-replay
			case follower = <-replay:
				unpark()
				first = <-owner
			case <-time.After(5 * time.Second):
				t.Fatal("replay neither reached Vault nor returned a response")
			}
			require.NoError(t, first.err)
			require.NoError(t, follower.err)
			require.Equal(t, before+1, vaultVersion(t, a, "merchant"))
			require.Equal(t, append(spent, "succeeded"), configurationActions(t, a))
			require.Equal(t, http.StatusOK, first.status, string(first.raw))
			require.Equal(t, http.StatusConflict, follower.status, string(follower.raw))
			require.EqualValues(t, 1, attempts.Load())
		})
	})

	t.Run("OR-J06-S196/configuration-attempts-reconcile-from-their-vault-version", func(t *testing.T) {
		check := func(t *testing.T, state string, commit, destroy, historyFails bool) {
			var gate *vaultGate
			a, _ := newPSPWorld(t, func(w *world) { gate = gateVault(t, w) })
			servedMerchantDoc(t, a)
			mid := a.alpha.MerchantID()
			revision := vaultVersion(t, a, "merchant") + 1
			actor := objectHistory(t, a.alphaRemote, billing.LogObjectMerchant, mid.String())[0].Actor
			rt := internalengine.Graph(a.engine).Runtime
			q := gen.New(rt.DB.DataPool())
			// Both rolling windows have elapsed by this accounting cutoff.
			cutoff := a.clock.Now().Add(48 * time.Hour)
			spend := func(want int64) {
				t.Helper()
				m, err := q.BreakerMerchantSpend(t.Context(), gen.BreakerMerchantSpendParams{
					MerchantID: mid.UUID(), HourSince: cutoff, DaySince: cutoff, ReservedSince: cutoff,
				})
				require.NoError(t, err)
				d, err := q.BreakerDeploymentSpend(t.Context(), gen.BreakerDeploymentSpendParams{
					HourSince: cutoff, DaySince: cutoff, ReservedSince: cutoff,
				})
				require.NoError(t, err)
				require.Equal(t, want, m.Hourly)
				require.Equal(t, want, m.Daily)
				require.Equal(t, want, d.Hourly)
				require.Equal(t, want, d.Daily)
			}
			spend(0)
			historyTable := pgx.Identifier{a.schema, "merchant_config_changes"}.Sanitize()
			if historyFails {
				_, err := a.pool.Exec(t.Context(), "ALTER TABLE "+historyTable+" ADD CONSTRAINT test_history CHECK (false) NOT VALID")
				require.NoError(t, err)
			} else {
				var forwarded atomic.Bool
				gate.intercept(func(out http.ResponseWriter, r *http.Request, proxy http.Handler) bool {
					if r.Method != http.MethodPut || !strings.HasSuffix(r.URL.Path, "/merchant") {
						return false
					}
					if commit && forwarded.CompareAndSwap(false, true) {
						proxy.ServeHTTP(httptest.NewRecorder(), r)
					}
					http.Error(out, "Vault response unavailable", http.StatusServiceUnavailable)
					return true
				})
			}
			status, raw := a.request(t, http.MethodPatch, "/v1/configuration", a.alphaKey.Secret,
				map[string]any{"reprice_notice_window_days": 31})
			gate.intercept(nil)
			if historyFails {
				require.Equal(t, http.StatusOK, status, string(raw))
				require.Equal(t, revision, vaultVersion(t, a, "merchant"))
				_, err := a.pool.Exec(t.Context(), "ALTER TABLE "+historyTable+" DROP CONSTRAINT test_history")
				require.NoError(t, err)
			} else {
				require.Equal(t, http.StatusServiceUnavailable, status, string(raw))
				states := configurationActions(t, a)
				require.Equal(t, "uncertain", states[len(states)-1])
				spend(1)
			}

			// Make later legitimate Vault edits before giving OpenRails another load.
			held, err := a.deps.Vault.Logical().ReadWithContext(t.Context(), vaultDocPath(a, "data", "merchant"))
			require.NoError(t, err)
			data := held.Data["data"].(map[string]any)
			if !commit && !historyFails {
				data["reprice_notice_window_days"] = 32
				_, err = a.deps.Vault.Logical().WriteWithContext(t.Context(), vaultDocPath(a, "data", "merchant"), map[string]any{"data": data})
				require.NoError(t, err)
			}
			data["reprice_notice_window_days"] = 33
			_, err = a.deps.Vault.Logical().WriteWithContext(t.Context(), vaultDocPath(a, "data", "merchant"), map[string]any{"data": data})
			require.NoError(t, err)
			if destroy {
				_, err := a.deps.Vault.Logical().WriteWithContext(t.Context(), vaultDocPath(a, "destroy", "merchant"),
					map[string]any{"versions": []int64{revision}})
				require.NoError(t, err)
			}

			_, err = rt.MerchantConfig.Reload(t.Context(), mid)
			require.NoError(t, err)
			states := configurationActions(t, a)
			require.Equal(t, state, states[len(states)-1])
			spend(0)
			if destroy {
				var result string
				require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT result FROM "+pgx.Identifier{a.schema, "destructive_actions"}.Sanitize()+
					" WHERE merchant_id=$1 AND kind='configuration_change' ORDER BY admission_sequence DESC LIMIT 1", mid.UUID()).Scan(&result))
				require.Equal(t, fmt.Sprintf("revision:%d:unavailable", revision), result)
			}
			var actors []billing.LogActor
			for _, entry := range objectHistory(t, a.alphaRemote, billing.LogObjectMerchant, mid.String()) {
				if logged := changeOf(t, entry).Revision; logged != nil && *logged == revision {
					actors = append(actors, entry.Actor)
				}
			}
			if state == "succeeded" {
				require.Equal(t, []billing.LogActor{actor}, actors)
			} else {
				require.Empty(t, actors)
			}
		}
		t.Run("matching-version-survives-later-edits", func(t *testing.T) { check(t, "succeeded", true, false, false) })
		t.Run("different-content-proves-no-effect", func(t *testing.T) { check(t, "no_effect", false, false, false) })
		t.Run("destroyed-version-leaves-an-unresolved-disposition", func(t *testing.T) { check(t, "unresolved", true, true, false) })
		t.Run("acknowledged-write-keeps-its-actor-after-history-fails", func(t *testing.T) { check(t, "succeeded", false, false, true) })
	})

	t.Run("OR-J06-S193/profile-patch-sets-clears-and-preserves-named-fields", func(t *testing.T) {
		a, _ := newPSPWorld(t)
		status, raw := a.request(t, http.MethodPatch, "/v1/configuration", a.alphaKey.Secret, map[string]any{
			"profile": map[string]any{
				"logo_url":    "https://alpha.example/logo.png",
				"support_url": "https://alpha.example/support",
				"terms_url":   "https://alpha.example/terms",
			},
		})
		require.Equal(t, http.StatusOK, status, string(raw))
		before := merchantConfigState(t, a)
		for _, mode := range clientModes(a) {
			_, err := mode.c.Merchant().Update(t.Context(), billing.UpdateMerchantConfigurationParams{
				DisplayName: ptr("Should be refused"),
				MerchantSettings: &billing.MerchantSettings{
					Profile: &billing.MerchantProfile{LogoURL: "https://alpha.example/rejected.png"},
				},
			})
			refusal := requireCode(t, err, billing.CodeInvalidParam)
			require.Equal(t, http.StatusBadRequest, refusal.Status, mode.name)
			require.NotNil(t, refusal.Param, mode.name)
			require.Equal(t, "profile", *refusal.Param, mode.name)
			require.Contains(t, refusal.Message, "UpdateMerchantConfigurationParams.Profile", mode.name)
		}
		require.Equal(t, before, merchantConfigState(t, a), "refused updates write nothing")

		status, raw = a.request(t, http.MethodPatch, "/v1/configuration", a.alphaKey.Secret, map[string]any{
			"profile": map[string]any{"logo_url": "https://alpha.example/new-logo.png", "support_url": nil},
		})
		require.Equal(t, http.StatusOK, status, string(raw))
		require.Equal(t, map[string]any{
			"logo_url":  "https://alpha.example/new-logo.png",
			"terms_url": "https://alpha.example/terms",
		}, merchantConfigState(t, a)["profile"])
	})

	t.Run("OR-J06-S191/an-edit-that-waits-out-the-edit-lock-answers-retry-not-internal-error", func(t *testing.T) {
		a, _ := newPSPWorld(t)
		rt := internalengine.Graph(a.engine).Runtime
		release, err := rt.DB.LockMerchantConfiguration(t.Context(), a.alpha.MerchantID(), false)
		require.NoError(t, err)
		t.Cleanup(release)

		client := &http.Client{Timeout: 60 * time.Second}
		status, raw, err := a.doWith(t.Context(), client, http.MethodPatch, "/v1/configuration", a.alphaKey.Secret, map[string]any{"display_name": "Waited"})
		require.NoError(t, err)
		require.Equal(t, http.StatusServiceUnavailable, status, string(raw))
		require.Contains(t, string(raw), `"code":"service_unavailable"`)

		release()
		status, raw, err = a.doWith(t.Context(), client, http.MethodPatch, "/v1/configuration", a.alphaKey.Secret, map[string]any{"display_name": "Waited"})
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, status, string(raw))
		require.Equal(t, "Waited", merchantConfigState(t, a)["display_name"])
	})
}
