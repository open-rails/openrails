//go:build integration

package critical_test

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/merchantdocs"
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
	t.Run("OR-J06-S129/a-refused-merchant-document-can-be-replaced-with-or-without-the-served-revision", func(t *testing.T) {
		a, _ := newPSPWorld(t)
		_, err := a.alphaRemote.UpdateMerchantConfiguration(t.Context(), billing.UpdateMerchantConfigurationParams{
			MerchantSettings: &billing.MerchantSettings{AlertEmail: ptr("ops@alpha.example")},
		})
		require.NoError(t, err)
		_, err = a.alphaRemote.CreateAlertWebhook(t.Context(), billing.CreateAlertWebhookParams{Name: "operations", URL: "https://alerts.example/hook"})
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

	t.Run("OR-J06-S130/a-restart-serves-the-recorded-merchant-and-psp-versions-from-vault", func(t *testing.T) {
		a, _ := newPSPWorld(t)
		_, err := a.alphaRemote.UpdateMerchantConfiguration(t.Context(), billing.UpdateMerchantConfigurationParams{
			MerchantSettings: &billing.MerchantSettings{AlertEmail: ptr("ops@alpha.example")},
		})
		require.NoError(t, err)
		hook, err := a.alphaRemote.CreateAlertWebhook(t.Context(), billing.CreateAlertWebhookParams{Name: "operations", URL: "https://alerts.example/hook"})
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

	t.Run("OR-J06-S131/a-new-broken-psp-document-is-reported-until-deleted", func(t *testing.T) {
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
