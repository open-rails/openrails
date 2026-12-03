//go:build integration

package critical_test

import (
	"encoding/json"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/authkit/authtest"
	"github.com/open-rails/authkit/iam"
	"github.com/riverqueue/river"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/forecast"
	"github.com/open-rails/openrails/internal/nmimock"
)

// buyNMIEngine is the customer whose session token is buying a weekly
// OpenRails membership of its own product on NMI, with a new card ending
// last4: OpenRails charges its renewals.
func buyNMIEngine(t *testing.T, a *authorityWorld, p *nmiJournal, token, key, last4 string) *billing.Subscription {
	t.Helper()
	product, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: key, DisplayName: key, Entitlements: []string{key + ":member"}})
	require.NoError(t, err)
	price, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: product.ID, Key: key + "-weekly", Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: 10_000_000, BillingIntervalHours: ptr(7 * 24), AccessDurationHours: ptr(7 * 24)}})
	require.NoError(t, err)
	card := p.core.Tokenize(nmimock.Card{Brand: "visa", Last4: last4})
	input := billing.CreateMyCheckoutSessionParams{Lines: []billing.LineParams{{PriceID: price.ID}}, ExpectedTotal: ptr(int64(10_000_000)), Reusable: ptr(true), Payment: &billing.PaymentParams{Token: card, BillingDetails: billedTo("US", "10001")}}
	status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", token, input, map[string]string{"Idempotency-Key": key})
	require.Equal(t, http.StatusCreated, status, string(raw))
	invoice := paidCheckoutInvoice(t, a, raw)
	require.Equal(t, billing.InvoicePaid, invoice.Status, string(raw))
	require.NotNil(t, invoice.Lines[0].SubscriptionID)
	sub, err := a.alpha.Subscriptions().Get(t.Context(), *invoice.Lines[0].SubscriptionID)
	require.NoError(t, err)
	require.Equal(t, "engine", string(sub.CollectionPolicy))
	return sub
}

// approvedSales counts NMI's approved sales on cards ending last4.
func approvedSales(p *nmiJournal, last4 string) int {
	n := 0
	for _, sale := range p.core.Sales() {
		if sale.Card.Last4 == last4 && sale.Declined == "" {
			n++
		}
	}
	return n
}

// intentRow is one provider operation as the ledger holds it.
type intentRow struct {
	ID           uuid.UUID
	Type, Status string
	Subscription *uuid.UUID
	Amount       *string
}

func merchantIntents(t *testing.T, a *authorityWorld) map[uuid.UUID]intentRow {
	t.Helper()
	rows, err := a.pool.Query(t.Context(), "SELECT id, intent_type, status, subscription_id, payload->'renewal'->>'amount' FROM "+pgx.Identifier{a.schema, "provider_intents"}.Sanitize()+
		" WHERE merchant_id = $1", a.alpha.MerchantID().UUID())
	require.NoError(t, err)
	defer rows.Close()
	out := map[uuid.UUID]intentRow{}
	for rows.Next() {
		var r intentRow
		require.NoError(t, rows.Scan(&r.ID, &r.Type, &r.Status, &r.Subscription, &r.Amount))
		out[r.ID] = r
	}
	require.NoError(t, rows.Err())
	return out
}

// ledgerFootprint is what a write anywhere in the merchant's book would
// change. A held operation's own park is the runner's, not a forecast's.
func ledgerFootprint(t *testing.T, a *authorityWorld) string {
	t.Helper()
	var out []string
	for _, table := range []string{"provider_intents", "eventlog_events", "operator_findings", "payments", "invoices", "subscription_changes"} {
		var n int64
		require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+pgx.Identifier{a.schema, table}.Sanitize()+" WHERE merchant_id = $1", a.alpha.MerchantID().UUID()).Scan(&n))
		out = append(out, table+"="+strconv.FormatInt(n, 10))
	}
	var versions int64
	require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT COALESCE(sum(row_version), 0) FROM "+pgx.Identifier{a.schema, "subscriptions"}.Sanitize()+" WHERE merchant_id = $1", a.alpha.MerchantID().UUID()).Scan(&versions))
	var controls string
	require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT writes || '/' || rebills_held || '/' || destructive_armed FROM "+pgx.Identifier{a.schema, "merchants"}.Sanitize()+" WHERE id = $1", a.alpha.MerchantID().UUID()).Scan(&controls))
	return strings.Join(append(out, "row_versions="+strconv.FormatInt(versions, 10), "controls="+controls), " ")
}

