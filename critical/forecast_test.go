//go:build integration

package critical_test

import (
	"encoding/json"
	"fmt"
	"math"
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
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/nmimock"
)

// buyNMIEngine is the customer whose session token is buying a weekly
// OpenRails membership of its own product on NMI, with a new card ending
// last4: OpenRails charges its renewals.
func buyNMIEngine(t *testing.T, a *authorityWorld, p *nmiJournal, token, key, last4 string) *billing.Subscription {
	t.Helper()
	product, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: key, DisplayName: key, Entitlements: []string{key + ":member"}})
	require.NoError(t, err)
	price, err := invoke[*billing.Price](t.Context(), a.alpha, "CreatePrice", billing.CreatePriceParams{ProductID: product.ID, Key: key + "-weekly", Currency: "USD", Kind: "fixed", FixedPriceTerms: &billing.FixedPriceTerms{UnitAmount: decUSD(10_000_000), BillingIntervalHours: ptr(7 * 24), AccessDurationHours: ptr(7 * 24)}})
	require.NoError(t, err)
	card := p.core.Tokenize(nmimock.Card{Brand: "visa", Last4: last4})
	input := billing.CreateMyCheckoutSessionParams{Lines: []billing.LineParams{{PriceID: price.ID}}, ExpectedTotal: ptr(decUSD(10_000_000)), Reusable: ptr(true), Payment: &billing.PaymentParams{Token: card, BillingDetails: billedTo("US", "10001")}}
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
	for _, table := range []string{"provider_intents", "eventlog_events", "incidents", "payments", "invoices", "subscription_changes"} {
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
		n.dunToEnd(t, fleet)
		armDestructive(t, a, false)
		require.Equal(t, 1, n.intents(t, "provider_cancel", "pending"), "the ended schedule's delete is queued")

		// Three OpenRails memberships on NMI: alice's card will be refused
		// at her first one's renewal, bob's renewal declined.
		wait := buyNMIEngine(t, a, p, a.aliceToken, "forecast-wait", "1111")
		a.clock.Advance(48 * time.Hour)
		retry := buyNMIEngine(t, a, p, a.bobToken, "forecast-retry", "2222")
		a.clock.Advance(25 * time.Hour)
		renewal := buyNMIEngine(t, a, p, a.aliceToken, "forecast-renewal", "1111")

		p.core.SetDecline("1111", "222")
		a.clock.advanceTo(wait.CurrentPeriodEndsAt.Add(time.Minute))
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		settleOperations(t, fleet)
		subscriptionState(t, a, wait.ID, "awaiting_method")
		p.core.SetDecline("1111", "")

		p.core.SetDecline("2222", "202")
		a.clock.advanceTo(retry.CurrentPeriodEndsAt.Add(time.Minute))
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
		a.clock.advanceTo(at)

		before, writes := ledgerFootprint(t, a), providerWrites(p, n.schedule)
		f, err := invoke[*billing.Forecast](t.Context(), a.alpha, "GetForecast", billing.ForecastParams{})
		require.NoError(t, err)
		var table strings.Builder
		require.NoError(t, forecast.WriteTable(&table, *f))
		t.Log("\n" + table.String())
		require.Equal(t, before, ledgerFootprint(t, a), "a forecast writes nothing")
		require.Equal(t, writes, providerWrites(p, n.schedule), "a forecast asks no provider for anything")

		var deletes []billing.ProviderOperationID
		for _, item := range f.Items {
			if item.Kind == "provider_cancel" && item.Intent != nil {
				deletes = append(deletes, *item.Intent)
			}
		}
		require.Len(t, deletes, 1)
		deleteID := deletes[0]
		require.Equal(t, []string{
			"charge/engine_renewal/" + renewal.ID.String(),
			"charge/engine_retry/" + retry.ID.String(),
			"end/awaiting_method_expired/" + wait.ID.String(),
			"provider_write/provider_cancel/" + deleteID.String(),
		}, unheld(f), "with its controls open, the merchant would charge two renewals, end the wait and delete the schedule: %+v", f.Items)
		for _, sub := range []*billing.Subscription{renewal, retry} {
			charge := forecastItem(t, f, billing.ForecastCharge, sub.ID)
			require.NotNil(t, charge.Amount)
			require.Equal(t, decUSD(10_000_000), *charge.Amount)
			require.Equal(t, catalog.Currency("USD"), *charge.Currency)
			require.NotNil(t, charge.PaymentMethod)
			require.Equal(t, []billing.PendingActionBlocker{billing.BlockerReadonly, billing.BlockerRebillsHeld}, charge.Blockers)
		}
		end := forecastItem(t, f, billing.ForecastEnd, wait.ID)
		require.Equal(t, []billing.PendingActionBlocker{billing.BlockerReadonly, billing.BlockerDestructiveDisarmed}, end.Blockers)
		require.Equal(t, []billing.PendingActionBlocker{billing.BlockerReadonly, billing.BlockerDestructiveDisarmed}, forecastIntent(t, f, deleteID).Blockers)
		var ended []string
		for _, it := range f.Items {
			if it.Category == billing.ForecastMessage && it.SubscriptionID != nil {
				ended = append(ended, it.Kind+"/"+it.SubscriptionID.String())
			}
		}
		require.Contains(t, ended, "subscription_ended/"+wait.ID.String(), "ending the wait tells its customer")
		var charged *billing.ForecastTotal
		for i, total := range f.Totals {
			if total.Category == billing.ForecastCharge {
				charged = &f.Totals[i]
			}
		}
		require.NotNil(t, charged)
		require.Equal(t, 2, charged.Count)
		require.Equal(t, decUSD(20_000_000), *charged.Amount)

		// Released, the passes do exactly that.
		known := merchantIntents(t, a)
		setPosture(t, a, "full")
		setControl(t, a.world, "rebills_held", false, a.alpha.MerchantID())
		armDestructive(t, a, true)
		renewals, retries := approvedSales(p, "1111"), approvedSales(p, "2222")
		runRegistered(t, fleet, "openrails.billing_pass", 1)
		wakeOperations(t, fleet)
		settleOperations(t, fleet)
		eventually(t, func() bool { return !p.core.ScheduleLive(n.schedule) }, 20*time.Second, 20*time.Millisecond, "the queued delete is sent")
		subscriptionState(t, a, wait.ID, "canceled")
		eventually(t, func() bool {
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
			" WHERE merchant_id = $1 AND source = 'notification' AND event_type = 'subscription_ended' AND data->>'subscription_id' = $2", a.alpha.MerchantID().UUID(), wait.ID.String()).Scan(&notified))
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
	a.clock.advanceTo(w.schedule.CurrentPeriodEndsAt.Add(25 * time.Hour))
	require.NotEmpty(t, p.core.RunDue())
	require.NoError(t, p.persist(t.Context()))
	runRegistered(t, w.fleet, "openrails.billing_pass", 1)
	declined := subscriptionState(t, a, w.schedule.ID, "past_due")
	require.NotNil(t, declined.Dunning.NextRetryAt)
	if declined.Dunning.NextRetryAt.After(a.clock.Now()) {
		a.clock.advanceTo(declined.Dunning.NextRetryAt.Add(time.Minute))
	}
	runRegistered(t, w.fleet, "openrails.billing_pass", 1)
	settleOperations(t, w.fleet)
	return w
}

