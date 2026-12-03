//go:build integration

package critical_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	embedded "github.com/open-rails/openrails/internal/engine"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/reconcile"
	"github.com/open-rails/openrails/internal/reconcile/recommend"
)

// refundProposal is alice's paid NMI membership canceled, its charge raised
// as alpha's refund proposal the way a provider read raises one: approving it
// queues the charge's full refund. Destructive actions are armed.
func refundProposal(t *testing.T) (*authorityWorld, *nmiJournal, billing.FindingID, billing.Payment) {
	t.Helper()
	a, p, sub := nmiEngineMembership(t)
	armDestructive(t, a, true)
	status, raw := a.request(t, http.MethodPost, "/v1/admin/subscriptions/"+sub.ID.String()+"/cancel", a.alphaKey.Secret, map[string]any{"reason": "Customer left", "revoke_access": true})
	require.Equal(t, http.StatusOK, status, string(raw))
	payments, err := invoke[*billing.ListPage[billing.Payment]](t.Context(), a.alpha, "ListPayments", billing.PaymentListParams{CustomerID: sub.CustomerID})
	require.NoError(t, err)
	require.Len(t, payments.Items, 1)
	payment := payments.Items[0]
	rt := embedded.Graph(a.engine).Runtime
	require.NoError(t, rt.DB.RunInMerchantConn(merchant.WithID(t.Context(), a.alpha.MerchantID()), func(ctx context.Context) error {
		current, err := subscriptions.NewSubscriptionRepo(rt.DB).GetByID(ctx, sub.ID.UUID())
		if err != nil {
			return err
		}
		return reconcile.ProposeRefundAfterCancel(ctx, rt.DB, current, payment.TransactionID, a.clock.Now())
	}))
	proposal := onlyFinding(t, a.world, "pull.charge.after_cancel")
	require.NotNil(t, proposal.Change)
	require.Equal(t, billing.ChangeRefundChargeAfterCancel, proposal.Change.Kind)
	return a, p, proposal.ID, payment
}

// refundsAsked counts the refunds OpenRails asked NMI for and the refund
// operations it holds.
func refundsAsked(t *testing.T, a *authorityWorld, p *nmiJournal) (sent, queued int) {
	t.Helper()
	for _, call := range p.core.CallsTo(http.MethodPost, "/payments/", nil) {
		if strings.HasSuffix(call.Path, "/refund") {
			sent++
		}
	}
	sent += len(p.core.CallsTo(http.MethodPost, "transact.php", func(v url.Values) bool { return v.Get("type") == "refund" }))
	require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+pgx.Identifier{a.schema, "provider_intents"}.Sanitize()+
		" WHERE merchant_id = $1 AND intent_type = 'nmi_refund'", a.alpha.MerchantID().UUID()).Scan(&queued))
	return sent, queued
}

// refundedCents is what NMI gave back of every sale.
func (p *nmiJournal) refundedTotal(t *testing.T) int64 {
	t.Helper()
	var refunded int64
	require.NoError(t, p.pool.QueryRow(t.Context(), "SELECT COALESCE(sum(refunded),0) FROM "+pgx.Identifier{p.schema, "transactions"}.Sanitize()).Scan(&refunded))
	return refunded
}

// refundsRun runs the queued provider operations until NMI gave back cents.
func refundsRun(t *testing.T, a *authorityWorld, p *nmiJournal, cents int64) {
	t.Helper()
	fleet := startFleet(t, a.world)
	require.Eventually(t, func() bool {
		wakeJobs(t, fleet, "openrails.provider_operation")
		return p.refundedTotal(t) == cents
	}, time.Minute, 50*time.Millisecond, "NMI refunds %d cents", cents)
	settleOperations(t, fleet)
}

