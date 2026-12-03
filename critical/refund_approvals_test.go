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
	"github.com/open-rails/authkit"
	"github.com/open-rails/authkit/authtest"
	"github.com/open-rails/authkit/iam"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	embedded "github.com/open-rails/openrails/internal/engine"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/reconcile"
	"github.com/open-rails/openrails/internal/reconcile/recommend"
)

// refundProposal is alice's paid NMI membership canceled, its charge raised
// as alpha's refund proposal the way a provider read raises one: approving it
// queues the charge's full refund. Destructive actions are armed.
func refundProposal(t *testing.T) (*authorityWorld, *nmiJournal, billing.IncidentID, billing.Payment) {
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
	proposal := onlyIncident(t, a.world, incidents.PullChargeAfterCancel)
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
	eventually(t, func() bool {
		wakeJobs(t, fleet, "openrails.provider_operation")
		return p.refundedTotal(t) == cents
	}, time.Minute, 50*time.Millisecond, "NMI refunds %d cents", cents)
	settleOperations(t, fleet)
}

func TestFindingTenancy(t *testing.T) {
	t.Run("OR-J01-S62/another-merchants-staff-reach-no-incident-or-proposal-and-refund-nothing", func(t *testing.T) {
		a, p, proposal, payment := refundProposal(t)
		issue := raiseRecommendation(t, a, "ownership:refund", recommend.CancelAndRefundRec(billing.SubscriptionID{}, payment.ID))
		ids := []billing.IncidentID{proposal, issue}
		everything := []billing.Permission{billing.MerchantConfigRead, billing.MerchantConfigManage, billing.MerchantPendingActionsRead,
			billing.MerchantPendingActionsManage, billing.MerchantCustomerRead, billing.MerchantCustomerManage}
		alphaStaff := consoleStaff(t, a, "alpha-staff", everything...)
		// A person's sign-in binds to the merchant declaring its issuer,
		// alpha here: beta's staff are its owner key, and its host in
		// person on the routes only a person takes.
		betaStaff := a.betaKey.Secret
		before := map[billing.IncidentID]billing.Incident{}
		for _, id := range ids {
			f, err := invoke[*billing.Incident](t.Context(), a.alpha, "GetIncident", id)
			require.NoError(t, err)
			before[id] = *f
		}

		// Each incident route naming one: the merchant's own staff reach it,
		// another merchant's find nothing.
		for _, id := range ids {
			path := "/v1/merchant/incidents/" + id.String()
			for _, read := range []string{path, path + "/items"} {
				status, raw := a.request(t, http.MethodGet, read, alphaStaff, nil)
				require.Equal(t, http.StatusOK, status, "%s: %s", read, raw)
				status, raw = a.request(t, http.MethodGet, read, betaStaff, nil)
				require.Equal(t, http.StatusNotFound, status, "%s: %s", read, raw)
				require.Contains(t, string(raw), `"code":"resource_not_found"`)
			}
			for _, call := range []struct {
				verb string
				body any
			}{
				{"resolve", billing.ResolveIncidentParams{Approve: true, Item: "ownership:refund", Reason: "refund it"}},
				{"resolve", billing.ResolveIncidentParams{Approve: true, Reason: "refund it"}},
				{"resolve", billing.ResolveIncidentParams{Reason: "handled"}},
				{"dismiss", billing.DismissIncidentParams{Item: "ownership:refund", Reason: "not ours"}},
			} {
				status, raw := a.request(t, http.MethodPost, path+"/"+call.verb, betaStaff, call.body)
				require.Equal(t, http.StatusNotFound, status, "%s %s: %s", call.verb, path, raw)
				require.Contains(t, string(raw), `"code":"resource_not_found"`)
			}
		}

		// The batch routes decide only the caller's own: another merchant's
		// ids are no proposal of its.
		for _, call := range []struct {
			name string
			args []any
		}{
			{"ApproveProposals", []any{uuid.NewString(), billing.ApproveProposalsParams{IDs: ids, Notes: "refund it"}}},
			{"DismissProposals", []any{billing.DismissProposalsParams{IDs: ids, Notes: "not ours"}}},
			{"ApprovePendingActions", []any{billing.PendingActionDecisionParams{Proposals: ids, Reason: "refund it"}}},
			{"DenyPendingActions", []any{billing.PendingActionDecisionParams{Proposals: ids, Reason: "not ours"}}},
		} {
			_, err := invoke[any](t.Context(), a.beta, call.name, call.args...)
			requireCode(t, err, billing.CodeInvalidParam)
		}
		// Nor do its lists name them.
		for _, list := range []string{"/v1/merchant/incidents?limit=100", "/v1/merchant/incidents?limit=100&type=pull.*", "/v1/merchant/pending-actions/proposals?limit=100"} {
			status, raw := a.request(t, http.MethodGet, list, betaStaff, nil)
			require.Equal(t, http.StatusOK, status, "%s: %s", list, raw)
			for _, id := range ids {
				require.NotContains(t, string(raw), id.String(), list)
			}
		}

		for _, id := range ids {
			after, err := invoke[*billing.Incident](t.Context(), a.alpha, "GetIncident", id)
			require.NoError(t, err)
			same(t, before[id], *after, "another merchant's calls leave the incident as it was")
		}
		sent, queued := refundsAsked(t, a, p)
		require.Zero(t, queued, "no refund is queued")
		require.Zero(t, sent, "no refund reaches NMI")
		require.Zero(t, p.refundedTotal(t))
	})
}

