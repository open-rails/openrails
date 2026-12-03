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
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/merchant"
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
			page, err := invoke[*billing.ListPage[billing.PSP]](t.Context(), client, "ListPSPs", billing.PSPListParams{})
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
			status, reason := state(id)
			require.NotEqual(t, "superseded", status)
			require.NotContains(t, reason, "canceled by")
		}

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
		// Each canceled intent's reason is its record: who canceled it and why.
		_, reason := state(pending[0])
		require.True(t, strings.HasPrefix(reason, "canceled by "), reason)
		require.NotContains(t, reason, "critical operator", "the person signed in, not a name the request gave")
		for _, id := range []uuid.UUID{pending[1], pending[2], retrying} {
			_, reason := state(id)
			require.Equal(t, "canceled by critical operator: legacy void is no evidence", reason)
		}

		// The Go client: nothing is left of the import's; the other reason's is
		// another decision.
		again, err := invoke[*billing.ProviderIntentCancelResult](t.Context(), a.alpha, "CancelProviderIntents", billing.CancelProviderIntentsParams{OriginReason: blind, Reason: "legacy void is no evidence"})
		require.NoError(t, err)
		require.Empty(t, again.Canceled)
		require.Len(t, again.Skipped, 2)
		other, err := invoke[*billing.ProviderIntentCancelResult](t.Context(), a.alpha, "CancelProviderIntents", billing.CancelProviderIntentsParams{OriginReason: "customer requested", Reason: "check only", DryRun: true})
		require.NoError(t, err)
		require.Len(t, other.Canceled, 1)
		require.Equal(t, billing.ProviderIntentID(wanted), other.Canceled[0].ID)
		left, _ := state(wanted)
		require.Equal(t, "pending", left, "a dry run cancels nothing")
	})

	t.Run("OR-J43-S17/a-revive-keeps-a-persons-cancel-and-clears-an-earlier-approval", func(t *testing.T) {
		a, _ := newNMIWorld(t)
		page, err := invoke[*billing.ListPage[billing.PSP]](t.Context(), a.alpha, "ListPSPs", billing.PSPListParams{})
		require.NoError(t, err)
		require.Len(t, page.Items, 1)
		store, err := producerDB(a.pool, a.schema)
		require.NoError(t, err)
		ctx := merchant.WithID(t.Context(), a.alpha.MerchantID())
		key := "critical-revive-" + uuid.NewString()
		// The system's provider write, queued as a converge queues it.
		enqueue := func(schedule string) billing.ProviderIntentID {
			t.Helper()
			row, err := intents.NewStore(store).Enqueue(ctx, intents.EnqueueParams{MerchantID: a.alpha.MerchantID().UUID(), Provider: "nmi",
				IntentType: "nmi_delete_subscription", PspID: page.Items[0].ID.UUID(), Payload: map[string]string{"rail_subscription_id": schedule},
				IdempotencyKey: key, NextAttemptAt: time.Now().UTC(), Origin: intents.OriginSystem, OriginReason: "critical converge"})
			require.NoError(t, err)
			return billing.ProviderIntentID(row.ID)
		}
		type record struct {
			Status, Payload                    string
			Attempts                           int32
			Reason, ApprovedBy, ApprovalReason *string
			CanceledBy, CancelReason           *string
			ApprovedAt, CanceledAt             *time.Time
		}
		read := func(id billing.ProviderIntentID) record {
			t.Helper()
			var r record
			require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT status, payload::text, attempts, last_failure_reason, approved_by, approval_reason, canceled_by, cancel_reason, approved_at, canceled_at FROM "+
				pgx.Identifier{a.schema, "provider_intents"}.Sanitize()+" WHERE merchant_id = $1 AND id = $2", a.alpha.MerchantID().UUID(), id.UUID()).
				Scan(&r.Status, &r.Payload, &r.Attempts, &r.Reason, &r.ApprovedBy, &r.ApprovalReason, &r.CanceledBy, &r.CancelReason, &r.ApprovedAt, &r.CanceledAt))
			return r
		}
		decide := func(decision string, id billing.ProviderIntentID, reason string) {
			t.Helper()
			status, raw := a.request(t, http.MethodPost, "/v1/merchant/pending-actions/"+decision, a.aliceToken,
				billing.PendingActionDecisionParams{IDs: []billing.ProviderIntentID{id}, Reason: reason})
			require.Equal(t, http.StatusOK, status, string(raw))
			var out billing.PendingActionDecision
			require.NoError(t, json.Unmarshal(raw, &out))
			require.Len(t, out.Decided, 1, string(raw))
		}

		// A person approves it, then denies it before it runs.
		id := enqueue("schedule-1")
		decide("approve", id, "reviewed: the schedule is gone")
		decide("deny", id, "the customer resubscribed")
		denied := read(id)
		require.Equal(t, "superseded", denied.Status)
		require.NotNil(t, denied.CanceledAt)
		require.NotNil(t, denied.CanceledBy)
		require.True(t, strings.HasPrefix(*denied.CanceledBy, "staff:"), *denied.CanceledBy)
		require.Equal(t, ptr("the customer resubscribed"), denied.CancelReason)
		require.NotNil(t, denied.ApprovedBy, "a denial leaves the approval it overrides on record")

		// The same write queued again revives it: the cancel stays on record,
		// and the approval of the old terms does not carry over.
		require.Equal(t, id, enqueue("schedule-2"), "the idempotency key names the same row")
		revived := read(id)
		require.Equal(t, "pending", revived.Status)
		require.Zero(t, revived.Attempts)
		require.Nil(t, revived.Reason)
		require.JSONEq(t, `{"rail_subscription_id": "schedule-2"}`, revived.Payload)
		require.Nil(t, revived.ApprovedAt, "a revived write needs a new approval")
		require.Nil(t, revived.ApprovedBy)
		require.Nil(t, revived.ApprovalReason)
		require.True(t, revived.CanceledAt.Equal(*denied.CanceledAt), "who canceled it, and why, survives the revive")
		require.Equal(t, denied.CanceledBy, revived.CanceledBy)
		require.Equal(t, denied.CancelReason, revived.CancelReason)
		pending, err := invoke[*billing.ListPage[billing.PendingAction]](t.Context(), a.alpha, "ListPendingActions", billing.PendingActionListParams{PendingActionFilter: billing.PendingActionFilter{Type: "nmi_delete_subscription"}})
		require.NoError(t, err)
		require.Len(t, pending.Items, 1)
		require.True(t, pending.Items[0].Approvable, "it waits for a person again")
		require.Nil(t, pending.Items[0].ApprovedBy)

		// Approved again, the same terms queued again keep the approval; new
		// terms clear it.
		decide("approve", id, "reviewed again")
		enqueue("schedule-2")
		require.Equal(t, ptr("reviewed again"), read(id).ApprovalReason, "the same terms keep their approval")
		enqueue("schedule-3")
		changed := read(id)
		require.Nil(t, changed.ApprovedAt, "new terms need a new approval")
		require.Nil(t, changed.ApprovalReason)
		require.Equal(t, denied.CancelReason, changed.CancelReason)
	})
}