// forecastIntent is f's item of the queued operation id.
func forecastIntent(t *testing.T, f *billing.Forecast, id billing.ProviderOperationID) billing.ForecastItem {
	t.Helper()
	for _, item := range f.Items {
		if item.Intent != nil && *item.Intent == id {
			return item
		}
	}
	t.Fatalf("the forecast names no operation %s", id)
	return billing.ForecastItem{}
}

// held are the world's waiting charges by subscription, as its forecast
// names them.
func (w *pendingWorld) held(t *testing.T, token string) map[billing.SubscriptionID]billing.ForecastItem {
	t.Helper()
	status, raw := w.a.request(t, http.MethodGet, "/v1/pending-actions", token, nil)
	require.Equal(t, http.StatusOK, status, string(raw))
	var f billing.Forecast
	require.NoError(t, json.Unmarshal(raw, &f))
	out := map[billing.SubscriptionID]billing.ForecastItem{}
	for _, item := range f.Items {
		if item.Intent != nil && item.SubscriptionID != nil && item.Category == billing.ForecastCharge {
			out[*item.SubscriptionID] = item
		}
	}
	return out
}

// act approves action on the merchant's hold of control.
func (w *pendingWorld) act(t *testing.T, control string, action incidents.Action, params billing.IncidentActionParams) (int, billing.IncidentActionResult, []byte) {
	t.Helper()
	found := incidentsOf(t, w.a.alpha, incidents.HoldControls, control, "")
	require.Len(t, found, 1, "the merchant's %s writes hold what waits", control)
	status, raw := w.a.request(t, http.MethodPost, "/v1/incidents/"+found[0].ID.String()+"/actions/"+string(action), w.a.aliceToken, params)
	var out billing.IncidentActionResult
	if status == http.StatusOK {
		require.NoError(t, json.Unmarshal(raw, &out))
	}
	return status, out, raw
}