// providerWrites counts what NMI was asked to change: sales attempted, and
// the schedule's deletes and updates.
func providerWrites(p *nmiJournal, schedule string) int {
	return len(p.core.Sales()) + p.core.ScheduleDeletes(schedule) + len(p.core.ScheduleUpdates(schedule))
}

// dunToEnd declines every one of the NMI schedule's dunning retries until its
// dunning fails and the subscription ends.
func dunToEnd(t *testing.T, n *nmiEnds, fleet *river.Client[pgx.Tx]) {
	t.Helper()
	for range 12 {
		cur, err := n.a.alpha.Subscriptions().Get(t.Context(), n.sub.ID)
		require.NoError(t, err)
		if cur.Status == billing.SubscriptionCanceled {
			return
		}
		require.NotNil(t, cur.Dunning, "status %s", cur.Status)
		require.NotNil(t, cur.Dunning.NextRetryAt)
		n.a.clock.Advance(cur.Dunning.NextRetryAt.Sub(n.a.clock.Now()) + time.Minute)
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		wakeOperations(t, fleet)
		require.Eventually(t, func() bool {
			next, err := n.a.alpha.Subscriptions().Get(t.Context(), n.sub.ID)
			return err == nil && (next.Status == billing.SubscriptionCanceled || next.Dunning != nil && next.Dunning.Attempts > cur.Dunning.Attempts)
		}, 20*time.Second, 20*time.Millisecond, "the retry is counted")
	}
	t.Fatal("dunning never ended the schedule")
}

// unheld are the forecast's items that would happen but its messages, as
// category/kind/subject.
func unheld(f *billing.Forecast) []string {
	var out []string
	for _, it := range f.Items {
		if it.Held != nil || it.Category == billing.ForecastMessage {
			continue
		}
		subject := ""
		switch {
		case it.Intent != nil:
			subject = it.Intent.String()
		case it.SubscriptionID != nil:
			subject = it.SubscriptionID.String()
		}
		out = append(out, string(it.Category)+"/"+it.Kind+"/"+subject)
	}
	slices.Sort(out)
	return out
}

func forecastItem(t *testing.T, f *billing.Forecast, category billing.ForecastCategory, subject billing.SubscriptionID) billing.ForecastItem {
	t.Helper()
	for _, it := range f.Items {
		if it.Category == category && it.Held == nil && it.SubscriptionID != nil && *it.SubscriptionID == subject {
			return it
		}
	}
	t.Fatalf("no %s of %s in the forecast", category, subject)
	return billing.ForecastItem{}
}

