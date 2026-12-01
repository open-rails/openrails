//go:build integration

package critical_test

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/stretchr/testify/require"
)

func TestIntentsCancel(t *testing.T) {
	t.Run("OR-J43-S15/an-operator-cancels-queued-provider-intents-that-never-ran", func(t *testing.T) {
		a, _ := newNMIWorld(t, func(w *world) {
			m := cfgMerchant(w.cfg, "beta")
			m.PSPs = billing.PSPs{"nmi": openrails.NMIPSP{GatewayID: "critical-beta-gateway", Environment: billing.EnvironmentTest}.PSPConfig()}
			setCfgMerchant(&w.cfg, "beta", m)
		})
		const blind = "billing-import terminal cancel, remote may be alive"
		psp := func(client *openrails.Client) uuid.UUID {
			page, err := client.ListPSPs(t.Context(), billing.PSPListParams{})
			require.NoError(t, err)
			require.Len(t, page.Items, 1)
			return page.Items[0].ID.UUID()
		}
		alphaPSP, betaPSP := psp(a.alpha), psp(a.beta)
		intents := pgx.Identifier{a.schema, "provider_intents"}.Sanitize()
		seed := func(merchant billing.MerchantID, pspID uuid.UUID, status, reason string) uuid.UUID {
			t.Helper()
			var lease *time.Time
			if status == "in_flight" {
				at := time.Now().Add(time.Hour)
				lease = &at
			}
			var id uuid.UUID
			require.NoError(t, a.pool.QueryRow(t.Context(), "INSERT INTO "+intents+
				" (merchant_id, rail, intent_type, idempotency_key, status, attempts, next_attempt_at, lease_expires_at, origin, origin_reason, psp_id)"+
				" VALUES ($1, 'nmi', 'nmi_delete_subscription', $2, $3, 0, now(), $4, 'admin', $5, $6) RETURNING id",
				merchant.UUID(), "critical-"+uuid.NewString(), status, lease, reason, pspID).Scan(&id))
			return id
		}
		pending := []uuid.UUID{seed(a.alpha.MerchantID(), alphaPSP, "pending", blind), seed(a.alpha.MerchantID(), alphaPSP, "pending", blind), seed(a.alpha.MerchantID(), alphaPSP, "pending", blind)}
		retrying := seed(a.alpha.MerchantID(), alphaPSP, "failed_retryable", blind)
		inFlight := seed(a.alpha.MerchantID(), alphaPSP, "in_flight", blind)
		unknown := seed(a.alpha.MerchantID(), alphaPSP, "unknown_needs_verify", blind)
		wanted := seed(a.alpha.MerchantID(), alphaPSP, "pending", "customer requested")
		foreign := seed(a.beta.MerchantID(), betaPSP, "pending", blind)
		state := func(id uuid.UUID) (string, string) {
			t.Helper()
			var status string
			var reason *string
			require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT status, last_failure_reason FROM "+intents+" WHERE id = $1", id).Scan(&status, &reason))
			if reason == nil {
				return status, ""
			}
			return status, *reason
		}
		canceledEntries := func() map[uuid.UUID][2]string {
			t.Helper()
			rows, err := a.pool.Query(t.Context(), "SELECT operation_id, actor, source FROM "+pgx.Identifier{a.schema, "operation_log"}.Sanitize()+
				" WHERE action = 'canceled' AND reason = 'legacy void is no evidence'")
			require.NoError(t, err)
			defer rows.Close()
			out := map[uuid.UUID][2]string{}
			for rows.Next() {
				var id uuid.UUID
				var actor, source string
				require.NoError(t, rows.Scan(&id, &actor, &source))
				out[id] = [2]string{actor, source}
			}
			require.NoError(t, rows.Err())
			return out
		}
		cancelCLI := func(args ...string) billing.ProviderIntentCancelResult {
			t.Helper()
			out := hostCLI(t, a.world, append([]string{"intents", "cancel", "--merchant", "id:" + a.alpha.MerchantID().String(),
				"--by", "critical operator", "--reason", "legacy void is no evidence", "--format", "json"}, args...)...)
			var res billing.ProviderIntentCancelResult
			require.NoError(t, json.NewDecoder(strings.NewReader(out[strings.Index(out, "{"):])).Decode(&res), out)
			return res
		}
		ids := func(items []billing.ProviderIntent) []uuid.UUID {
			var out []uuid.UUID
			for _, in := range items {
				out = append(out, in.ID.UUID())
			}
			return out
		}

		// The dry run reports what would go and writes nothing.
		dry := cancelCLI("--origin-reason", blind, "--dry-run")
		require.True(t, dry.DryRun)
		require.Len(t, dry.Canceled, 4)
		require.ElementsMatch(t, []uuid.UUID{inFlight, unknown}, ids(dry.Skipped), "in flight or unknown, they may have reached NMI")
		for _, id := range append(pending, retrying) {
			status, _ := state(id)
			require.NotEqual(t, "superseded", status)
		}
		require.Empty(t, canceledEntries())

		// Only a person with the merchant's configuration authority cancels.
		body := billing.CancelProviderIntentsParams{IDs: []billing.ProviderIntentID{billing.ProviderIntentID(pending[0])}, Reason: "legacy void is no evidence"}
		status, raw := a.request(t, http.MethodPost, "/v1/merchant/provider-intents/cancel", a.alphaKey.Secret, body)
		require.Equal(t, http.StatusForbidden, status, string(raw))
		require.Contains(t, string(raw), billing.CodePersonRequired)
		status, raw = a.request(t, http.MethodPost, "/v1/merchant/provider-intents/cancel", a.bobToken, body)
		require.Equal(t, http.StatusForbidden, status, "a person outside the merchant: %s", raw)
		status, raw = a.request(t, http.MethodPost, "/v1/merchant/provider-intents/cancel", a.aliceToken, map[string]any{"ids": []string{billing.ProviderIntentID(pending[0]).String()}, "reason": "x", "by": "me"})
		require.Equal(t, http.StatusBadRequest, status, "an unknown field is refused: %s", raw)
		status, raw = a.request(t, http.MethodPost, "/v1/merchant/provider-intents/cancel", a.aliceToken, billing.CancelProviderIntentsParams{Reason: "legacy void is no evidence"})
		require.Equal(t, http.StatusBadRequest, status, "a cancel names what it cancels: %s", raw)
		require.Contains(t, string(raw), billing.CodeInvalidParam)
		first, _ := state(pending[0])
		require.Equal(t, "pending", first)

		// The owner cancels one by id over HTTP.
		status, raw = a.request(t, http.MethodPost, "/v1/merchant/provider-intents/cancel", a.aliceToken, body)
		require.Equal(t, http.StatusOK, status, string(raw))
		var one billing.ProviderIntentCancelResult
		require.NoError(t, json.Unmarshal(raw, &one))
		require.Len(t, one.Canceled, 1)
		require.Empty(t, one.Skipped)
		require.Equal(t, billing.ProviderIntentID(pending[0]), one.Canceled[0].ID)
		require.Equal(t, billing.ProviderIntentPending, one.Canceled[0].WasStatus)
		require.Equal(t, billing.ProviderIntentSuperseded, one.Canceled[0].Status)
		require.True(t, strings.HasPrefix(one.Canceled[0].ID.String(), "pin_"))
		require.Equal(t, "nmi_delete_subscription", one.Canceled[0].Type)
		require.NotNil(t, one.Canceled[0].OriginReason)
		require.Equal(t, blind, *one.Canceled[0].OriginReason)

		// The operator cancels the rest of the import's by origin reason.
		rest := cancelCLI("--origin-reason", blind)
		require.False(t, rest.DryRun)
		got := map[uuid.UUID]billing.ProviderIntentStatus{}
		for _, c := range rest.Canceled {
			got[c.ID.UUID()] = c.WasStatus
			require.Equal(t, billing.ProviderIntentSuperseded, c.Status)
		}
		require.Equal(t, map[uuid.UUID]billing.ProviderIntentStatus{pending[1]: "pending", pending[2]: "pending", retrying: "failed_retryable"}, got)
		require.ElementsMatch(t, []uuid.UUID{inFlight, unknown}, ids(rest.Skipped))

		for _, id := range append(pending, retrying) {
			status, reason := state(id)
			require.Equal(t, "superseded", status)
			require.Contains(t, reason, "legacy void is no evidence")
		}
		for id, want := range map[uuid.UUID]string{inFlight: "in_flight", unknown: "unknown_needs_verify", wanted: "pending", foreign: "pending"} {
			status, _ := state(id)
			require.Equal(t, want, status, "%s is untouched", id)
		}
		_, reason := state(pending[1])
		require.Contains(t, reason, "critical operator", "the cancel names who")

		// Each cancel is in the operations history, with who and how.
		entries := canceledEntries()
		require.Len(t, entries, 4)
		require.True(t, strings.HasPrefix(entries[pending[0]][0], "staff:"), entries[pending[0]][0])
		require.Contains(t, []string{"api", "console"}, entries[pending[0]][1])
		for _, id := range []uuid.UUID{pending[1], pending[2], retrying} {
			require.Equal(t, [2]string{"staff:critical operator", "cli"}, entries[id])
		}

		// The Go client: nothing is left of the import's; the other reason's is
		// another decision.
		again, err := a.alpha.CancelProviderIntents(t.Context(), billing.CancelProviderIntentsParams{OriginReason: blind, Reason: "legacy void is no evidence"})
		require.NoError(t, err)
		require.Empty(t, again.Canceled)
		require.Len(t, again.Skipped, 2)
		other, err := a.alpha.CancelProviderIntents(t.Context(), billing.CancelProviderIntentsParams{OriginReason: "customer requested", Reason: "check only", DryRun: true})
		require.NoError(t, err)
		require.Len(t, other.Canceled, 1)
		require.Equal(t, billing.ProviderIntentID(wanted), other.Canceled[0].ID)
		left, _ := state(wanted)
		require.Equal(t, "pending", left, "a dry run cancels nothing")
	})
}