// pendingDecision is what an intent records of a person's decision: who
// approved it and why, and its reason (a denial's who and why).
func pendingDecision(t *testing.T, a *authorityWorld, intent billing.ProviderOperationID) (approvedBy, approvalReason, reason string) {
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
	t.Run("OR-J06-S94/releasing-a-hold-runs-a-waiting-system-charge-as-a-persons-request-and-discarding-cancels-one-that-never-ran", func(t *testing.T) {
		w := newPendingWorld(t)
		waiting := w.held(t, w.a.aliceToken)
		require.Len(t, waiting, 3, "the two renewals and the schedule's recovery wait")
		for _, item := range waiting {
			require.Equal(t, []billing.PendingActionBlocker{billing.BlockerLimited}, item.Blockers)
		}
		alice, bob, recovery := waiting[w.alice.ID], waiting[w.bob.ID], waiting[w.schedule.ID]
		sales, bobs := approvedSales(w.p, "1111"), approvedSales(w.p, "2222")

		status, out, raw := w.act(t, incidents.ControlLimited, incidents.ActionReleaseHeld, billing.IncidentActionParams{Operations: []billing.ProviderOperationID{*alice.Intent}, Reason: "reviewed: the customer renews"})
		require.Equal(t, http.StatusOK, status, string(raw))
		require.Len(t, out.Done, 1)
		require.Equal(t, billing.IncidentActionCompleted, out.Done[0].Outcome)
		by, why, _ := pendingDecision(t, w.a, *alice.Intent)
		require.True(t, strings.HasPrefix(by, "staff:"), by)
		require.Equal(t, "reviewed: the customer renews", why, "the operation records who released it and why")
		require.Empty(t, w.held(t, w.a.aliceToken)[w.alice.ID].Blockers, "released, writes limited hold it no more")
		wakeOperations(t, w.fleet)
		eventually(t, func() bool { return approvedSales(w.p, "1111") == sales+1 }, 20*time.Second, 20*time.Millisecond, "under limited writes the released renewal runs at once")
		subscriptionState(t, w.a, w.alice.ID, "active")
		settleOperations(t, w.fleet)
		require.Equal(t, bobs, approvedSales(w.p, "2222"), "bob's renewal, not released, still waits")
		require.Equal(t, *bob.Intent, *w.held(t, w.a.aliceToken)[w.bob.ID].Intent)

		status, out, raw = w.act(t, incidents.ControlLimited, incidents.ActionReleaseHeld, billing.IncidentActionParams{Operations: []billing.ProviderOperationID{*alice.Intent}, Reason: "again"})
		require.Equal(t, http.StatusOK, status, string(raw))
		require.Equal(t, billing.IncidentActionSkipped, out.Done[0].Outcome, "a released operation is not released twice")
		_, why, _ = pendingDecision(t, w.a, *alice.Intent)
		require.Equal(t, "reviewed: the customer renews", why, "nor is its reason replaced")

		// A discard names what it discards, or how many the hold holds; a
		// renewal is an obligation and is left.
		status, _, raw = w.act(t, incidents.ControlLimited, incidents.ActionDiscardHeld, billing.IncidentActionParams{Reason: "legacy schedule"})
		require.Equal(t, http.StatusBadRequest, status, string(raw))
		require.Contains(t, string(raw), `"param":"expect"`)
		status, out, raw = w.act(t, incidents.ControlLimited, incidents.ActionDiscardHeld, billing.IncidentActionParams{Operations: []billing.ProviderOperationID{*bob.Intent, *recovery.Intent}, Reason: "legacy schedule"})
		require.Equal(t, http.StatusOK, status, string(raw))
		require.Len(t, out.Done, 2)
		require.Equal(t, billing.IncidentActionSkipped, out.Done[0].Outcome, "bob's renewal is not discarded")
		require.Equal(t, billing.IncidentActionCompleted, out.Done[1].Outcome)
		discarded := merchantIntents(t, w.a)[recovery.Intent.UUID()]
		require.Equal(t, "superseded", discarded.Status, "discarded, it never runs")
		by, why, reason := pendingDecision(t, w.a, *recovery.Intent)
		require.Empty(t, by+why, "a discard is no release")
		require.True(t, strings.HasPrefix(reason, "canceled by ") && strings.HasSuffix(reason, ": legacy schedule"), "the discard names who and why: %s", reason)
		setPosture(t, w.a, "full")
		wakeOperations(t, w.fleet)
		settleOperations(t, w.fleet)
		discarded = merchantIntents(t, w.a)[recovery.Intent.UUID()]
		require.Equal(t, "superseded", discarded.Status, "with writes full the discarded recovery is still never sent")
	})

	t.Run("OR-J06-S165/releasing-every-held-operation-takes-the-count-the-person-read-and-releases-none-on-another", func(t *testing.T) {
		w := newPendingWorld(t)
		waiting := w.held(t, w.a.aliceToken)
		require.Len(t, waiting, 3, "the two renewals and the schedule's recovery wait")
		hold := incidentsOf(t, w.a.alpha, incidents.HoldControls, incidents.ControlLimited, "")
		require.Len(t, hold, 1)
		require.Equal(t, "3", fmt.Sprint(hold[0].Evidence["operations"]), "the hold counts what it holds")
		unreleased := func() {
			t.Helper()
			for id, item := range w.held(t, w.a.aliceToken) {
				require.Equal(t, []billing.PendingActionBlocker{billing.BlockerLimited}, item.Blockers, "%s is not released", id)
			}
		}

		// Naming none, a release says how many it releases.
		status, _, raw := w.act(t, incidents.ControlLimited, incidents.ActionReleaseHeld, billing.IncidentActionParams{Reason: "release them all"})
		require.Equal(t, http.StatusBadRequest, status, string(raw))
		require.Contains(t, string(raw), `"param":"expect"`)
		unreleased()
		// No hold holds a negative count, or one past an int32.
		for _, expect := range []int{-1, math.MaxInt32, 1 << 40} {
			status, _, raw = w.act(t, incidents.ControlLimited, incidents.ActionReleaseHeld, billing.IncidentActionParams{Reason: "release them all", Expect: ptr(expect)})
			require.Equal(t, http.StatusBadRequest, status, "expect %d: %s", expect, raw)
			require.Contains(t, string(raw), `"code":"invalid_param"`)
			require.Contains(t, string(raw), `"param":"expect"`)
		}
		unreleased()
		// Read when two waited, it releases none of the three.
		status, _, raw = w.act(t, incidents.ControlLimited, incidents.ActionReleaseHeld, billing.IncidentActionParams{Reason: "release them all", Expect: ptr(2)})
		require.Equal(t, http.StatusConflict, status, string(raw))
		require.Contains(t, string(raw), `"code":"expected_count_mismatch"`)
		unreleased()
		// The count it holds releases every one.
		status, out, raw := w.act(t, incidents.ControlLimited, incidents.ActionReleaseHeld, billing.IncidentActionParams{Reason: "release them all", Expect: ptr(3)})
		require.Equal(t, http.StatusOK, status, string(raw))
		require.Len(t, out.Done, 3)
		for _, d := range out.Done {
			require.Equal(t, billing.IncidentActionCompleted, d.Outcome, "%s: %v", d.Key, d.Detail)
		}
		for id, item := range w.held(t, w.a.aliceToken) {
			require.Empty(t, item.Blockers, "%s is released", id)
		}
	})

	t.Run("OR-J06-S178/discarding-every-held-operation-takes-the-count-the-person-read-and-discards-none-on-another", func(t *testing.T) {
		w := newPendingWorld(t)
		waiting := w.held(t, w.a.aliceToken)
		require.Len(t, waiting, 3, "the two renewals and the schedule's recovery wait")
		recovery := waiting[w.schedule.ID]
		statuses := func() map[billing.ProviderOperationID]string {
			t.Helper()
			all := merchantIntents(t, w.a)
			out := map[billing.ProviderOperationID]string{}
			for _, item := range waiting {
				out[*item.Intent] = all[item.Intent.UUID()].Status
			}
			return out
		}
		before := statuses()

		// Naming none, a discard says how many it discards.
		status, _, raw := w.act(t, incidents.ControlLimited, incidents.ActionDiscardHeld, billing.IncidentActionParams{Reason: "legacy schedule"})
		require.Equal(t, http.StatusBadRequest, status, string(raw))
		require.Contains(t, string(raw), `"param":"expect"`)
		// Read when two waited, it discards none of the three.
		status, _, raw = w.act(t, incidents.ControlLimited, incidents.ActionDiscardHeld, billing.IncidentActionParams{Reason: "legacy schedule", Expect: ptr(2)})
		require.Equal(t, http.StatusConflict, status, string(raw))
		require.Contains(t, string(raw), `"code":"expected_count_mismatch"`)
		require.Equal(t, before, statuses(), "nothing is discarded")
		require.Len(t, w.held(t, w.a.aliceToken), 3)

		// The count it holds discards every one that never reached its
		// provider: the renewals are obligations and are left.
		status, out, raw := w.act(t, incidents.ControlLimited, incidents.ActionDiscardHeld, billing.IncidentActionParams{Reason: "legacy schedule", Expect: ptr(3)})
		require.Equal(t, http.StatusOK, status, string(raw))
		require.Len(t, out.Done, 3)
		for _, d := range out.Done {
			want := billing.IncidentActionSkipped
			if d.Key == recovery.Intent.String() {
				want = billing.IncidentActionCompleted
			}
			require.Equal(t, want, d.Outcome, "%s: %v", d.Key, d.Detail)
		}
		require.Equal(t, "superseded", statuses()[*recovery.Intent], "discarded, it never runs")
		by, why, reason := pendingDecision(t, w.a, *recovery.Intent)
		require.Empty(t, by+why, "a discard is no release")
		require.True(t, strings.HasPrefix(reason, "canceled by ") && strings.HasSuffix(reason, ": legacy schedule"), "the discard names who and why: %s", reason)
		left := w.held(t, w.a.aliceToken)
		require.Len(t, left, 2, "the renewals still wait")
		require.Contains(t, left, w.alice.ID)
		require.Contains(t, left, w.bob.ID)
	})

	t.Run("OR-J06-S95/releasing-or-discarding-what-a-hold-holds-needs-the-permission-and-a-person", func(t *testing.T) {
		a := newAuthorityWorld(t)
		hold := openControlsHold(t, a)
		authtest.GrantRole(t, a.auth, a.alphaGroup, iam.UserSubject(a.bob.ID), a.reader)
		body := billing.IncidentActionParams{Operations: []billing.ProviderOperationID{billing.ProviderOperationID(uuid.New())}, Reason: "attempt"}
		status, raw := a.request(t, http.MethodGet, "/v1/pending-actions", a.bobToken, nil)
		require.Equal(t, http.StatusForbidden, status, "the forecast as a customer-support viewer: %s", raw)
		require.Contains(t, string(raw), string(billing.CodePermissionRequired))
		for _, action := range []incidents.Action{incidents.ActionReleaseHeld, incidents.ActionDiscardHeld} {
			status, raw := actOn(t, a, a.bobToken, hold, action, body)
			require.Equal(t, http.StatusForbidden, status, "%s as a customer-support viewer: %s", action, raw)
			require.Contains(t, string(raw), string(billing.CodePermissionRequired))
			status, raw = actOn(t, a, a.alphaKey.Secret, hold, action, body)
			require.Equal(t, http.StatusForbidden, status, "%s by an API key: %s", action, raw)
			require.Contains(t, string(raw), string(billing.CodePersonRequired))
			status, raw = actOn(t, a, a.aliceToken, hold, action, body)
			require.Equal(t, http.StatusBadRequest, status, "%s by the merchant's owner reaches the operation: %s", action, raw)
			require.Contains(t, string(raw), `"param":"operations"`)
		}
		status, raw = a.request(t, http.MethodGet, "/v1/pending-actions", a.alphaKey.Secret, nil)
		require.Equal(t, http.StatusOK, status, "reading the forecast is not a person's alone: %s", raw)
		status, raw = a.request(t, http.MethodGet, "/v1/access", a.aliceToken, nil)
		require.Equal(t, http.StatusOK, status, string(raw))
		var access billing.AdminAccess
		require.NoError(t, json.Unmarshal(raw, &access))
		require.Equal(t, billing.AccessUpdate, access.PendingActions, "the owner releases and discards")
	})

	t.Run("OR-J06-S96/under-readonly-nothing-executes-a-released-operation-waits-for-writes-above-readonly", func(t *testing.T) {
		w := newPendingWorld(t)
		setPosture(t, w.a, "readonly")
		// Readonly holds every write; the renewals stay parked on the limited
		// hold, which readonly writes keep in force.
		runRegistered(t, w.fleet, "openrails.hold_recheck", 1)
		wakeOperations(t, w.fleet)
		settleOperations(t, w.fleet)
		alice := w.held(t, w.a.aliceToken)[w.alice.ID]
		require.Equal(t, []billing.PendingActionBlocker{billing.BlockerReadonly}, alice.Blockers)
		writes := providerWrites(w.p, *w.schedule.RailSubscriptionID)
		status, out, raw := w.act(t, incidents.ControlLimited, incidents.ActionReleaseHeld, billing.IncidentActionParams{Operations: []billing.ProviderOperationID{*alice.Intent}, Reason: "release before lifting readonly"})
		require.Equal(t, http.StatusOK, status, string(raw))
		require.Equal(t, billing.IncidentActionCompleted, out.Done[0].Outcome)
		require.Equal(t, []billing.PendingActionBlocker{billing.BlockerReadonly}, w.held(t, w.a.aliceToken)[w.alice.ID].Blockers, "released, readonly still holds it")
		for range 2 {
			w.a.clock.Advance(10 * time.Minute)
			runRegistered(t, w.fleet, "openrails.billing_pass", 1)
			wakeOperations(t, w.fleet)
			settleOperations(t, w.fleet)
		}
		require.Equal(t, writes, providerWrites(w.p, *w.schedule.RailSubscriptionID), "under readonly nothing reaches the provider, released or not")
		require.Contains(t, w.held(t, w.a.aliceToken), w.alice.ID)

		sales := approvedSales(w.p, "1111")
		setPosture(t, w.a, "limited")
		w.a.clock.Advance(10 * time.Minute)
		wakeOperations(t, w.fleet)
		eventually(t, func() bool { return approvedSales(w.p, "1111") == sales+1 }, 20*time.Second, 20*time.Millisecond, "writes above readonly run the released renewal")
		settleOperations(t, w.fleet)
		require.Contains(t, w.held(t, w.a.aliceToken), w.bob.ID, "the unreleased one still waits under limited")
	})
}