func TestForecast(t *testing.T) {
	t.Run("OR-J06-S93/a-held-merchant-forecasts-exactly-what-releasing-it-then-does", func(t *testing.T) {
		// Alice's imported NMI schedule fails dunning while the merchant is
		// armed: it ends, and its schedule's delete is queued. Disarmed from
		// then, the delete waits.
		n := newNMIEnds(t)
		a, p := n.a, n.p
		fleet := startFleet(t, a.world)
		n.declineRenewal(t, fleet, "202")
		subscriptionState(t, a, n.sub.ID, "past_due")
		dunToEnd(t, n, fleet)
		armDestructive(t, a, false)
		require.Equal(t, 1, n.intents(t, "nmi_delete_subscription", "pending"), "the ended schedule's delete is queued")

		// Three OpenRails memberships on NMI: alice's card will be refused
		// at her first one's renewal, bob's renewal declined.
		wait := buyNMIEngine(t, a, p, a.aliceToken, "forecast-wait", "1111")
		a.clock.Advance(48 * time.Hour)
		retry := buyNMIEngine(t, a, p, a.bobToken, "forecast-retry", "2222")
		a.clock.Advance(25 * time.Hour)
		renewal := buyNMIEngine(t, a, p, a.aliceToken, "forecast-renewal", "1111")

		p.core.SetDecline("1111", "222")
		a.clock.Advance(wait.CurrentPeriodEndsAt.Sub(a.clock.Now()) + time.Minute)
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		settleOperations(t, fleet)
		subscriptionState(t, a, wait.ID, "awaiting_method")
		p.core.SetDecline("1111", "")

		p.core.SetDecline("2222", "202")
		a.clock.Advance(retry.CurrentPeriodEndsAt.Sub(a.clock.Now()) + time.Minute)
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		settleOperations(t, fleet)
		declined := subscriptionState(t, a, retry.ID, "past_due")
		require.NotNil(t, declined.Dunning.NextRetryAt)
		p.core.SetDecline("2222", "")

		// The owner's brake: readonly, rebills held, destructive disarmed.
		// Then the wait runs out, the retry and the renewal fall due.
		setPosture(t, a, "readonly")
		setControl(t, a.world, "rebills_held", true, a.alpha.MerchantID())
		at := wait.CurrentPeriodEndsAt.Add(72 * time.Hour)
		for _, due := range []time.Time{*declined.Dunning.NextRetryAt, *renewal.CurrentPeriodEndsAt} {
			if due.After(at) {
				at = due
			}
		}
		at = at.Add(time.Hour)
		require.True(t, at.Before(retry.CurrentPeriodEndsAt.Add(72*time.Hour)), "the retry's case is still open")
		a.clock.Advance(at.Sub(a.clock.Now()))

		before, writes := ledgerFootprint(t, a), providerWrites(p, n.schedule)
		f, err := invoke[*billing.Forecast](t.Context(), a.alpha, "GetForecast", billing.ForecastParams{})
		require.NoError(t, err)
		var table strings.Builder
		require.NoError(t, forecast.WriteTable(&table, *f))
		t.Log("\n" + table.String())
		require.Equal(t, before, ledgerFootprint(t, a), "a forecast writes nothing")
		require.Equal(t, writes, providerWrites(p, n.schedule), "a forecast asks no provider for anything")

		pending, err := invoke[*billing.ListPage[billing.PendingAction]](t.Context(), a.alpha, "ListPendingActions", billing.PendingActionListParams{PendingActionFilter: billing.PendingActionFilter{Type: "nmi_delete_subscription"}})
		require.NoError(t, err)
		require.Len(t, pending.Items, 1)
		deleteID := pending.Items[0].ID
		require.Equal(t, []string{
			"charge/engine_renewal/" + renewal.ID.String(),
			"charge/engine_retry/" + retry.ID.String(),
			"end/awaiting_method_expired/" + wait.ID.String(),
			"provider_write/nmi_delete_subscription/" + deleteID.String(),
		}, unheld(f), "with its controls open, the merchant would charge two renewals, end the wait and delete the schedule: %+v", f.Items)
		for _, sub := range []*billing.Subscription{renewal, retry} {
			charge := forecastItem(t, f, billing.ForecastCharge, sub.ID)
			require.NotNil(t, charge.Amount)
			require.EqualValues(t, 10_000_000, *charge.Amount)
			require.Equal(t, catalog.Currency("USD"), *charge.Currency)
			require.NotNil(t, charge.PaymentMethod)
			require.Equal(t, []billing.PendingActionBlocker{billing.BlockerReadonly, billing.BlockerRebillsHeld}, charge.Blockers)
		}
		end := forecastItem(t, f, billing.ForecastEnd, wait.ID)
		require.Equal(t, []billing.PendingActionBlocker{billing.BlockerReadonly, billing.BlockerDestructiveDisarmed}, end.Blockers)
		require.Equal(t, []billing.PendingActionBlocker{billing.BlockerReadonly, billing.BlockerDestructiveDisarmed}, pending.Items[0].Blockers)
		var ended []string
		for _, it := range f.Items {
			if it.Category == billing.ForecastMessage && it.SubscriptionID != nil {
				ended = append(ended, it.Kind+"/"+it.SubscriptionID.String())
			}
		}
		require.Contains(t, ended, "premium_ended/"+wait.ID.String(), "ending the wait tells its customer")
		var charged *billing.ForecastTotal
		for i, total := range f.Totals {
			if total.Category == billing.ForecastCharge {
				charged = &f.Totals[i]
			}
		}
		require.NotNil(t, charged)
		require.Equal(t, 2, charged.Count)
		require.EqualValues(t, 20_000_000, *charged.Amount)

		// Released, the passes do exactly that.
		known := merchantIntents(t, a)
		setPosture(t, a, "full")
		setControl(t, a.world, "rebills_held", false, a.alpha.MerchantID())
		armDestructive(t, a, true)
		renewals, retries := approvedSales(p, "1111"), approvedSales(p, "2222")
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		wakeOperations(t, fleet)
		settleOperations(t, fleet)
		require.Eventually(t, func() bool { return !p.core.ScheduleLive(n.schedule) }, 20*time.Second, 20*time.Millisecond, "the queued delete is sent")
		subscriptionState(t, a, wait.ID, "canceled")
		require.Eventually(t, func() bool {
			return approvedSales(p, "1111") == renewals+1 && approvedSales(p, "2222") == retries+1
		}, 20*time.Second, 20*time.Millisecond, "each forecast charge is made once")

		after := merchantIntents(t, a)
		require.Equal(t, "succeeded", after[deleteID.UUID()].Status)
		var queued []string
		for id, row := range after {
			if _, ok := known[id]; ok {
				continue
			}
			require.NotNil(t, row.Subscription)
			queued = append(queued, row.Type+"/"+billing.SubscriptionID(*row.Subscription).String())
			require.NotNil(t, row.Amount)
			require.Equal(t, "10000000", *row.Amount, "the charge is the amount forecast")
		}
		slices.Sort(queued)
		want := []string{"subscription_collection/" + renewal.ID.String(), "subscription_collection/" + retry.ID.String()}
		slices.Sort(want)
		require.Equal(t, want, queued, "release queues exactly the forecast charges")
		for _, sub := range []*billing.Subscription{renewal, retry} {
			subscriptionState(t, a, sub.ID, "active")
		}
		var notified int
		require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT count(*) FROM "+pgx.Identifier{a.schema, "eventlog_events"}.Sanitize()+
			" WHERE merchant_id = $1 AND source = 'notification' AND event_type = 'premium_ended' AND data->>'subscription_id' = $2", a.alpha.MerchantID().UUID(), wait.ID.String()).Scan(&notified))
		require.Equal(t, 1, notified, "and the forecast message")
	})
}