func TestFindingTenancy(t *testing.T) {
	t.Run("OR-J01-S62/another-merchants-staff-reach-no-finding-or-proposal-and-refund-nothing", func(t *testing.T) {
		a, p, proposal, payment := refundProposal(t)
		issue := raiseRecommendation(t, a, "ownership:refund", recommend.CancelAndRefundRec(billing.SubscriptionID{}, payment.ID))
		ids := []billing.FindingID{proposal, issue}
		everything := []billing.Permission{billing.MerchantConfigRead, billing.MerchantConfigManage, billing.MerchantPendingActionsRead,
			billing.MerchantPendingActionsManage, billing.MerchantCustomerRead, billing.MerchantCustomerManage}
		alphaStaff := consoleStaff(t, a, "alpha-staff", everything...)
		betaStaff := consoleStaffIn(t, a, a.betaGroup, "beta-staff", everything...)
		before := map[billing.FindingID]billing.Finding{}
		for _, id := range ids {
			f, err := invoke[*billing.Finding](t.Context(), a.alpha, "GetFinding", id)
			require.NoError(t, err)
			before[id] = *f
		}

		// Each finding route naming one: the merchant's own staff reach it,
		// another merchant's find nothing.
		for _, id := range ids {
			path := "/v1/merchant/findings/" + id.String()
			for _, read := range []string{path, path + "/subjects"} {
				status, raw := a.request(t, http.MethodGet, read, alphaStaff, nil)
				require.Equal(t, http.StatusOK, status, "%s: %s", read, raw)
				status, raw = a.request(t, http.MethodGet, read, betaStaff, nil)
				require.Equal(t, http.StatusNotFound, status, "%s: %s", read, raw)
				require.Contains(t, string(raw), `"code":"resource_not_found"`)
			}
			for _, resolve := range []billing.ResolveFindingParams{
				{Outcome: billing.FindingApprove, SubjectKey: "ownership:refund", Notes: "refund it"},
				{Outcome: billing.FindingApprove, Notes: "refund it"},
				{Outcome: billing.FindingResolve, Notes: "handled"},
				{Outcome: billing.FindingDismiss, SubjectKey: "ownership:refund", Notes: "not ours"},
			} {
				status, raw := a.request(t, http.MethodPost, path+"/resolve", betaStaff, resolve)
				require.Equal(t, http.StatusNotFound, status, "%s %s: %s", resolve.Outcome, path, raw)
				require.Contains(t, string(raw), `"code":"resource_not_found"`)
			}
		}

		// The batch routes decide only the caller's own: another merchant's
		// ids are no proposal of its, and acknowledging or snoozing them
		// changes none.
		for _, call := range []struct {
			path string
			body any
		}{
			{"/v1/merchant/pending-actions/proposals/approve", billing.ApproveProposalsParams{IDs: ids, Notes: "refund it"}},
			{"/v1/merchant/pending-actions/proposals/dismiss", billing.DismissProposalsParams{IDs: ids, Notes: "not ours"}},
			{"/v1/merchant/pending-actions/approve", billing.PendingActionDecisionParams{Proposals: ids, Reason: "refund it"}},
			{"/v1/merchant/pending-actions/deny", billing.PendingActionDecisionParams{Proposals: ids, Reason: "not ours"}},
		} {
			status, raw := a.request(t, http.MethodPost, call.path, betaStaff, call.body, map[string]string{"Idempotency-Key": uuid.NewString()})
			require.Equal(t, http.StatusBadRequest, status, "%s: %s", call.path, raw)
			require.Contains(t, string(raw), `"code":"invalid_param"`)
		}
		until := a.clock.Now().Add(24 * time.Hour)
		for _, call := range []struct {
			path string
			body any
		}{
			{"/v1/merchant/findings/acknowledge", billing.AcknowledgeFindingsParams{IDs: ids}},
			{"/v1/merchant/findings/snooze", billing.SnoozeFindingsParams{IDs: ids, Until: &until}},
		} {
			status, raw := a.request(t, http.MethodPost, call.path, betaStaff, call.body)
			require.Equal(t, http.StatusOK, status, "%s: %s", call.path, raw)
			var changed billing.FindingResults
			require.NoError(t, json.Unmarshal(raw, &changed))
			require.Empty(t, changed.Findings, "%s changes no finding of another merchant", call.path)
		}

		// Nor do its lists name them.
		for _, list := range []string{"/v1/merchant/findings?limit=100", "/v1/merchant/findings?limit=100&type=pull.*", "/v1/merchant/pending-actions/proposals?limit=100"} {
			status, raw := a.request(t, http.MethodGet, list, betaStaff, nil)
			require.Equal(t, http.StatusOK, status, "%s: %s", list, raw)
			for _, id := range ids {
				require.NotContains(t, string(raw), id.String(), list)
			}
		}

		for _, id := range ids {
			after, err := invoke[*billing.Finding](t.Context(), a.alpha, "GetFinding", id)
			require.NoError(t, err)
			require.Equal(t, before[id], *after, "another merchant's calls leave the finding as it was")
		}
		sent, queued := refundsAsked(t, a, p)
		require.Zero(t, queued, "no refund is queued")
		require.Zero(t, sent, "no refund reaches NMI")
		require.Zero(t, p.refundedTotal(t))
	})
}

