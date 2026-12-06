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
	"github.com/open-rails/openrails/embedded"
	internalengine "github.com/open-rails/openrails/internal/engine"
	"github.com/open-rails/openrails/internal/intents"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/nmimock"
	"github.com/stretchr/testify/require"
)

func TestIntentsCancel(t *testing.T) {
	t.Run("OR-J43-S15/an-operator-cancels-queued-provider-intents-that-never-ran", func(t *testing.T) {
		a, _ := newNMIWorld(t, func(w *world) {
			m := cfgMerchant(w.cfg, "beta")
			m.PSPs = billing.PSPs{"nmi": embedded.NMIPSP{GatewayID: "critical-beta-gateway", Environment: billing.EnvironmentTest}.PSPConfig()}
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
				" VALUES ($1, 'nmi', 'provider_cancel', $2, $3, 0, now(), $4, 'admin', $5, $6) RETURNING id",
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
		cancelCLI := func(args ...string) billing.ProviderOperationCancelResult {
			t.Helper()
			out := hostCLI(t, a.world, append([]string{"intents", "cancel", "--merchant", "id:" + a.alpha.MerchantID().String(),
				"--by", "critical operator", "--reason", "legacy void is no evidence", "--format", "json"}, args...)...)
			var res billing.ProviderOperationCancelResult
			require.NoError(t, json.NewDecoder(strings.NewReader(out[strings.Index(out, "{"):])).Decode(&res), out)
			return res
		}
		ids := func(items []billing.ProviderOperation) []uuid.UUID {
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
		body := billing.CancelProviderOperationsParams{IDs: []billing.ProviderOperationID{billing.ProviderOperationID(pending[0])}, Reason: "legacy void is no evidence"}
		status, raw := a.request(t, http.MethodPost, "/v1/provider-operations/cancel", a.alphaKey.Secret, body)
		require.Equal(t, http.StatusForbidden, status, string(raw))
		require.Contains(t, string(raw), billing.CodePersonRequired)
		status, raw = a.request(t, http.MethodPost, "/v1/provider-operations/cancel", a.bobToken, body)
		require.Equal(t, http.StatusForbidden, status, "a person outside the merchant: %s", raw)
		status, raw = a.request(t, http.MethodPost, "/v1/provider-operations/cancel", a.aliceToken, map[string]any{"ids": []string{billing.ProviderOperationID(pending[0]).String()}, "reason": "x", "by": "me"})
		require.Equal(t, http.StatusBadRequest, status, "an unknown field is refused: %s", raw)
		status, raw = a.request(t, http.MethodPost, "/v1/provider-operations/cancel", a.aliceToken, billing.CancelProviderOperationsParams{Reason: "legacy void is no evidence"})
		require.Equal(t, http.StatusBadRequest, status, "a cancel names what it cancels: %s", raw)
		require.Contains(t, string(raw), billing.CodeInvalidParam)
		first, _ := state(pending[0])
		require.Equal(t, "pending", first)

		// The owner cancels one by id over HTTP.
		status, raw = a.request(t, http.MethodPost, "/v1/provider-operations/cancel", a.aliceToken, body)
		require.Equal(t, http.StatusOK, status, string(raw))
		var one billing.ProviderOperationCancelResult
		require.NoError(t, json.Unmarshal(raw, &one))
		require.Len(t, one.Canceled, 1)
		require.Empty(t, one.Skipped)
		require.Equal(t, billing.ProviderOperationID(pending[0]), one.Canceled[0].ID)
		require.Equal(t, billing.ProviderOperationPending, one.Canceled[0].WasStatus)
		require.Equal(t, billing.ProviderOperationSuperseded, one.Canceled[0].Status)
		require.True(t, strings.HasPrefix(one.Canceled[0].ID.String(), "pin_"))
		require.Equal(t, "provider_cancel", one.Canceled[0].Type)
		require.NotNil(t, one.Canceled[0].OriginReason)
		require.Equal(t, blind, *one.Canceled[0].OriginReason)

		// The operator cancels the rest of the import's by origin reason.
		rest := cancelCLI("--origin-reason", blind)
		require.False(t, rest.DryRun)
		got := map[uuid.UUID]billing.ProviderOperationStatus{}
		for _, c := range rest.Canceled {
			got[c.ID.UUID()] = c.WasStatus
			require.Equal(t, billing.ProviderOperationSuperseded, c.Status)
		}
		require.Equal(t, map[uuid.UUID]billing.ProviderOperationStatus{pending[1]: "pending", pending[2]: "pending", retrying: "failed_retryable"}, got)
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
		again, err := invoke[*billing.ProviderOperationCancelResult](t.Context(), a.alpha, "CancelProviderOperations", billing.CancelProviderOperationsParams{OriginReason: blind, Reason: "legacy void is no evidence"})
		require.NoError(t, err)
		require.Empty(t, again.Canceled)
		require.Len(t, again.Skipped, 2)
		other, err := invoke[*billing.ProviderOperationCancelResult](t.Context(), a.alpha, "CancelProviderOperations", billing.CancelProviderOperationsParams{OriginReason: "customer requested", Reason: "check only", DryRun: true})
		require.NoError(t, err)
		require.Len(t, other.Canceled, 1)
		require.Equal(t, billing.ProviderOperationID(wanted), other.Canceled[0].ID)
		left, _ := state(wanted)
		require.Equal(t, "pending", left, "a dry run cancels nothing")
	})

	t.Run("OR-J43-S18/a-cancel-releases-a-held-refund-and-leaves-collections-and-what-may-have-been-sent", func(t *testing.T) {
		s := newSales(t)
		w := s.a.world
		paid := s.buy(t, "j43-s18-sale")
		// A staff refund held while writes are readonly is canceled: never
		// sent, it releases what it reserved and the charge is refundable again.
		setWritePosture(t, w, "readonly", s.a.alpha.MerchantID())
		held, err := s.a.alpha.Payments().Refund(t.Context(), paid.ID, billing.RefundPaymentParams{Full: true, Reason: "Issued by mistake"}, openrails.WithIdempotencyKey("j43-s18-refund"))
		require.NoError(t, err)
		require.Equal(t, billing.PaymentPending, held.Status)
		refund := operationOf(t, w, intents.TypeRefund, paid.ID)
		canceled, err := invoke[*billing.ProviderOperationCancelResult](t.Context(), s.a.alpha, "CancelProviderOperations", billing.CancelProviderOperationsParams{IDs: []billing.ProviderOperationID{billing.ProviderOperationID(refund)}, Reason: "issued by mistake"})
		require.NoError(t, err)
		require.Len(t, canceled.Canceled, 1)
		released, err := s.a.alpha.Payments().Get(t.Context(), held.ID)
		require.NoError(t, err)
		require.Equal(t, billing.PaymentFailed, released.Status, "the canceled refund's reservation is released")
		setWritePosture(t, w, "full", s.a.alpha.MerchantID())
		_, err = s.a.alpha.Payments().Refund(t.Context(), paid.ID, billing.RefundPaymentParams{Full: true, Reason: "The refund meant"}, openrails.WithIdempotencyKey("j43-s18-again"))
		require.NoError(t, err, "the whole charge is refundable again")

		// Waiting operations a cancel leaves: a refund past its send fence, a
		// tier change past a step's, and a bill's collection.
		psps, err := invoke[*billing.ListPage[billing.PSP]](t.Context(), s.a.alpha, "ListPSPs", billing.PSPListParams{})
		require.NoError(t, err)
		require.Len(t, psps.Items, 1)
		seed := func(kind string, evidence map[string]any, collects bool) billing.ProviderOperationID {
			t.Helper()
			raw, err := json.Marshal(evidence)
			require.NoError(t, err)
			var customer, invoice, amount, currency, bound any
			if collects {
				customer, invoice, amount, currency, bound = paid.CustomerID.UUID(), paid.InvoiceID.UUID(), int64(10_000_000), "USD", time.Now()
			}
			var id uuid.UUID
			require.NoError(t, w.pool.QueryRow(t.Context(), "INSERT INTO "+pgx.Identifier{w.schema, "provider_intents"}.Sanitize()+
				" (merchant_id, rail, intent_type, idempotency_key, status, next_attempt_at, origin, psp_id, result_evidence, customer_id, invoice_id, amount, currency, bound_at)"+
				" VALUES ($1, 'stripe', $2, $3, 'pending', now() + interval '1 day', 'admin', $4, $5, $6, $7, $8, $9, $10) RETURNING id",
				s.a.alpha.MerchantID().UUID(), kind, "critical-"+uuid.NewString(), psps.Items[0].ID.UUID(), raw, customer, invoice, amount, currency, bound).Scan(&id))
			return billing.ProviderOperationID(id)
		}
		left := []billing.ProviderOperationID{
			seed(intents.TypeRefund, map[string]any{"refund_sent_at": time.Now().UTC().Format(time.RFC3339Nano)}, false),
			seed("tier_change", map[string]any{"update": map[string]any{"submitted_at": time.Now().UTC()}}, false),
			seed(intents.TypeInvoiceCollection, map[string]any{}, true),
		}
		canceled, err = invoke[*billing.ProviderOperationCancelResult](t.Context(), s.a.alpha, "CancelProviderOperations", billing.CancelProviderOperationsParams{IDs: left, Reason: "set aside"})
		require.NoError(t, err)
		require.Empty(t, canceled.Canceled)
		require.Len(t, canceled.Skipped, len(left))
		for _, id := range left {
			var status string
			require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT status FROM "+pgx.Identifier{w.schema, "provider_intents"}.Sanitize()+" WHERE merchant_id = $1 AND id = $2",
				s.a.alpha.MerchantID().UUID(), id.UUID()).Scan(&status))
			require.Equal(t, "pending", status, id)
		}
	})

	t.Run("OR-J43-S19/a-cancel-leaves-a-price-migration-push-nmi-may-have-applied", func(t *testing.T) {
		a, p, sub := nmiMembership(t, func(s *nmimock.Schedule) { s.Plan, s.Custom = "", true })
		runner := internalengine.Graph(a.engine).Runtime.IntentRunner()
		ctx := merchant.WithID(t.Context(), a.alpha.MerchantID())
		schedule := *sub.RailSubscriptionID
		target, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: sub.ProductID, Key: "j43-s19-weekly", Currency: "USD", Kind: "fixed",
			FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(15_000_000), BillingIntervalHours: ptr(168), AccessDurationHours: ptr(168)}})
		require.NoError(t, err)
		_, err = a.alpha.Catalog().Migrate(t.Context(), billing.CreatePriceMigrationParams{FromPriceID: *sub.PriceID, ToPriceID: target.ID, AcknowledgeShortNotice: true})
		require.NoError(t, err)
		push := subscriptionOperation(t, a.world, intents.TypePriceMigrationPush, sub.ID)

		// NMI takes the new amount and its answer is lost.
		p.core.Intercept(func(r *http.Request) bool {
			return r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "transact.php") && r.FormValue("recurring") == "update_subscription"
		}, func(r *http.Request, serve func() *http.Response) (*http.Response, error) {
			response := serve()
			response.StatusCode = http.StatusBadGateway
			return response, nil
		})
		waiting, err := runner.ExecuteNowByID(ctx, push)
		require.NoError(t, err)
		require.Equal(t, intents.StatusFailedRetryable, waiting.Status)
		require.Equal(t, "15.00", p.core.Schedule(schedule).Amount, "NMI bills the new amount")
		current, err := a.alpha.Subscriptions().Get(t.Context(), sub.ID)
		require.NoError(t, err)
		require.Equal(t, sub.PriceID, current.PriceID, "the subscription is not moved yet")

		canceled, err := invoke[*billing.ProviderOperationCancelResult](t.Context(), a.alpha, "CancelProviderOperations", billing.CancelProviderOperationsParams{IDs: []billing.ProviderOperationID{billing.ProviderOperationID(push)}, Reason: "set aside"})
		require.NoError(t, err)
		require.Empty(t, canceled.Canceled, "a push NMI may have taken is never canceled")
		require.Len(t, canceled.Skipped, 1)

		// Retried, it moves the subscription to the price NMI bills.
		p.core.ClearIntercepts()
		runToEnd(t, a.world, push, intents.StatusSucceeded)
		current, err = a.alpha.Subscriptions().Get(t.Context(), sub.ID)
		require.NoError(t, err)
		require.Equal(t, target.ID, *current.PriceID)
		require.Equal(t, "15.00", p.core.Schedule(schedule).Amount)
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
		enqueue := func(schedule string) billing.ProviderOperationID {
			t.Helper()
			row, err := intents.NewStore(store).Enqueue(ctx, intents.EnqueueParams{MerchantID: a.alpha.MerchantID().UUID(), Provider: "nmi",
				IntentType: "provider_cancel", PspID: page.Items[0].ID.UUID(), Payload: map[string]string{"rail_subscription_id": schedule},
				IdempotencyKey: key, NextAttemptAt: time.Now().UTC(), Origin: intents.OriginSystem, OriginReason: "critical converge"})
			require.NoError(t, err)
			return billing.ProviderOperationID(row.ID)
		}
		type record struct {
			Status, Payload                    string
			Attempts                           int32
			Reason, ApprovedBy, ApprovalReason *string
			CanceledBy, CancelReason           *string
			ApprovedAt, CanceledAt             *time.Time
		}
		read := func(id billing.ProviderOperationID) record {
			t.Helper()
			var r record
			require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT status, payload::text, attempts, last_failure_reason, approved_by, approval_reason, canceled_by, cancel_reason, approved_at, canceled_at FROM "+
				pgx.Identifier{a.schema, "provider_intents"}.Sanitize()+" WHERE merchant_id = $1 AND id = $2", a.alpha.MerchantID().UUID(), id.UUID()).
				Scan(&r.Status, &r.Payload, &r.Attempts, &r.Reason, &r.ApprovedBy, &r.ApprovalReason, &r.CanceledBy, &r.CancelReason, &r.ApprovedAt, &r.CanceledAt))
			return r
		}
		// A person's approval or cancel, as a hold's release and discard
		// record them.
		decide := func(decision string, id billing.ProviderOperationID, reason string) {
			t.Helper()
			store := intents.NewStore(store)
			if decision == "approve" {
				out, err := store.Approve(ctx, intents.ApproveRequest{IDs: []uuid.UUID{id.UUID()}, By: "critical-person", Reason: reason, At: a.clock.Now()})
				require.NoError(t, err)
				require.Len(t, out.Approved, 1)
				return
			}
			out, err := store.Cancel(ctx, intents.CancelRequest{Filter: intents.CancelFilter{IDs: []uuid.UUID{id.UUID()}}, By: "critical-person", Reason: reason})
			require.NoError(t, err)
			require.Len(t, out.Canceled, 1)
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