// pendingWorld is alpha at writes limited with three waiting system charges:
// alice's and bob's OpenRails renewals on NMI, and the recovery of alice's
// NMI schedule's declined rebill.
type pendingWorld struct {
	a          *authorityWorld
	p          *nmiJournal
	fleet      *river.Client[pgx.Tx]
	alice, bob *billing.Subscription
	schedule   *billing.Subscription
}

func newPendingWorld(t *testing.T) *pendingWorld {
	t.Helper()
	a, p := newNMIWorld(t)
	w := &pendingWorld{a: a, p: p}
	w.schedule = nmiMembershipOn(t, a, p, catalog.Field[int]{})
	w.alice = buyNMIEngine(t, a, p, a.aliceToken, "pending-alice", "1111")
	w.bob = buyNMIEngine(t, a, p, a.bobToken, "pending-bob", "2222")
	setPosture(t, a, "limited")
	w.fleet = startFleet(t, a.world)
	vault := p.core.Schedule(*w.schedule.RailSubscriptionID).Vault
	p.core.EditVault(vault, func(v *nmimock.Vault) { v.Card.Decline = "202" })
	a.clock.Advance(w.schedule.CurrentPeriodEndsAt.Add(25 * time.Hour).Sub(a.clock.Now()))
	require.NotEmpty(t, p.core.RunDue())
	require.NoError(t, p.persist(t.Context()))
	runRegistered(t, w.fleet, "openrails.billing_pass", 1)
	declined := subscriptionState(t, a, w.schedule.ID, "past_due")
	require.NotNil(t, declined.Dunning.NextRetryAt)
	if declined.Dunning.NextRetryAt.After(a.clock.Now()) {
		a.clock.Advance(declined.Dunning.NextRetryAt.Sub(a.clock.Now()) + time.Minute)
	}
	runRegistered(t, w.fleet, "openrails.billing_pass", 1)
	settleOperations(t, w.fleet)
	return w
}