func TestIncidentScopes(t *testing.T) {
	t.Run("OR-J01-S64/the-deployments-incidents-need-the-routes-root-permission", func(t *testing.T) {
		var reader iam.Role
		a := newAuthorityWorldWithAuth(t, func(c *authkit.Config) {
			reader = c.Roles.Root.Role("incident-reader", mustPermission(t, string(billing.RootConfigRead)))
		})
		database := incidentDB(t, a.world)
		row, err := incidents.Raise(t.Context(), database.GenDirectory(), incidents.Incident{Type: incidents.ReplicasDisagree, Merchant: uuid.Nil,
			Action: "run one version on every process", Evidence: []byte(`{"disagree_on":"OpenRails version"}`)})
		require.NoError(t, err)
		id := billing.IncidentID(row.ID)
		user := authtest.NewUser(t, a.auth)
		authtest.GrantRole(t, a.auth, iam.RootGroup(), iam.UserSubject(user.ID), reader)
		root := signIn(t, a.auth, user).AccessToken
		staff := consoleStaff(t, a, "incident-reader", billing.MerchantConfigRead)
		list := func(token, query string) (int, []byte) {
			return a.request(t, http.MethodGet, incidentListURL(query), token, nil)
		}

		// The route's root: permission in the root scope reads the
		// deployment's incidents, and one by its id.
		status, raw := list(root, "&scope=deployment")
		require.Equal(t, http.StatusOK, status, string(raw))
		var page billing.ListPage[billing.Incident]
		require.NoError(t, json.Unmarshal(raw, &page))
		require.Len(t, page.Items, 1)
		require.Equal(t, id, page.Items[0].ID)
		require.True(t, page.Items[0].Deployment)
		status, raw = a.request(t, http.MethodGet, "/v1/merchant/incidents/"+id.String(), root, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		status, raw = list(root, "")
		require.Equal(t, http.StatusOK, status, string(raw))
		require.NotContains(t, string(raw), id.String(), "the merchant's list holds only the merchant's")

		// The merchant: permission alone reaches none of it.
		status, raw = list(staff, "&scope=deployment")
		require.Equal(t, http.StatusForbidden, status, string(raw))
		require.Contains(t, string(raw), `"code":"permission_required"`)
		for _, query := range []string{"", "&state=resolved", "&include_snoozed=true", "&type=" + incidents.ReplicasDisagree, "&ids=" + id.String()} {
			status, raw = list(staff, query)
			require.Equal(t, http.StatusOK, status, "%s: %s", query, raw)
			require.NotContains(t, string(raw), id.String(), "a merchant's list never names the deployment's: %s", query)
		}
		for _, path := range []string{"/v1/merchant/incidents/" + id.String(), "/v1/merchant/incidents/" + id.String() + "/items"} {
			status, raw = a.request(t, http.MethodGet, path, staff, nil)
			require.Equal(t, http.StatusNotFound, status, "%s: %s", path, raw)
			require.Contains(t, string(raw), `"code":"resource_not_found"`)
		}
	})

	t.Run("OR-J01-S65/another-merchants-credential-reaches-no-incident-of-alphas", func(t *testing.T) {
		a := newAuthorityWorld(t)
		database := incidentDB(t, a.world)
		raise(t, a.world, database, incidents.Incident{Type: incidents.OperationUnsettled, Subject: incidents.OperationStuck}, incidents.Item{Key: "operation-1"})
		incident := onlyIncident(t, a.world, incidents.OperationUnsettled)
		before, err := invoke[*billing.Incident](t.Context(), a.alpha, "GetIncident", incident.ID)
		require.NoError(t, err)
		everything := []billing.Permission{billing.MerchantConfigRead, billing.MerchantConfigManage, billing.MerchantCustomerRead, billing.MerchantCustomerManage}
		alphaStaff := consoleStaff(t, a, "alpha-incidents", everything...)
		// A person's sign-in binds to the merchant declaring its issuer,
		// alpha here: beta's staff are its owner key.
		betaStaff := a.betaKey.Secret
		path := "/v1/merchant/incidents/" + incident.ID.String()
		status, raw := a.request(t, http.MethodGet, path, alphaStaff, nil)
		require.Equal(t, http.StatusOK, status, "its own merchant's staff reach it: %s", raw)

		until := a.clock.Now().Add(time.Hour)
		for _, call := range []struct {
			method, path string
			body         any
		}{
			{http.MethodGet, path, nil},
			{http.MethodGet, path + "/items", nil},
			{http.MethodPost, path + "/acknowledge", nil},
			{http.MethodPost, path + "/snooze", billing.SnoozeIncidentParams{Until: &until}},
			{http.MethodPost, path + "/dismiss", billing.DismissIncidentParams{Reason: "not ours"}},
			{http.MethodPost, path + "/dismiss", billing.DismissIncidentParams{Reason: "not ours", Item: "operation-1"}},
			{http.MethodPost, path + "/resolve", billing.ResolveIncidentParams{Reason: "not ours"}},
			{http.MethodPost, path + "/resolve", billing.ResolveIncidentParams{Reason: "not ours", Item: "operation-1"}},
		} {
			status, raw := a.request(t, call.method, call.path, betaStaff, call.body)
			require.Equal(t, http.StatusNotFound, status, "%s %s: %s", call.method, call.path, raw)
			require.Contains(t, string(raw), `"code":"resource_not_found"`)
		}
		for _, query := range []string{"", "&state=resolved", "&state=dismissed", "&include_snoozed=true", "&type=" + incidents.OperationUnsettled, "&ids=" + incident.ID.String()} {
			status, raw := a.request(t, http.MethodGet, incidentListURL(query), betaStaff, nil)
			require.Equal(t, http.StatusOK, status, "%s: %s", query, raw)
			require.NotContains(t, string(raw), incident.ID.String(), "beta's list never names alpha's incident: %s", query)
		}
		after, err := invoke[*billing.Incident](t.Context(), a.alpha, "GetIncident", incident.ID)
		require.NoError(t, err)
		same(t, *before, *after, "another merchant's calls leave the incident as it was")
		require.Equal(t, []string{"operation-1"}, incidentItems(t, a.alpha, incident.ID))
	})
}

func TestRefundApprovals(t *testing.T) {
	t.Run("OR-J20-S203/a-refund-approved-twice-or-after-its-refund-refunds-once", func(t *testing.T) {
		approve := func(a *authorityWorld, person, key string, proposal billing.IncidentID) (int, []byte, error) {
			return a.do(t.Context(), http.MethodPost, "/v1/merchant/pending-actions/proposals/approve", person,
				billing.ApproveProposalsParams{IDs: []billing.IncidentID{proposal}, Notes: "charged after the cancel"}, map[string]string{"Idempotency-Key": key})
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
					statuses[i], _, errs[i] = a.do(t.Context(), http.MethodPost, "/v1/merchant/incidents/"+issue.String()+"/resolve", person,
						billing.ResolveIncidentParams{Approve: true, Item: "ownership:refund", Reason: "charged twice"})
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

// incidentListURL pages the incident list; ids names records and takes no
// other parameter, limit included.
func incidentListURL(query string) string {
	if ids, ok := strings.CutPrefix(query, "&ids="); ok {
		return "/v1/merchant/incidents?ids=" + ids
	}
	return "/v1/merchant/incidents?limit=100" + query
}
