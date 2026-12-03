//go:build integration

package critical_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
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

// refundIncident is alice's paid NMI membership canceled, its charge raised
// as alpha's charge-after-cancel incident the way a provider read raises one:
// its refund_charge action refunds the charge. Destructive actions are armed.
func refundIncident(t *testing.T) (*authorityWorld, *nmiJournal, billing.IncidentID, billing.Payment) {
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
		return reconcile.RaiseRefundAfterCancel(ctx, rt.DB, current, payment.TransactionID)
	}))
	incident := onlyIncident(t, a.world, incidents.PullChargeAfterCancel)
	require.Equal(t, []string{string(incidents.ActionRefundCharge)}, incident.Actions)
	return a, p, incident.ID, payment
}

// customerPayment is the customer's one payment.
func customerPayment(t *testing.T, a *authorityWorld, customer billing.CustomerID) billing.Payment {
	t.Helper()
	payments, err := invoke[*billing.ListPage[billing.Payment]](t.Context(), a.alpha, "ListPayments", billing.PaymentListParams{CustomerID: customer})
	require.NoError(t, err)
	require.Len(t, payments.Items, 1)
	return payments.Items[0]
}

// subscriptionPayment is the subscription's one payment.
func subscriptionPayment(t *testing.T, a *authorityWorld, sub *billing.Subscription) billing.Payment {
	t.Helper()
	payments, err := invoke[*billing.ListPage[billing.Payment]](t.Context(), a.alpha, "ListPayments", billing.PaymentListParams{CustomerID: sub.CustomerID, SubscriptionID: sub.ID})
	require.NoError(t, err)
	require.Len(t, payments.Items, 1)
	return payments.Items[0]
}

// subscriptionAccess is the access window the subscription's purchase
// granted.
func subscriptionAccess(t *testing.T, a *authorityWorld, sub *billing.Subscription) billing.ProductAccessID {
	t.Helper()
	windows, err := invoke[*billing.ListPage[billing.ProductAccessGrant]](t.Context(), a.alpha, "ListProductAccess",
		billing.ProductAccessListParams{CustomerIDs: []billing.CustomerID{sub.CustomerID}, ProductIDs: []billing.ProductID{sub.ProductID}})
	require.NoError(t, err)
	require.NotEmpty(t, windows.Items)
	return windows.Items[0].ID
}

// refundAction approves incident's refund_charge as person.
func refundAction(t *testing.T, a *authorityWorld, person string, incident billing.IncidentID) (int, []byte, error) {
	return a.do(t.Context(), http.MethodPost, "/v1/merchant/incidents/"+incident.String()+"/actions/refund_charge", person,
		billing.IncidentActionParams{Reason: "charged after the cancel"}, nil)
}