// waiting are the world's pending actions by subscription.
func (w *pendingWorld) waiting(t *testing.T, token string) map[billing.SubscriptionID]billing.PendingAction {
	t.Helper()
	status, raw := w.a.request(t, http.MethodGet, "/v1/merchant/pending-actions", token, nil)
	require.Equal(t, http.StatusOK, status, string(raw))
	var page billing.ListPage[billing.PendingAction]
	require.NoError(t, json.Unmarshal(raw, &page))
	out := map[billing.SubscriptionID]billing.PendingAction{}
	for _, action := range page.Items {
		if action.SubscriptionID != nil && action.Category == billing.ForecastCharge {
			out[*action.SubscriptionID] = action
		}
	}
	return out
}

func (w *pendingWorld) decide(t *testing.T, decision string, params billing.PendingActionDecisionParams) (int, billing.PendingActionDecision, []byte) {
	t.Helper()
	status, raw := w.a.request(t, http.MethodPost, "/v1/merchant/pending-actions/"+decision, w.a.aliceToken, params)
	var out billing.PendingActionDecision
	if status == http.StatusOK {
		require.NoError(t, json.Unmarshal(raw, &out))
	}
	return status, out, raw
}

// pendingDecision is what an intent records of a person's decision: who
// approved it and why, and its reason (a denial's who and why).
func pendingDecision(t *testing.T, a *authorityWorld, intent billing.ProviderIntentID) (approvedBy, approvalReason, reason string) {
	t.Helper()
	var by, why, last *string
	require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT approved_by, approval_reason, last_failure_reason FROM "+pgx.Identifier{a.schema, "provider_intents"}.Sanitize()+
		" WHERE merchant_id = $1 AND id = $2", a.alpha.MerchantID().UUID(), intent.UUID()).Scan(&by, &why, &last))
	deref := func(s *string) string {
		if s == nil {
			return ""
		}
		return *s
	}
	return deref(by), deref(why), deref(last)
}

