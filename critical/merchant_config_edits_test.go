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
	})

	t.Run("OR-J06-S191/an-edit-that-waits-out-the-edit-lock-answers-retry-not-internal-error", func(t *testing.T) {
		a, _ := newPSPWorld(t)
		rt := internalengine.Graph(a.engine).Runtime
		release, err := rt.DB.LockMerchantConfiguration(t.Context(), a.alpha.MerchantID())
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
