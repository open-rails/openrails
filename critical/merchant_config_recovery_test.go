//go:build integration

package critical_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/merchantdocs"
	"github.com/open-rails/openrails/internal/stripemock"
	"github.com/stretchr/testify/require"
)

func editVaultConfig(t *testing.T, a *authorityWorld, name string, edit func(map[string]any)) int64 {
	t.Helper()
	path := a.cfg.Vault.KVMount + "/data/openrails/merchants/" + a.alpha.MerchantID().UUID().String() + "/" + name
	held, err := a.deps.Vault.Logical().ReadWithContext(t.Context(), path)
	require.NoError(t, err)
	data := held.Data["data"].(map[string]any)
	edit(data)
	written, err := a.deps.Vault.Logical().WriteWithContext(t.Context(), path, map[string]any{"data": data})
	require.NoError(t, err)
	revision, err := written.Data["version"].(json.Number).Int64()
	require.NoError(t, err)
	return revision
}

func recoveryConfiguration(t *testing.T, a *authorityWorld) map[string]any {
	t.Helper()
	status, raw := a.request(t, http.MethodGet, "/v1/merchant/configuration", a.alphaKey.Secret, nil)
	require.Equal(t, http.StatusOK, status, string(raw))
	var state map[string]any
	require.NoError(t, json.Unmarshal(raw, &state))
	return state
}

func refusedConfigDocuments(t *testing.T, a *authorityWorld) []string {
	t.Helper()
	rows, err := a.pool.Query(t.Context(), "SELECT cause_key FROM "+pgx.Identifier{a.schema, "reconciliation_findings"}.Sanitize()+
		" WHERE merchant_id = $1 AND finding_type = 'consistency.merchant_config.not_served' AND status = 'requires_review' AND resolved_at IS NULL", a.alpha.MerchantID().UUID())
	require.NoError(t, err)
	defer rows.Close()
	names, err := pgx.CollectRows(rows, pgx.RowTo[string])
	require.NoError(t, err)
	return names
}

func notifyConfigReload(t *testing.T, a *authorityWorld) {
	t.Helper()
	_, err := a.pool.Exec(t.Context(), "SELECT pg_notify($1, $2)", merchantdocs.Channel(a.schema), a.alpha.MerchantID().UUID().String())
	require.NoError(t, err)
}