func TestRefundApprovals(t *testing.T) {
	t.Run("OR-J20-S203/a-refund-approved-twice-or-after-its-refund-refunds-once", func(t *testing.T) {
		approve := func(a *authorityWorld, person, key string, proposal billing.FindingID) (int, []byte, error) {
			return a.do(t.Context(), http.MethodPost, "/v1/merchant/pending-actions/proposals/approve", person,
				billing.ApproveProposalsParams{IDs: []billing.FindingID{proposal}, Notes: "charged after the cancel"}, map[string]string{"Idempotency-Key": key})
		}
		approvers := func(a *authorityWorld) (string, string) {
			perms := []billing.Permission{billing.MerchantPendingActionsRead, billing.MerchantPendingActionsManage, billing.MerchantConfigRead, billing.MerchantConfigManage,
				billing.MerchantCustomerRead, billing.MerchantCustomerManage}
			return consoleStaff(t, a, "approver-one", perms...), consoleStaff(t, a, "approver-two", perms...)
		}

		t.Run("proposal-twice-at-once", func(t *testing.T) {
			a, p, proposal, _ := refundProposal(t)
			one, two := approvers(a)
			type answer struct {
				status int
				raw    []byte
				err    error
			}
			answers := make([]answer, 2)
			start := make(chan struct{})
			var wg sync.WaitGroup
			for i, person := range []string{one, two} {
				wg.Add(1)
				go func() {
					defer wg.Done()
					<-start
					answers[i].status, answers[i].raw, answers[i].err = approve(a, person, []string{"approval-one", "approval-two"}[i], proposal)
				}()
			}
			close(start)
			wg.Wait()
			outcomes := map[billing.ProposalOutcome]int{}
			for _, got := range answers {
				require.NoError(t, got.err)
				require.Equal(t, http.StatusOK, got.status, string(got.raw))
				var res billing.ProposalResults
				require.NoError(t, json.Unmarshal(got.raw, &res))
				require.Len(t, res.Data, 1)
				outcomes[res.Data[0].Outcome]++
			}
			require.Equal(t, map[billing.ProposalOutcome]int{billing.ProposalApproved: 1, billing.ProposalAlreadyResolved: 1}, outcomes)
			_, queued := refundsAsked(t, a, p)
			require.Equal(t, 1, queued, "one refund is queued")
			refundsRun(t, a, p, 1000)
			sent, queued := refundsAsked(t, a, p)
			require.Equal(t, 1, sent, "NMI is asked once")
			require.Equal(t, 1, queued)
		})

		t.Run("recommendation-twice-at-once", func(t *testing.T) {
			a, p, _, payment := refundProposal(t)
			issue := raiseRecommendation(t, a, "ownership:refund", recommend.CancelAndRefundRec(billing.SubscriptionID{}, payment.ID))
			one, two := approvers(a)
			statuses := make([]int, 2)
			errs := make([]error, 2)
			start := make(chan struct{})
			var wg sync.WaitGroup
			for i, person := range []string{one, two} {
				wg.Add(1)
				go func() {
					defer wg.Done()
					<-start
					statuses[i], _, errs[i] = a.do(t.Context(), http.MethodPost, "/v1/merchant/findings/"+issue.String()+"/resolve", person,
						billing.ResolveFindingParams{Outcome: billing.FindingApprove, SubjectKey: "ownership:refund", Notes: "charged twice"})
				}()
			}
			close(start)
			wg.Wait()
			require.NoError(t, errs[0])
			require.NoError(t, errs[1])
			require.Contains(t, statuses, http.StatusOK, "one approval refunds")
			_, queued := refundsAsked(t, a, p)
			require.Equal(t, 1, queued, "one refund is queued")
			refundsRun(t, a, p, 1000)
			sent, _ := refundsAsked(t, a, p)
			require.Equal(t, 1, sent, "NMI is asked once")
		})

		t.Run("proposal-after-its-refund", func(t *testing.T) {
			a, p, proposal, payment := refundProposal(t)
			_, err := a.alpha.Payments().Refund(t.Context(), "refunded-first", payment.ID, billing.RefundPaymentParams{Full: true, Reason: "Refunded by support"})
			require.NoError(t, err)
			refundsRun(t, a, p, 1000)
			one, _ := approvers(a)
			status, raw, err := approve(a, one, "approval-after-refund", proposal)
			require.NoError(t, err)
			require.Equal(t, http.StatusOK, status, string(raw))
			var res billing.ProposalResults
			require.NoError(t, json.Unmarshal(raw, &res))
			require.Len(t, res.Data, 1)
			got := res.Data[0]
			require.Contains(t, []billing.ProposalOutcome{billing.ProposalApproved, billing.ProposalSuperseded, billing.ProposalAlreadyResolved}, got.Outcome, "%+v", got)
			if got.Outcome == billing.ProposalApproved {
				require.NotEqual(t, "queued", got.Execution["refund"], "nothing remains to refund: %v", got.Execution)
			}
			sent, queued := refundsAsked(t, a, p)
			require.Equal(t, 1, queued, "only the support refund is queued")
			require.Equal(t, 1, sent, "NMI is asked once")
			require.EqualValues(t, 1000, p.refundedTotal(t))
		})
	})
}