// refundedAtNMI refunds sale at NMI itself, as a person in NMI's dashboard
// does: OpenRails learns of it only by reading NMI.
func refundedAtNMI(t *testing.T, p *nmiJournal, sale string) {
	t.Helper()
	form := url.Values{"security_key": {"critical-nmi-key"}, "type": {"refund"}, "transactionid": {sale}}
	req := httptest.NewRequest(http.MethodPost, "https://secure.nmi.com/api/transact.php", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	out := httptest.NewRecorder()
	p.core.ServeHTTP(out, req)
	require.Contains(t, out.Body.String(), "response=1", "NMI refunds the sale")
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
	t.Run("OR-J01-S62/another-merchants-staff-reach-no-incident-or-action-and-refund-nothing", func(t *testing.T) {
		a, p, refund, payment := refundIncident(t)
		issue := raiseRecommendation(t, a, "ownership:refund", recommend.RefundChargeRec(payment.ID, 0, billing.RefundDuplicate))
		ids := []billing.IncidentID{refund, issue}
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
				{"resolve", billing.ResolveIncidentParams{Reason: "handled"}},
				{"dismiss", billing.DismissIncidentParams{Item: "ownership:refund", Reason: "not ours"}},
			} {
				status, raw := a.request(t, http.MethodPost, path+"/"+call.verb, betaStaff, call.body)
				require.Equal(t, http.StatusNotFound, status, "%s %s: %s", call.verb, path, raw)
				require.Contains(t, string(raw), `"code":"resource_not_found"`)
			}
			// Its actions take a person: beta's host in person finds none.
			_, err := invoke[*billing.IncidentActionResult](t.Context(), a.beta, "ActOnIncident", id, incidents.ActionRefundCharge,
				billing.IncidentActionParams{Reason: "refund it"})
			requireCode(t, err, billing.CodeResourceNotFound)
		}
		// Nor do its lists name them.
		for _, list := range []string{"/v1/merchant/incidents?limit=100", "/v1/merchant/incidents?limit=100&type=pull.*"} {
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
		// ids reads named records and takes no other parameter.
		list := func(token, query string) (int, []byte) {
			return a.request(t, http.MethodGet, "/v1/merchant/incidents?"+query, token, nil)
		}

		// The route's root: permission in the root scope reads the
		// deployment's incidents, and one by its id.
		status, raw := list(root, "limit=100&scope=deployment")
		require.Equal(t, http.StatusOK, status, string(raw))
		var page billing.ListPage[billing.Incident]
		require.NoError(t, json.Unmarshal(raw, &page))
		require.Len(t, page.Items, 1)
		require.Equal(t, id, page.Items[0].ID)
		require.True(t, page.Items[0].Deployment)
		status, raw = a.request(t, http.MethodGet, "/v1/merchant/incidents/"+id.String(), root, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		status, raw = list(root, "limit=100")
		require.Equal(t, http.StatusOK, status, string(raw))
		require.NotContains(t, string(raw), id.String(), "the merchant's list holds only the merchant's")

		// The merchant: permission alone reaches none of it.
		status, raw = list(staff, "limit=100&scope=deployment")
		require.Equal(t, http.StatusForbidden, status, string(raw))
		require.Contains(t, string(raw), `"code":"permission_required"`)
		for _, query := range []string{"limit=100", "limit=100&state=resolved", "limit=100&include_snoozed=true", "limit=100&type=" + incidents.ReplicasDisagree, "ids=" + id.String()} {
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
		// ids reads named records and takes no other parameter.
		for _, query := range []string{"limit=100", "limit=100&state=resolved", "limit=100&state=dismissed", "limit=100&include_snoozed=true", "limit=100&type=" + incidents.OperationUnsettled, "ids=" + incident.ID.String()} {
			status, raw := a.request(t, http.MethodGet, "/v1/merchant/incidents?"+query, betaStaff, nil)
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
	t.Run("OR-J20-S204/a-refund-action-re-reads-refunds-once-names-its-approver-and-clears", func(t *testing.T) {
		a, p, incident, payment := refundIncident(t)
		person := consoleStaff(t, a, "refunding-person", billing.MerchantConfigManage, billing.MerchantCustomerManage)
		// Its Query API reads are searches, not recorded calls.
		searched := func() int {
			n := 0
			for _, form := range p.core.Searches() {
				if strings.Contains(form.Get("transaction_id"), payment.TransactionID) {
					n++
				}
			}
			return n
		}
		reads := searched()
		status, raw, err := refundAction(t, a, person, incident)
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, status, string(raw))
		var out billing.IncidentActionResult
		require.NoError(t, json.Unmarshal(raw, &out))
		require.Len(t, out.Done, 1)
		require.Equal(t, "payment:"+payment.ID.UUID().String(), out.Done[0].Key)
		require.Greater(t, searched(), reads, "the charge is read back at NMI before the refund")
		// Its refund runs through the operations ledger, once.
		if out.Done[0].Outcome == billing.IncidentActionQueued {
			refundsRun(t, a, p, 1000)
		}
		sent, queued := refundsAsked(t, a, p)
		require.Equal(t, 1, sent, "NMI is asked once")
		require.Equal(t, 1, queued)
		require.EqualValues(t, 1000, p.refundedTotal(t))
		// The item records who approved it and clears once the refund
		// completed: the incident resolves as theirs.
		items, err := invoke[*billing.ListPage[billing.IncidentItem]](t.Context(), a.alpha, "ListIncidentItems", incident, billing.IncidentItemListParams{IncludeCleared: true})
		require.NoError(t, err)
		require.Len(t, items.Items, 1)
		item := items.Items[0]
		require.NotNil(t, item.Action)
		require.Equal(t, string(incidents.ActionRefundCharge), *item.Action)
		require.NotNil(t, item.ActedBy)
		require.NotNil(t, item.ClearedAt, "the item clears once its refund completed")
		eventually(t, func() bool {
			f, err := invoke[*billing.Incident](t.Context(), a.alpha, "GetIncident", incident)
			return err == nil && f.State == billing.IncidentResolved && f.ResolvedBy != nil && *f.ResolvedBy == *item.ActedBy
		}, 10*time.Second, 50*time.Millisecond, "the incident resolves as the approver's")
		// Approved again, it refunds nothing more.
		status, raw, err = refundAction(t, a, person, incident)
		require.NoError(t, err)
		require.Equal(t, http.StatusConflict, status, string(raw))
		sent, queued = refundsAsked(t, a, p)
		require.Equal(t, 1, sent)
		require.Equal(t, 1, queued)
	})
	t.Run("OR-J20-S205/a-refund-action-after-the-charge-was-refunded-at-the-psp-sends-nothing", func(t *testing.T) {
		a, p, incident, payment := refundIncident(t)
		// Someone refunds it in NMI's dashboard: only a read of NMI shows it.
		refundedAtNMI(t, p, payment.TransactionID)
		person := consoleStaff(t, a, "refunding-person", billing.MerchantConfigManage, billing.MerchantCustomerManage)
		status, raw, err := refundAction(t, a, person, incident)
		require.NoError(t, err)
		require.Equal(t, http.StatusConflict, status, string(raw))
		require.Contains(t, string(raw), `"code":"incident_facts_moved"`)
		sent, queued := refundsAsked(t, a, p)
		require.Equal(t, 1, sent, "only the dashboard's refund reached NMI")
		require.Zero(t, queued, "OpenRails queued no refund")
		f, err := invoke[*billing.Incident](t.Context(), a.alpha, "GetIncident", incident)
		require.NoError(t, err)
		require.Equal(t, billing.IncidentOpen, f.State, "refused, it stays open for its next read")
		items, err := invoke[*billing.ListPage[billing.IncidentItem]](t.Context(), a.alpha, "ListIncidentItems", incident, billing.IncidentItemListParams{})
		require.NoError(t, err)
		require.Len(t, items.Items, 1)
		require.Nil(t, items.Items[0].Action, "nothing was approved")
	})
	t.Run("OR-J20-S206/an-action-acts-on-its-named-items-own-recommendation-never-another-items", func(t *testing.T) {
		a, p := newNMIWorld(t)
		armDestructive(t, a, true)
		subA := buyNMIEngine(t, a, p, a.aliceToken, "owned-a", "1111")
		subB := buyNMIEngine(t, a, p, a.bobToken, "owned-b", "2222")
		// Customer A's item recommends cancel_and_refund, customer B's,
		// raised after it, refund_charge: the incident's evidence is B's.
		itemA, itemB := "ownership:"+subA.CustomerID.String()+":a", "ownership:"+subB.CustomerID.String()+":b"
		incident := raiseRecommendation(t, a, itemA, recommend.CancelAndRefundRec(subA.ID, customerPayment(t, a, subA.CustomerID).ID))
		require.Equal(t, incident, raiseRecommendation(t, a, itemB, recommend.RefundChargeRec(customerPayment(t, a, subB.CustomerID).ID, 0, billing.RefundDuplicate)))
		person := consoleStaff(t, a, "refunding-person", billing.MerchantConfigManage, billing.MerchantCustomerManage)

		// A refund_charge naming A finds no refund A recommends: refused,
		// nothing sent.
		status, raw := actOn(t, a, person, incident, incidents.ActionRefundCharge, billing.IncidentActionParams{Items: []string{itemA}, Reason: "refund A"})
		require.Equal(t, http.StatusUnprocessableEntity, status, string(raw))
		require.Contains(t, string(raw), `"code":"incident_not_actionable"`)
		sent, queued := refundsAsked(t, a, p)
		require.Zero(t, sent, "no refund reaches NMI")
		require.Zero(t, queued, "no refund is queued")
		subscriptionState(t, a, subA.ID, "active")
		subscriptionState(t, a, subB.ID, "active")
		items, err := invoke[*billing.ListPage[billing.IncidentItem]](t.Context(), a.alpha, "ListIncidentItems", incident, billing.IncidentItemListParams{IncludeCleared: true})
		require.NoError(t, err)
		require.Len(t, items.Items, 2)
		for _, item := range items.Items {
			require.Nil(t, item.Action, "%s: nothing was approved", item.Key)
			require.Nil(t, item.ClearedAt, "%s stays open", item.Key)
		}
	})
	t.Run("OR-J20-S207/a-stripe-refund-action-re-reads-the-charge-behind-an-invoice-recorded-payment", func(t *testing.T) {
		a, accounts, sub := stripeMembership(t)
		armDestructive(t, a, true)
		stripe := accounts.accounts["sk_test_old"].core
		// Stripe's invoice recorded the membership's charge: the payment
		// names the invoice, its charge in its metadata.
		payment := customerPayment(t, a, sub.CustomerID)
		require.True(t, strings.HasPrefix(payment.TransactionID, "in_"), payment.TransactionID)
		incident := raiseRecommendationOn(t, a, incidents.ChargeUnexpected, "payment:"+payment.ID.UUID().String(), recommend.RefundChargeRec(payment.ID, 0, billing.RefundOther))
		person := consoleStaff(t, a, "refunding-person", billing.MerchantConfigManage, billing.MerchantCustomerManage)
		status, raw := actOn(t, a, person, incident, incidents.ActionRefundCharge, billing.IncidentActionParams{Reason: "refund the membership"})
		require.Equal(t, http.StatusOK, status, string(raw))
		require.False(t, accounts.read("sk_test_old", "/v1/charges/"+payment.TransactionID), "the invoice is no charge to read")
		fleet := startFleet(t, a.world)
		eventually(t, func() bool {
			wakeJobs(t, fleet, "openrails.provider_operation")
			return len(stripe.Submitted("/v1/refunds")) == 1
		}, time.Minute, 50*time.Millisecond, "Stripe refunds the charge once")
		eventually(t, func() bool {
			charge, err := a.alpha.Payments().Get(t.Context(), payment.ID)
			return err == nil && charge.AmountRefunded == charge.Amount
		}, time.Minute, 50*time.Millisecond, "the membership's charge is refunded")
	})
	t.Run("OR-J20-S208/a-duplicate-purchases-cancel-and-refund-after-the-kept-one-ended-sends-nothing", func(t *testing.T) {
		a, p := newNMIWorld(t)
		armDestructive(t, a, true)
		kept := buyNMIEngine(t, a, p, a.aliceToken, "owned-kept", "1111")
		dup := buyNMIEngine(t, a, p, a.aliceToken, "owned-again", "1111")
		item := "ownership:" + dup.CustomerID.String() + ":owned"
		incident := raiseRecommendation(t, a, item, recommend.CancelAndRefundRec(dup.ID, subscriptionPayment(t, a, dup).ID).Keeping(subscriptionAccess(t, a, kept).UUID().String()))
		// The purchase the item keeps ends with its access before anyone acts.
		status, raw := a.request(t, http.MethodPost, "/v1/admin/subscriptions/"+kept.ID.String()+"/cancel", a.alphaKey.Secret, map[string]any{"reason": "Customer left", "revoke_access": true})
		require.Equal(t, http.StatusOK, status, string(raw))
		person := consoleStaff(t, a, "refunding-person", billing.MerchantConfigManage, billing.MerchantCustomerManage)
		status, raw = actOn(t, a, person, incident, incidents.ActionCancelAndRefund, billing.IncidentActionParams{Reason: "bought twice"})
		require.Equal(t, http.StatusConflict, status, string(raw))
		require.Contains(t, string(raw), `"code":"incident_facts_moved"`)
		subscriptionState(t, a, dup.ID, "active")
		sent, queued := refundsAsked(t, a, p)
		require.Zero(t, sent, "no refund reaches NMI")
		require.Zero(t, queued, "no refund is queued")
		items, err := invoke[*billing.ListPage[billing.IncidentItem]](t.Context(), a.alpha, "ListIncidentItems", incident, billing.IncidentItemListParams{})
		require.NoError(t, err)
		require.Len(t, items.Items, 1)
		require.Nil(t, items.Items[0].Action, "nothing was approved")
	})
	t.Run("OR-J20-S209/a-batch-acts-on-none-when-one-items-facts-moved-and-a-retry-answers-what-it-did", func(t *testing.T) {
		a, p := newNMIWorld(t)
		armDestructive(t, a, true)
		subA := buyNMIEngine(t, a, p, a.aliceToken, "batch-a", "1111")
		subB := buyNMIEngine(t, a, p, a.bobToken, "batch-b", "2222")
		payA, payB := subscriptionPayment(t, a, subA), subscriptionPayment(t, a, subB)
		itemA, itemB := "ownership:"+subA.CustomerID.String()+":a", "ownership:"+subB.CustomerID.String()+":b"
		incident := raiseRecommendation(t, a, itemA, recommend.RefundChargeRec(payA.ID, 0, billing.RefundDuplicate))
		require.Equal(t, incident, raiseRecommendation(t, a, itemB, recommend.RefundChargeRec(payB.ID, 0, billing.RefundDuplicate)))
		// B is refunded in NMI's dashboard first.
		refundedAtNMI(t, p, payB.TransactionID)
		person := consoleStaff(t, a, "refunding-person", billing.MerchantConfigManage, billing.MerchantCustomerManage)
		both := billing.IncidentActionParams{Items: []string{itemA, itemB}, Reason: "charged twice"}

		// Every item is re-checked before any is acted on: B's moved, so A
		// is not refunded either.
		status, raw := actOn(t, a, person, incident, incidents.ActionRefundCharge, both)
		require.Equal(t, http.StatusConflict, status, string(raw))
		require.Contains(t, string(raw), `"code":"incident_facts_moved"`)
		require.Contains(t, string(raw), "nothing was sent")
		sent, queued := refundsAsked(t, a, p)
		require.Equal(t, 1, sent, "only the dashboard's refund reached NMI")
		require.Zero(t, queued)

		// A alone refunds; named again, it answers what it did and refunds
		// nothing more.
		status, raw = actOn(t, a, person, incident, incidents.ActionRefundCharge, billing.IncidentActionParams{Items: []string{itemA}, Reason: "charged twice"})
		require.Equal(t, http.StatusOK, status, string(raw))
		fleet := startFleet(t, a.world)
		eventually(t, func() bool {
			wakeJobs(t, fleet, "openrails.provider_operation")
			sent, _ := refundsAsked(t, a, p)
			return sent == 2
		}, time.Minute, 50*time.Millisecond, "NMI refunds A")
		settleOperations(t, fleet)
		status, raw = actOn(t, a, person, incident, incidents.ActionRefundCharge, billing.IncidentActionParams{Items: []string{itemA}, Reason: "charged twice"})
		require.Equal(t, http.StatusOK, status, string(raw))
		var again billing.IncidentActionResult
		require.NoError(t, json.Unmarshal(raw, &again))
		require.Len(t, again.Done, 1)
		require.Equal(t, itemA, again.Done[0].Key)
		require.Equal(t, billing.IncidentActionCompleted, again.Done[0].Outcome, "its recorded outcome")
		sent, queued = refundsAsked(t, a, p)
		require.Equal(t, 2, sent, "A is refunded once")
		require.Equal(t, 1, queued)
	})
	t.Run("OR-J20-S203/a-refund-approved-twice-or-after-its-refund-refunds-once", func(t *testing.T) {
		approvers := func(a *authorityWorld) (string, string) {
			perms := []billing.Permission{billing.MerchantConfigRead, billing.MerchantConfigManage, billing.MerchantCustomerRead, billing.MerchantCustomerManage}
			return consoleStaff(t, a, "approver-one", perms...), consoleStaff(t, a, "approver-two", perms...)
		}
		twice := func(t *testing.T, a *authorityWorld, act func(person string) (int, []byte, error)) {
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
					answers[i].status, answers[i].raw, answers[i].err = act(person)
				}()
			}
			close(start)
			wg.Wait()
			ok := 0
			for _, got := range answers {
				require.NoError(t, got.err)
				if got.status == http.StatusOK {
					ok++
					continue
				}
				require.Contains(t, []int{http.StatusBadRequest, http.StatusConflict, http.StatusUnprocessableEntity}, got.status, string(got.raw))
			}
			require.GreaterOrEqual(t, ok, 1, "one approval refunds")
		}

		t.Run("action-twice-at-once", func(t *testing.T) {
			a, p, incident, _ := refundIncident(t)
			twice(t, a, func(person string) (int, []byte, error) { return refundAction(t, a, person, incident) })
			refundsRun(t, a, p, 1000)
			sent, queued := refundsAsked(t, a, p)
			require.Equal(t, 1, sent, "NMI is asked once")
			require.Equal(t, 1, queued)
		})

		t.Run("recommendation-twice-at-once", func(t *testing.T) {
			a, p, _, payment := refundIncident(t)
			issue := raiseRecommendation(t, a, "ownership:refund", recommend.RefundChargeRec(payment.ID, 0, billing.RefundDuplicate))
			twice(t, a, func(person string) (int, []byte, error) {
				return a.do(t.Context(), http.MethodPost, "/v1/merchant/incidents/"+issue.String()+"/actions/refund_charge", person,
					billing.IncidentActionParams{Items: []string{"ownership:refund"}, Reason: "charged twice"}, nil)
			})
			refundsRun(t, a, p, 1000)
			sent, _ := refundsAsked(t, a, p)
			require.Equal(t, 1, sent, "NMI is asked once")
		})

		t.Run("action-after-its-refund", func(t *testing.T) {
			a, p, incident, payment := refundIncident(t)
			_, err := a.alpha.Payments().Refund(t.Context(), "refunded-first", payment.ID, billing.RefundPaymentParams{Full: true, Reason: "Refunded by support"})
			require.NoError(t, err)
			refundsRun(t, a, p, 1000)
			one, _ := approvers(a)
			status, raw, err := refundAction(t, a, one, incident)
			require.NoError(t, err)
			require.Equal(t, http.StatusConflict, status, string(raw))
			require.Contains(t, string(raw), `"code":"incident_facts_moved"`)
			sent, queued := refundsAsked(t, a, p)
			require.Equal(t, 1, queued, "only the support refund is queued")
			require.Equal(t, 1, sent, "NMI is asked once")
			require.EqualValues(t, 1000, p.refundedTotal(t))
		})
	})
}