func TestPendingActions(t *testing.T) {
	t.Run("OR-J06-S94/approve-runs-a-waiting-system-charge-as-a-persons-request-and-deny-cancels-one-that-never-ran", func(t *testing.T) {
		w := newPendingWorld(t)
		waiting := w.waiting(t, w.a.aliceToken)
		require.Len(t, waiting, 3, "the two renewals and the schedule's recovery wait")
		for _, action := range waiting {
			require.Equal(t, []billing.PendingActionBlocker{billing.BlockerLimited}, action.Blockers)
			require.True(t, action.Approvable)
		}
		alice, bob, recovery := waiting[w.alice.ID], waiting[w.bob.ID], waiting[w.schedule.ID]
		require.False(t, alice.Deniable, "a renewal is an obligation: it is not denied")
		require.True(t, recovery.Deniable)
		sales, bobs := approvedSales(w.p, "1111"), approvedSales(w.p, "2222")

		status, out, raw := w.decide(t, "approve", billing.PendingActionDecisionParams{IDs: []billing.ProviderIntentID{alice.ID}, Reason: "reviewed: the customer renews"})
		require.Equal(t, http.StatusOK, status, string(raw))
		require.Len(t, out.Decided, 1)
		require.NotNil(t, out.Decided[0].ApprovedBy)
		require.Empty(t, out.Decided[0].Blockers, "approved, writes limited hold it no more")
		require.NotNil(t, out.Decided[0].ApprovalReason)
		require.Equal(t, "reviewed: the customer renews", *out.Decided[0].ApprovalReason)
		by, why, _ := pendingDecision(t, w.a, alice.ID)
		require.Equal(t, *out.Decided[0].ApprovedBy, by)
		require.True(t, strings.HasPrefix(by, "staff:"), by)
		require.Equal(t, "reviewed: the customer renews", why, "the intent records who approved it and why")
		wakeOperations(t, w.fleet)
		require.Eventually(t, func() bool { return approvedSales(w.p, "1111") == sales+1 }, 20*time.Second, 20*time.Millisecond, "under limited writes the approved renewal runs at once")
		subscriptionState(t, w.a, w.alice.ID, "active")
		settleOperations(t, w.fleet)
		require.Equal(t, bobs, approvedSales(w.p, "2222"), "bob's renewal, not approved, still waits")
		require.Equal(t, bob.ID, w.waiting(t, w.a.aliceToken)[w.bob.ID].ID)

		status, out, raw = w.decide(t, "approve", billing.PendingActionDecisionParams{IDs: []billing.ProviderIntentID{alice.ID}, Reason: "again"})
		require.Equal(t, http.StatusOK, status, string(raw))
		require.Empty(t, out.Decided, "a decided action is not decided twice")
		require.Len(t, out.Skipped, 1)
		_, why, _ = pendingDecision(t, w.a, alice.ID)
		require.Equal(t, "reviewed: the customer renews", why, "nor is its reason replaced")

		filter := &billing.PendingActionFilter{Type: "manual_rebill"}
		status, out, raw = w.decide(t, "deny", billing.PendingActionDecisionParams{Filter: filter, Reason: "legacy schedule", DryRun: true})
		require.Equal(t, http.StatusOK, status, string(raw))
		require.Len(t, out.Decided, 1, "a dry run counts what it would deny")
		status, _, raw = w.decide(t, "deny", billing.PendingActionDecisionParams{Filter: filter, Expect: ptr(2), Reason: "legacy schedule"})
		require.Equal(t, http.StatusConflict, status, string(raw))
		require.Contains(t, string(raw), string(billing.CodeExpectedCountMismatch))
		status, _, raw = w.decide(t, "deny", billing.PendingActionDecisionParams{Filter: filter, Reason: "legacy schedule"})
		require.Equal(t, http.StatusBadRequest, status, "a filtered denial names what it expects: %s", raw)
		status, out, raw = w.decide(t, "deny", billing.PendingActionDecisionParams{Filter: filter, Expect: ptr(1), Reason: "legacy schedule"})
		require.Equal(t, http.StatusOK, status, string(raw))
		require.Len(t, out.Decided, 1)
		require.Equal(t, recovery.ID, out.Decided[0].ID)
		require.Equal(t, billing.ProviderIntentSuperseded, out.Decided[0].Status, "denied, it never runs")
		by, why, reason := pendingDecision(t, w.a, recovery.ID)
		require.Empty(t, by+why, "a denial is no approval")
		require.True(t, strings.HasPrefix(reason, "canceled by ") && strings.HasSuffix(reason, ": legacy schedule"), "the denial names who and why: %s", reason)
		setPosture(t, w.a, "full")
		wakeOperations(t, w.fleet)
		settleOperations(t, w.fleet)
		denied := merchantIntents(t, w.a)[recovery.ID.UUID()]
		require.Equal(t, "superseded", denied.Status, "with writes full the denied recovery is still never sent")
	})

	t.Run("OR-J06-S95/approving-or-denying-pending-actions-needs-the-permission-and-a-person", func(t *testing.T) {
		a := newAuthorityWorld(t)
		authtest.GrantRole(t, a.auth, a.alphaGroup, iam.UserSubject(a.bob.ID), a.reader)
		body := billing.PendingActionDecisionParams{IDs: []billing.ProviderIntentID{billing.ProviderIntentID(uuid.New())}, Reason: "attempt"}
		for _, route := range []string{"GET /v1/merchant/forecast", "GET /v1/merchant/pending-actions", "POST /v1/merchant/pending-actions/approve", "POST /v1/merchant/pending-actions/deny"} {
			method, path, _ := strings.Cut(route, " ")
			var payload any
			if method == http.MethodPost {
				payload = body
			}
			status, raw := a.request(t, method, path, a.bobToken, payload)
			require.Equal(t, http.StatusForbidden, status, "%s as a customer-support viewer: %s", route, raw)
			require.Contains(t, string(raw), string(billing.CodePermissionRequired))
		}
		for _, route := range []string{"/v1/merchant/pending-actions/approve", "/v1/merchant/pending-actions/deny"} {
			status, raw := a.request(t, http.MethodPost, route, a.alphaKey.Secret, body)
			require.Equal(t, http.StatusForbidden, status, "%s by an API key: %s", route, raw)
			require.Contains(t, string(raw), string(billing.CodePersonRequired))
			status, raw = a.request(t, http.MethodPost, route, a.aliceToken, body)
			require.Equal(t, http.StatusNotFound, status, "%s by the merchant's owner reaches the operation: %s", route, raw)
		}
		status, raw := a.request(t, http.MethodGet, "/v1/merchant/pending-actions", a.alphaKey.Secret, nil)
		require.Equal(t, http.StatusOK, status, "reading them is not a person's alone: %s", raw)
		status, raw = a.request(t, http.MethodGet, "/v1/admin/access", a.aliceToken, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		var access billing.AdminAccess
		require.NoError(t, json.Unmarshal(raw, &access))
		require.Equal(t, billing.AccessUpdate, access.PendingActions, "the owner approves and denies")
	})

	t.Run("OR-J06-S96/under-readonly-nothing-executes-an-approved-action-waits-for-writes-above-readonly", func(t *testing.T) {
		w := newPendingWorld(t)
		setPosture(t, w.a, "readonly")
		alice := w.waiting(t, w.a.aliceToken)[w.alice.ID]
		require.Equal(t, []billing.PendingActionBlocker{billing.BlockerReadonly}, alice.Blockers)
		writes := providerWrites(w.p, *w.schedule.RailSubscriptionID)
		status, out, raw := w.decide(t, "approve", billing.PendingActionDecisionParams{IDs: []billing.ProviderIntentID{alice.ID}, Reason: "approve before lifting readonly"})
		require.Equal(t, http.StatusOK, status, string(raw))
		require.Equal(t, []billing.PendingActionBlocker{billing.BlockerReadonly}, out.Decided[0].Blockers, "approved, readonly still holds it")
		for range 2 {
			w.a.clock.Advance(10 * time.Minute)
			runRegistered(t, w.fleet, "openrails.billing_pass", 1)
			wakeOperations(t, w.fleet)
			settleOperations(t, w.fleet)
		}
		require.Equal(t, writes, providerWrites(w.p, *w.schedule.RailSubscriptionID), "under readonly nothing reaches the provider, approved or not")
		require.Contains(t, w.waiting(t, w.a.aliceToken), w.alice.ID)

		sales := approvedSales(w.p, "1111")
		setPosture(t, w.a, "limited")
		w.a.clock.Advance(10 * time.Minute)
		wakeOperations(t, w.fleet)
		require.Eventually(t, func() bool { return approvedSales(w.p, "1111") == sales+1 }, 20*time.Second, 20*time.Millisecond, "writes above readonly run the approved renewal")
		settleOperations(t, w.fleet)
		require.Contains(t, w.waiting(t, w.a.aliceToken), w.bob.ID, "the unapproved one still waits under limited")
	})
}