func TestMerchantConfigRecovery(t *testing.T) {
	t.Run("OR-J06-S142/a-restart-skips-vault-versions-that-a-reload-would-refuse", func(t *testing.T) {
		a, _ := newPSPWorld(t, func(w *world) {
			w.deps.StripeTransport = stripemock.NewUnstarted(stripemock.Options{Clock: w.clock.Now})
		})
		betaInput := pspInput()
		betaInput.AccountID = "acct_beta"
		betaInput.Credentials = map[string]string{"secret_key": "sk_test_acct_beta", "webhook_signing_secret": "whsec_beta_fixture"}
		betaPSP, err := a.betaRemote.CreatePSP(t.Context(), betaInput)
		require.NoError(t, err)
		alphaPSP, err := a.alphaRemote.CreatePSP(t.Context(), pspInput())
		require.NoError(t, err)
		require.EqualValues(t, 1, alphaPSP.Revision)

		revision := editVaultConfig(t, a, "psps/stripe", func(data map[string]any) {
			data["account_id"] = betaInput.AccountID
			data["secrets"] = betaInput.Credentials
		})
		require.EqualValues(t, 2, revision)
		// This stands for an API write whose ownership check lost a race.
		_, err = a.pool.Exec(t.Context(), "INSERT INTO "+pgx.Identifier{a.schema, "merchant_config_changes"}.Sanitize()+
			" (merchant_id, actor, source, object_type, object_id, action, changes) VALUES ($1, 'staff:fixture', 'api', 'psp', 'stripe', 'update', $2)",
			a.alpha.MerchantID().UUID(), `{"version":1,"revision":2,"fields":{"account_id":{"before":"acct_e2e","after":"acct_beta"},"secrets.secret_key":"changed","secrets.webhook_signing_secret":"changed"}}`)
		require.NoError(t, err)
		revision = editVaultConfig(t, a, "psps/stripe", func(data map[string]any) {
			data["secrts"] = data["secrets"]
			delete(data, "secrets")
		})
		require.EqualValues(t, 3, revision)
		path := a.cfg.Vault.KVMount + "/data/openrails/merchants/" + a.alpha.MerchantID().UUID().String() + "/psps/other"
		_, err = a.deps.Vault.Logical().WriteWithContext(t.Context(), path, map[string]any{
			"data": map[string]any{"rail": "stripe", "environment": "test", "account_id": betaInput.AccountID, "secrets": betaInput.Credentials},
		})
		require.NoError(t, err)

		a.restart(t)
		a.alphaRemote = a.remote(t, a.alpha.MerchantID(), a.alphaKey.Secret)
		a.betaRemote = a.remote(t, a.beta.MerchantID(), a.betaKey.Secret)
		psps, err := a.alphaRemote.ListPSPs(t.Context(), billing.PSPListParams{})
		require.NoError(t, err)
		require.Len(t, psps.Items, 1)
		require.Equal(t, "stripe", psps.Items[0].Key)
		require.Equal(t, alphaPSP.ID, psps.Items[0].ID)
		require.EqualValues(t, 1, psps.Items[0].Revision)
		require.Equal(t, pspInput().AccountID, psps.Items[0].AccountID)
		require.NotEqual(t, betaInput.AccountID, psps.Items[0].AccountID)
		require.ElementsMatch(t, []string{"psps/stripe", "psps/other"}, refusedConfigDocuments(t, a))
		psps, err = a.betaRemote.ListPSPs(t.Context(), billing.PSPListParams{})
		require.NoError(t, err)
		require.Len(t, psps.Items, 1)
		require.Equal(t, betaPSP.ID, psps.Items[0].ID)
		require.Equal(t, betaPSP.Revision, psps.Items[0].Revision)
		require.Equal(t, betaPSP.PSPFields, psps.Items[0].PSPFields)
		require.Equal(t, betaPSP.Credentials, psps.Items[0].Credentials)
	})

	t.Run("OR-J06-S140/a-local-cli-configuration-write-is-recorded-as-cli-and-reaches-the-running-engine-at-once", func(t *testing.T) {
		a, _ := newPSPWorld(t)
		recoveryConfiguration(t, a)
		patch := filepath.Join(t.TempDir(), "patch.yaml")
		require.NoError(t, os.WriteFile(patch, []byte("display_name: CLI shop\n"), 0600))
		vault := map[string]any{"vault": map[string]any{"address": a.deps.Vault.Address(), "token": a.deps.Vault.Token(), "kv_mount": a.cfg.Vault.KVMount}}
		started := time.Now()
		output, err := hostCLICommand(t, a.world, vault, "apply-merchant-config", "--merchant", "alpha", "-f", patch).CombinedOutput()
		require.NoError(t, err, "%s", output)
		require.Eventually(t, func() bool {
			return recoveryConfiguration(t, a)["display_name"] == "CLI shop"
		}, 5*time.Second, 20*time.Millisecond)
		require.Less(t, time.Since(started), 15*time.Second)
		entries := historyOf(t, a.alphaRemote, billing.LogListParams{ObjectType: billing.LogObjectMerchant, ObjectID: a.alpha.MerchantID().String()})
		require.NotEmpty(t, entries)
		require.Equal(t, billing.LogSourceCLI, entries[0].Source)
		require.Equal(t, billing.LogActor("staff:host"), entries[0].Actor)
		_, next := fieldSides(t, changeOf(t, entries[0]), "display_name")
		require.Equal(t, "CLI shop", next)
	})

	t.Run("OR-J06-S141/vault-outage-writes-answer-503-with-retry-after-within-the-write-bound-while-reads-keep-serving-and-edits-recover", func(t *testing.T) {
		var stalled atomic.Bool
		resume := make(chan struct{})
		a, _ := newPSPWorld(t, func(w *world) {
			target, err := url.Parse(w.deps.Vault.Address())
			require.NoError(t, err)
			proxy := httputil.NewSingleHostReverseProxy(target)
			server := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, request *http.Request) {
				if stalled.Load() {
					body, err := io.ReadAll(request.Body)
					if err != nil {
						return
					}
					request.Body = io.NopCloser(bytes.NewReader(body))
					select {
					case <-resume:
					case <-request.Context().Done():
						return
					}
				}
				proxy.ServeHTTP(out, request)
			}))
			t.Cleanup(server.Close)
			client, err := w.deps.Vault.Clone()
			require.NoError(t, err)
			client.SetToken(w.deps.Vault.Token())
			require.NoError(t, client.SetAddress(server.URL))
			w.deps.Vault = client
		})
		defer func() {
			if stalled.Swap(false) {
				close(resume)
			}
		}()
		before := recoveryConfiguration(t, a)
		stalled.Store(true)
		started := time.Now()
		require.Equal(t, before, recoveryConfiguration(t, a))
		require.Less(t, time.Since(started), time.Second)
		for _, edit := range []struct {
			method, path string
			body         any
		}{
			{http.MethodPatch, "/v1/merchant/configuration", map[string]any{"display_name": "Recovered shop"}},
			{http.MethodPost, "/v1/merchant/alert-webhooks", map[string]any{"name": "operations", "url": "https://alerts.example/hook"}},
		} {
			data, err := json.Marshal(edit.body)
			require.NoError(t, err)
			request, err := http.NewRequestWithContext(t.Context(), edit.method, a.server.URL+edit.path, bytes.NewReader(data))
			require.NoError(t, err)
			present(a.tb, a.auth, request, a.alphaKey.Secret)
			request.Header.Set("Content-Type", "application/json")
			started = time.Now()
			response, err := (&http.Client{Timeout: 20 * time.Second}).Do(request)
			require.NoError(t, err)
			raw, err := io.ReadAll(response.Body)
			response.Body.Close()
			require.NoError(t, err)
			status, retry := response.StatusCode, response.Header.Get("Retry-After")
			require.Less(t, time.Since(started), 15*time.Second)
			require.Equal(t, http.StatusServiceUnavailable, status, string(raw))
			require.Contains(t, string(raw), `"code":"service_unavailable"`)
			require.Equal(t, "5", retry)
			started = time.Now()
			require.Equal(t, before, recoveryConfiguration(t, a))
			require.Less(t, time.Since(started), time.Second)
		}
		stalled.Store(false)
		close(resume)
		status, raw := a.request(t, http.MethodPatch, "/v1/merchant/configuration", a.alphaKey.Secret, map[string]any{"display_name": "Recovered shop"})
		require.Equal(t, http.StatusOK, status, string(raw))
		require.Equal(t, "Recovered shop", recoveryConfiguration(t, a)["display_name"])
	})

	t.Run("OR-J06-S138/an-explicit-null-clears-a-profile-field-and-an-omitted-one-is-kept", func(t *testing.T) {
		a, _ := newPSPWorld(t)
		status, raw := a.request(t, http.MethodPatch, "/v1/merchant/configuration", a.alphaKey.Secret, map[string]any{
			"profile": map[string]any{"support_url": "https://alpha.example/support", "billing_url": "https://alpha.example/billing", "logo_url": "https://alpha.example/logo"},
		})
		require.Equal(t, http.StatusOK, status, string(raw))
		status, raw = a.request(t, http.MethodPatch, "/v1/merchant/configuration", a.alphaKey.Secret, map[string]any{
			"profile": map[string]any{"support_url": nil},
		})
		require.Equal(t, http.StatusOK, status, string(raw))
		var state map[string]any
		require.NoError(t, json.Unmarshal(raw, &state))
		profile := state["profile"].(map[string]any)
		require.NotContains(t, profile, "support_url")
		require.Equal(t, "https://alpha.example/billing", profile["billing_url"])
		require.Equal(t, "https://alpha.example/logo", profile["logo_url"])
		require.Equal(t, state, recoveryConfiguration(t, a))
		status, raw = a.request(t, http.MethodPatch, "/v1/merchant/configuration", a.alphaKey.Secret, map[string]any{
			"profile": map[string]any{"no_such": nil},
		})
		require.Equal(t, http.StatusBadRequest, status, string(raw))
		require.Contains(t, string(raw), `"code":"invalid_param"`)
		require.Contains(t, string(raw), `"param":"profile"`)
		require.Equal(t, state, recoveryConfiguration(t, a))
		status, raw = a.request(t, http.MethodPatch, "/v1/merchant/configuration", a.alphaKey.Secret, map[string]any{
			"profile": map[string]any{"billing_url": ""},
		})
		require.Equal(t, http.StatusOK, status, string(raw))
		require.Equal(t, profile, recoveryConfiguration(t, a)["profile"])

		var params billing.UpdateMerchantConfigurationParams
		require.NoError(t, json.Unmarshal([]byte(`{"profile":{"billing_url":null}}`), &params))
		updated, err := a.alphaRemote.UpdateMerchantConfiguration(t.Context(), params)
		require.NoError(t, err)
		require.Empty(t, updated.Profile.BillingURL)
		require.Equal(t, "https://alpha.example/logo", updated.Profile.LogoURL)
		require.NoError(t, json.Unmarshal([]byte(`{"profile":{"logo_url":null}}`), &params))
		updated, err = a.alpha.UpdateMerchantConfiguration(t.Context(), params)
		require.NoError(t, err)
		require.Nil(t, updated.Profile)
		require.NotContains(t, recoveryConfiguration(t, a), "profile")
	})

	t.Run("OR-J06-S139/retrying-an-alert-webhook-create-returns-the-first-and-refuses-other-terms", func(t *testing.T) {
		a, _ := newPSPWorld(t)
		body := map[string]any{"name": "operations", "url": "https://alerts.example/hook"}
		headers := map[string]string{"Idempotency-Key": "operations-hook"}
		status, first := a.request(t, http.MethodPost, "/v1/merchant/alert-webhooks", a.alphaKey.Secret, body, headers)
		require.Equal(t, http.StatusCreated, status, string(first))
		before := recoveryConfiguration(t, a)
		a.clock.Advance(time.Second)
		status, raw := a.request(t, http.MethodPost, "/v1/merchant/alert-webhooks", a.alphaKey.Secret, body, headers)
		require.Equal(t, http.StatusCreated, status, string(raw))
		require.JSONEq(t, string(first), string(raw))
		require.Equal(t, before, recoveryConfiguration(t, a))
		status, raw = a.request(t, http.MethodGet, "/v1/merchant/alert-webhooks", a.alphaKey.Secret, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		var listed struct {
			Data []billing.AlertWebhook `json:"data"`
		}
		require.NoError(t, json.Unmarshal(raw, &listed))
		require.Len(t, listed.Data, 1)
		for field, value := range map[string]any{"url": "https://alerts.example/other", "name": "other", "format": "slack", "enabled": false} {
			changed := map[string]any{"name": body["name"], "url": body["url"], field: value}
			status, raw = a.request(t, http.MethodPost, "/v1/merchant/alert-webhooks", a.alphaKey.Secret, changed, headers)
			require.Equal(t, http.StatusUnprocessableEntity, status, "%s: %s", field, raw)
			require.Contains(t, string(raw), `"code":"idempotency_key_reused"`)
		}
		for range 2 {
			status, raw = a.request(t, http.MethodPost, "/v1/merchant/alert-webhooks", a.alphaKey.Secret, body)
			require.Equal(t, http.StatusCreated, status, string(raw))
		}
		status, raw = a.request(t, http.MethodGet, "/v1/merchant/alert-webhooks", a.alphaKey.Secret, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		require.NoError(t, json.Unmarshal(raw, &listed))
		require.Len(t, listed.Data, 3)
		require.NotEqual(t, listed.Data[0].ID, listed.Data[1].ID)
		require.NotEqual(t, listed.Data[0].ID, listed.Data[2].ID)
		require.NotEqual(t, listed.Data[1].ID, listed.Data[2].ID)
	})

	t.Run("OR-J06-S136/configuration-edits-leave-the-destructive-breaker-and-customer-cancels-admitted", func(t *testing.T) {
		a, p := newPSPWorld(t)
		for i := range 30 {
			status, raw := a.request(t, http.MethodPatch, "/v1/merchant/configuration", a.alphaKey.Secret, map[string]any{
				"alert_email": fmt.Sprintf("ops%d@alpha.example", i),
			})
			require.Equal(t, http.StatusOK, status, string(raw))
		}
		for _, table := range []string{"destructive_actions", "destructive_holds"} {
			var n int
			require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+pgx.Identifier{a.schema, table}.Sanitize()+
				" WHERE merchant_id = $1", a.alpha.MerchantID().UUID()).Scan(&n))
			require.Zero(t, n, table)
		}
		var findings int
		require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+pgx.Identifier{a.schema, "reconciliation_findings"}.Sanitize()+
			" WHERE merchant_id = $1 AND finding_type = 'life.destructive.hold' AND resolved_at IS NULL", a.alpha.MerchantID().UUID()).Scan(&findings))
		require.Zero(t, findings)
		status, raw := a.request(t, http.MethodPost, "/v1/merchant/alert-webhooks", a.alphaKey.Secret, map[string]any{
			"name": "operations", "url": "https://alerts.example/hook",
		})
		require.Equal(t, http.StatusCreated, status, string(raw))

		takingPSP(t, a.alpha, pspInput())
		sub := membershipOnCard(t, a, p.provider, 720, stripemock.Card{Brand: "visa", Last4: "4242"})
		status, raw = a.request(t, http.MethodPost, "/v1/me/subscriptions/"+sub.ID.String()+"/cancel", a.aliceToken, map[string]any{"reason": "Stop renewing"})
		require.Equal(t, http.StatusOK, status, string(raw))
	})

	t.Run("OR-J06-S137/configuration-edits-have-their-own-rolling-hour-limit", func(t *testing.T) {
		a, _ := newPSPWorld(t)
		for i := range 120 {
			status, raw := a.request(t, http.MethodPatch, "/v1/merchant/configuration", a.alphaKey.Secret, map[string]any{
				"alert_email": fmt.Sprintf("ops%d@alpha.example", i),
			})
			require.Equal(t, http.StatusOK, status, string(raw))
		}
		before := recoveryConfiguration(t, a)
		for _, edit := range []struct {
			method, path string
			body         any
		}{
			{http.MethodPatch, "/v1/merchant/configuration", map[string]any{"alert_email": "refused@alpha.example"}},
			{http.MethodPost, "/v1/merchant/alert-webhooks", map[string]any{"name": "refused", "url": "https://alerts.example/refused"}},
			{http.MethodPost, "/v1/merchant/psps", pspInput()},
		} {
			status, retry, raw, err := breakerCall(t.Context(), a, edit.method, edit.path, a.alphaKey.Secret, edit.body)
			require.NoError(t, err)
			require.Equal(t, http.StatusTooManyRequests, status, string(raw))
			require.Contains(t, string(raw), `"code":"rate_limit_exceeded"`)
			require.Contains(t, string(raw), "configuration edits are limited to 120 an hour per merchant")
			seconds, err := strconv.Atoi(retry)
			require.NoError(t, err)
			require.Equal(t, 3600, seconds)
			require.Equal(t, before, recoveryConfiguration(t, a))
		}
		hooks, err := a.alphaRemote.ListAlertWebhooks(t.Context(), billing.AlertWebhookListParams{})
		require.NoError(t, err)
		require.Empty(t, hooks.Items)
		psps, err := a.alphaRemote.ListPSPs(t.Context(), billing.PSPListParams{})
		require.NoError(t, err)
		require.Empty(t, psps.Items)
		status, raw := a.request(t, http.MethodPatch, "/v1/merchant/configuration", a.betaKey.Secret, map[string]any{"alert_email": "ops@beta.example"})
		require.Equal(t, http.StatusOK, status, string(raw))
		controls, err := a.alpha.UpdateMerchantControls(t.Context(), billing.UpdateMerchantControlsParams{DestructiveArmed: catalog.Value(true), Reason: "Host setup"})
		require.NoError(t, err)
		require.True(t, controls.DestructiveArmed)

		a.clock.Advance(time.Hour + time.Second)
		status, raw = a.request(t, http.MethodPatch, "/v1/merchant/configuration", a.alphaKey.Secret, map[string]any{"alert_email": "later@alpha.example"})
		require.Equal(t, http.StatusOK, status, string(raw))
	})

	t.Run("OR-J06-S135/day-settings-above-3650-are-refused-and-3650-is-accepted", func(t *testing.T) {
		a, _ := newPSPWorld(t)
		for _, tc := range []struct {
			field   string
			invalid int
		}{
			{"arrears_grace_days", 3651},
			{"reprice_notice_window_days", 200000},
			{"delinquency_grace_days", 3651},
		} {
			for _, days := range []int{tc.invalid, 3650} {
				before := recoveryConfiguration(t, a)
				patch := map[string]any{tc.field: days}
				if tc.field == "delinquency_grace_days" {
					patch = map[string]any{"billing_policies": []any{map[string]any{"name": "day-policy", tc.field: days}}}
				}
				status, raw := a.request(t, http.MethodPatch, "/v1/merchant/configuration", a.alphaKey.Secret, patch)
				if days > 3650 {
					require.Equal(t, http.StatusBadRequest, status, "%s=%d: %s", tc.field, days, raw)
					require.Contains(t, string(raw), `"code":"invalid_param"`)
					require.Contains(t, string(raw), tc.field)
					require.Equal(t, before, recoveryConfiguration(t, a))
				} else {
					require.Equal(t, http.StatusOK, status, "%s=%d: %s", tc.field, days, raw)
				}
			}
		}
	})

	t.Run("OR-J06-S134/concurrent-configuration-and-webhook-edits-merge-while-explicit-revisions-have-one-winner", func(t *testing.T) {
		a, _ := newPSPWorld(t)
		fields := []string{"support_url", "subscribe_url", "billing_url", "terms_url", "privacy_url"}
		type result struct {
			status int
			raw    []byte
			err    error
		}
		start := make(chan struct{})
		results := make(chan result, 10)
		for _, field := range fields {
			go func() {
				<-start
				status, raw, err := a.do(t.Context(), http.MethodPatch, "/v1/merchant/configuration", a.alphaKey.Secret, map[string]any{
					"profile": map[string]any{field: "https://alpha.example/" + field},
				})
				results <- result{status, raw, err}
			}()
			go func() {
				<-start
				status, raw, err := a.do(t.Context(), http.MethodPost, "/v1/merchant/alert-webhooks", a.alphaKey.Secret, map[string]any{
					"name": field, "url": "https://alerts.example/" + field,
				})
				results <- result{status, raw, err}
			}()
		}
		close(start)
		var created []billing.AlertWebhook
		for range 10 {
			r := <-results
			require.NoError(t, r.err)
			require.Contains(t, []int{http.StatusOK, http.StatusCreated}, r.status, string(r.raw))
			if r.status == http.StatusCreated {
				var hook billing.AlertWebhook
				require.NoError(t, json.Unmarshal(r.raw, &hook))
				created = append(created, hook)
			}
		}
		require.Len(t, created, 5)
		state := recoveryConfiguration(t, a)
		profile := state["profile"].(map[string]any)
		for _, field := range fields {
			require.Equal(t, "https://alpha.example/"+field, profile[field])
		}
		hooks, err := a.alphaRemote.ListAlertWebhooks(t.Context(), billing.AlertWebhookListParams{})
		require.NoError(t, err)
		require.ElementsMatch(t, created, hooks.Items)

		start = make(chan struct{})
		for _, field := range fields {
			go func() {
				<-start
				status, raw, err := a.do(t.Context(), http.MethodPatch, "/v1/merchant/configuration", a.alphaKey.Secret, map[string]any{
					"expected_revision": state["revision"],
					"profile":           map[string]any{field: "https://alpha.example/revised/" + field},
				})
				results <- result{status, raw, err}
			}()
		}
		close(start)
		succeeded, conflicted := 0, 0
		for range 5 {
			r := <-results
			require.NoError(t, r.err)
			switch r.status {
			case http.StatusOK:
				succeeded++
			case http.StatusConflict:
				conflicted++
				require.Contains(t, string(r.raw), `"code":"revision_mismatch"`)
			default:
				t.Fatalf("unexpected status %d: %s", r.status, r.raw)
			}
		}
		require.Equal(t, 1, succeeded)
		require.Equal(t, 4, conflicted)
	})

	t.Run("OR-J06-S131/a-refused-merchant-document-can-be-replaced-with-or-without-the-served-revision", func(t *testing.T) {
		a, _ := newPSPWorld(t)
		_, err := a.alphaRemote.UpdateMerchantConfiguration(t.Context(), billing.UpdateMerchantConfigurationParams{
			MerchantSettings: &billing.MerchantSettings{AlertEmail: ptr("ops@alpha.example")},
		})
		require.NoError(t, err)
		_, err = a.alphaRemote.CreateAlertWebhook(t.Context(), "", billing.CreateAlertWebhookParams{Name: "operations", URL: "https://alerts.example/hook"})
		require.NoError(t, err)
		for _, explicit := range []bool{false, true} {
			served := recoveryConfiguration(t, a)
			bad := editVaultConfig(t, a, "merchant", func(data map[string]any) { data["alert_email"] = "broken" })
			notifyConfigReload(t, a)
			require.Eventually(t, func() bool {
				return recoveryConfiguration(t, a)["refused_revision"] == float64(bad)
			}, 5*time.Second, 20*time.Millisecond)
			state := recoveryConfiguration(t, a)
			require.Equal(t, served["revision"], state["revision"])
			require.Equal(t, "ops@alpha.example", state["alert_email"])
			require.Equal(t, float64(bad), state["refused_revision"])
			require.Equal(t, []string{"merchant"}, refusedConfigDocuments(t, a))

			patch := map[string]any{"display_name": "Recovered"}
			if explicit {
				patch["expected_revision"] = served["revision"]
				patch["display_name"] = "Recovered again"
			}
			status, raw := a.request(t, http.MethodPatch, "/v1/merchant/configuration", a.alphaKey.Secret, patch)
			require.Equal(t, http.StatusOK, status, string(raw))
			state = nil
			require.NoError(t, json.Unmarshal(raw, &state))
			require.NotContains(t, state, "refused_revision")
			require.Equal(t, "ops@alpha.example", state["alert_email"])
			require.Equal(t, patch["display_name"], state["display_name"])
			require.Equal(t, float64(bad+1), state["revision"])
			require.Empty(t, refusedConfigDocuments(t, a))
		}
	})

	t.Run("OR-J06-S132/a-restart-serves-the-recorded-merchant-and-psp-versions-from-vault", func(t *testing.T) {
		a, _ := newPSPWorld(t)
		_, err := a.alphaRemote.UpdateMerchantConfiguration(t.Context(), billing.UpdateMerchantConfigurationParams{
			MerchantSettings: &billing.MerchantSettings{AlertEmail: ptr("ops@alpha.example")},
		})
		require.NoError(t, err)
		hook, err := a.alphaRemote.CreateAlertWebhook(t.Context(), "", billing.CreateAlertWebhookParams{Name: "operations", URL: "https://alerts.example/hook"})
		require.NoError(t, err)
		psp, err := a.alphaRemote.CreatePSP(t.Context(), pspInput())
		require.NoError(t, err)
		served := recoveryConfiguration(t, a)
		bad := editVaultConfig(t, a, "merchant", func(data map[string]any) {
			data["accounting"] = map[string]any{"timezone": "Mars/Phobos"}
		})
		editVaultConfig(t, a, "psps/stripe", func(data map[string]any) {
			data["secrts"] = data["secrets"]
			delete(data, "secrets")
		})

		a.restart(t)
		a.alphaRemote = a.remote(t, a.alpha.MerchantID(), a.alphaKey.Secret)
		state := recoveryConfiguration(t, a)
		require.Equal(t, "ops@alpha.example", state["alert_email"])
		require.Equal(t, served["revision"], state["revision"])
		require.Equal(t, float64(bad), state["refused_revision"])
		hooks, err := a.alphaRemote.ListAlertWebhooks(t.Context(), billing.AlertWebhookListParams{})
		require.NoError(t, err)
		require.Len(t, hooks.Items, 1)
		require.Equal(t, hook.ID, hooks.Items[0].ID)
		psps, err := a.alphaRemote.ListPSPs(t.Context(), billing.PSPListParams{})
		require.NoError(t, err)
		require.Len(t, psps.Items, 1)
		require.Equal(t, psp.ID, psps.Items[0].ID)
		require.Equal(t, psp.Revision, psps.Items[0].Revision)
		require.False(t, psps.Items[0].Archived)
		require.ElementsMatch(t, []string{"merchant", "psps/stripe"}, refusedConfigDocuments(t, a))
	})

	t.Run("OR-J06-S133/a-new-broken-psp-document-is-reported-until-deleted", func(t *testing.T) {
		logs := &capturedLogs{}
		a, _ := newPSPWorld(t, func(w *world) {
			w.deps.Logger = slog.New(slog.NewJSONHandler(logs, nil))
		})
		psp, err := a.alphaRemote.CreatePSP(t.Context(), pspInput())
		require.NoError(t, err)
		psps, err := a.alphaRemote.ListPSPs(t.Context(), billing.PSPListParams{})
		require.NoError(t, err)
		require.Len(t, psps.Items, 1)
		require.Equal(t, psp.ID, psps.Items[0].ID)

		path := "openrails/merchants/" + a.alpha.MerchantID().UUID().String() + "/psps/newpsp"
		_, err = a.deps.Vault.Logical().WriteWithContext(t.Context(), a.cfg.Vault.KVMount+"/data/"+path, map[string]any{
			"data": map[string]any{"rail": "stripe", "environment": "test", "account_id": "acct_new", "secrts": map[string]any{"secret_key": "sk_test_new"}},
		})
		require.NoError(t, err)
		notifyConfigReload(t, a)
		require.Eventually(t, func() bool {
			names := refusedConfigDocuments(t, a)
			return len(names) == 1 && names[0] == "psps/newpsp"
		}, 5*time.Second, 20*time.Millisecond)
		require.Eventually(t, func() bool {
			for _, record := range logged(t, logs, "merchant config: a document is not served") {
				if record["document"] == "psps/newpsp" && record["merchant_id"] == a.alpha.MerchantID().String() {
					return true
				}
			}
			return false
		}, 5*time.Second, 20*time.Millisecond, "%s", logs.text())
		psps, err = a.alphaRemote.ListPSPs(t.Context(), billing.PSPListParams{})
		require.NoError(t, err)
		require.Len(t, psps.Items, 1)
		require.Equal(t, psp.ID, psps.Items[0].ID)

		_, err = a.deps.Vault.Logical().DeleteWithContext(t.Context(), a.cfg.Vault.KVMount+"/metadata/"+path)
		require.NoError(t, err)
		notifyConfigReload(t, a)
		require.Eventually(t, func() bool {
			var resolved bool
			err := a.pool.QueryRow(t.Context(), "SELECT status = 'fixed' AND resolved_at IS NOT NULL FROM "+pgx.Identifier{a.schema, "reconciliation_findings"}.Sanitize()+
				" WHERE merchant_id = $1 AND finding_type = 'consistency.merchant_config.not_served' AND cause_key = 'psps/newpsp'", a.alpha.MerchantID().UUID()).Scan(&resolved)
			require.NoError(t, err)
			return resolved
		}, 5*time.Second, 20*time.Millisecond)
		require.Empty(t, refusedConfigDocuments(t, a))
	})
}
