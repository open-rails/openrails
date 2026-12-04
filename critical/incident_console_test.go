//go:build integration

package critical_test

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/authkit"
	"github.com/open-rails/authkit/authtest"
	"github.com/open-rails/authkit/iam"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/merchantdocs"
	"github.com/open-rails/openrails/internal/reconcile/recommend"
)

// raised raises in in alpha with items and names the incident.
func raised(t *testing.T, a *authorityWorld, in incidents.Incident, items ...incidents.Item) billing.IncidentID {
	t.Helper()
	database := incidentDB(t, a.world)
	in.Merchant = a.alpha.MerchantID().UUID()
	var id uuid.UUID
	require.NoError(t, database.RunInMerchantConn(merchant.WithID(t.Context(), a.alpha.MerchantID()), func(ctx context.Context) error {
		row, err := incidents.Raise(ctx, database.Gen(ctx), in, items...)
		id = row.ID
		return err
	}))
	return billing.IncidentID(id)
}

// listed are the ids a list of alpha's incidents answers token with query.
func listed(t *testing.T, a *authorityWorld, token, query string) []billing.IncidentID {
	t.Helper()
	status, raw := a.request(t, http.MethodGet, "/v1/merchant/incidents?limit=100&"+query, token, nil)
	require.Equal(t, http.StatusOK, status, "%s: %s", query, raw)
	var page billing.ListPage[billing.Incident]
	require.NoError(t, json.Unmarshal(raw, &page))
	ids := make([]billing.IncidentID, 0, len(page.Items))
	for _, f := range page.Items {
		ids = append(ids, f.ID)
	}
	return ids
}

func TestIncidentFilters(t *testing.T) {
	t.Run("OR-J06-S170/the-list-keeps-what-needs-a-person-and-what-no-one-acknowledged", func(t *testing.T) {
		a := newAuthorityWorld(t)
		database := incidentDB(t, a.world)
		config := raised(t, a, incidents.Incident{Type: incidents.ConfigInvalid, Subject: merchantdocs.UndeclaredAccountSubject + "accounts/nmi/1111111"})
		taken := raised(t, a, incidents.Incident{Type: incidents.MessagesRateLimited})
		repairing := raised(t, a, incidents.Incident{Type: incidents.OperationUnsettled, Subject: incidents.OperationStuck, Repairing: true},
			incidents.Item{Key: "operation-1"})
		closed := raised(t, a, incidents.Incident{Type: incidents.LedgerUnbooked}, incidents.Item{Key: "event-1"})
		// Snoozed when it resolves: closed, it is snoozed no more.
		status, raw := a.request(t, http.MethodPost, "/v1/merchant/incidents/"+closed.String()+"/snooze", a.aliceToken,
			billing.SnoozeIncidentParams{Until: ptr(a.clock.Now().Add(24 * time.Hour))})
		require.Equal(t, http.StatusOK, status, string(raw))
		clearItem(t, a.world, database, incidents.LedgerUnbooked, "event-1")
		resolved := incidentByID(t, a.alpha, closed)
		require.Equal(t, billing.IncidentResolved, resolved.State)
		require.Nil(t, resolved.SnoozedUntil)
		status, raw = a.request(t, http.MethodPost, "/v1/merchant/incidents/"+taken.String()+"/acknowledge", a.aliceToken, nil)
		require.Equal(t, http.StatusOK, status, string(raw))

		// Every open one, unfiltered.
		all := listed(t, a, a.aliceToken, "")
		for _, id := range []billing.IncidentID{config, taken, repairing} {
			require.Contains(t, all, id)
		}
		require.NotContains(t, all, closed)
		// needs_person leaves out the one OpenRails is repairing.
		needing := listed(t, a, a.aliceToken, "needs_person=true")
		require.Contains(t, needing, config)
		require.Contains(t, needing, taken)
		require.NotContains(t, needing, repairing)
		// acknowledged=false leaves out the one a person took: the bell's.
		bell := listed(t, a, a.aliceToken, "needs_person=true&acknowledged=false")
		require.Contains(t, bell, config)
		require.NotContains(t, bell, taken)
		require.NotContains(t, bell, repairing)
		require.Equal(t, []billing.IncidentID{taken}, listed(t, a, a.aliceToken, "acknowledged=true"))
		// A closed incident needs no one.
		require.Empty(t, listed(t, a, a.aliceToken, "state=resolved&needs_person=true"))
		require.Contains(t, listed(t, a, a.aliceToken, "state=resolved"), closed)
		// The in-process client takes the same.
		page, err := invoke[*billing.ListPage[billing.Incident]](t.Context(), a.alpha, "ListIncidents",
			billing.IncidentListParams{NeedsPerson: true, Acknowledged: ptr(false), PageRequest: billing.PageRequest{Limit: 100}})
		require.NoError(t, err)
		var ids []billing.IncidentID
		for _, f := range page.Items {
			ids = append(ids, f.ID)
		}
		require.Contains(t, ids, config)
		require.NotContains(t, ids, taken)
		status, raw = a.request(t, http.MethodGet, "/v1/merchant/incidents?acknowledged=perhaps", a.aliceToken, nil)
		require.Equal(t, http.StatusBadRequest, status, string(raw))
	})
}

// itemOf is incident id's one item as token reads it over HTTP.
func itemOf(t *testing.T, a *authorityWorld, token string, id billing.IncidentID) billing.IncidentItem {
	t.Helper()
	status, raw := a.request(t, http.MethodGet, "/v1/merchant/incidents/"+id.String()+"/items?include_cleared=true", token, nil)
	require.Equal(t, http.StatusOK, status, string(raw))
	var page billing.ListPage[billing.IncidentItem]
	require.NoError(t, json.Unmarshal(raw, &page))
	require.Len(t, page.Items, 1)
	return page.Items[0]
}

func TestIncidentItemActions(t *testing.T) {
	t.Run("OR-J06-S173/a-failed-refund-approval-is-offered-again-and-its-retry-sends-one-new-refund", func(t *testing.T) {
		a, p, incident, payment := refundIncident(t)
		refund := []string{string(incidents.ActionRefundCharge)}
		approve := func() billing.IncidentActionDone {
			t.Helper()
			status, raw, err := refundAction(t, a, a.aliceToken, incident)
			require.NoError(t, err)
			require.Equal(t, http.StatusOK, status, string(raw))
			var out billing.IncidentActionResult
			require.NoError(t, json.Unmarshal(raw, &out))
			require.Len(t, out.Done, 1)
			return out.Done[0]
		}
		// Undecided, it offers the refund its recommendation names.
		require.Equal(t, refund, itemOf(t, a, a.aliceToken, incident).Actions)
		// Approved while writes are read-only, its refund waits: nothing more
		// is offered.
		setWritePosture(t, a.world, "readonly", a.alpha.MerchantID())
		require.Equal(t, billing.IncidentActionQueued, approve().Outcome)
		waiting := itemOf(t, a, a.aliceToken, incident)
		require.Len(t, waiting.Operations, 1)
		require.Empty(t, waiting.Actions, "its work may still run")
		require.False(t, waiting.ActionFailed)
		// A person cancels the waiting refund: the approval failed, and the
		// record is offered again.
		status, raw := a.request(t, http.MethodPost, "/v1/merchant/provider-intents/cancel", a.aliceToken,
			billing.CancelProviderIntentsParams{IDs: waiting.Operations, Reason: "not now"})
		require.Equal(t, http.StatusOK, status, string(raw))
		failed := itemOf(t, a, a.aliceToken, incident)
		require.True(t, failed.ActionFailed)
		require.Equal(t, refund, failed.Actions)
		// Approved again, it reserves a refund of its own; approved a third
		// time while that one waits, it queues nothing more.
		retry := approve()
		require.Equal(t, billing.IncidentActionQueued, retry.Outcome)
		require.Len(t, retry.Operations, 1)
		require.NotEqual(t, waiting.Operations, retry.Operations, "a new refund, not the canceled one")
		again := approve()
		require.Equal(t, billing.IncidentActionQueued, again.Outcome)
		require.Equal(t, retry.Operations, again.Operations, "the waiting retry answers as itself")
		require.Empty(t, itemOf(t, a, a.aliceToken, incident).Actions)
		sent, queued := refundsAsked(t, a, p)
		require.Zero(t, sent, "read-only: nothing is sent yet")
		require.Equal(t, 2, queued, "the canceled refund and the retry's")
		// Writes on, the retry's refund goes out once and the record clears.
		setWritePosture(t, a.world, "full", a.alpha.MerchantID())
		refundsRun(t, a, p, 1000)
		sent, queued = refundsAsked(t, a, p)
		require.Equal(t, 1, sent, "NMI is asked once")
		require.Equal(t, 2, queued)
		done := itemOf(t, a, a.aliceToken, incident)
		require.NotNil(t, done.ClearedAt, "its refund succeeded")
		require.Empty(t, done.Actions)
		require.False(t, done.ActionFailed)
		// A dismissed incident offers nothing on a record it holds open.
		other := raiseRecommendation(t, a, "ownership:refund", recommend.RefundChargeRec(payment.ID, 0, billing.RefundDuplicate))
		require.Equal(t, refund, itemOf(t, a, a.aliceToken, other).Actions)
		status, raw = a.request(t, http.MethodPost, "/v1/merchant/incidents/"+other.String()+"/dismiss", a.aliceToken,
			billing.DismissIncidentParams{Reason: "settled with the customer"})
		require.Equal(t, http.StatusOK, status, string(raw))
		require.Empty(t, itemOf(t, a, a.aliceToken, other).Actions)
		// The deployment's incident offers nothing, even to root.
		database := incidentDB(t, a.world)
		row, err := incidents.Raise(t.Context(), database.GenDirectory(), incidents.Incident{Type: incidents.ReplicasDisagree, Merchant: uuid.Nil},
			incidents.Item{Key: "replica-1"})
		require.NoError(t, err)
		authtest.GrantRole(t, a.auth, iam.RootGroup(), iam.UserSubject(a.alice.ID), iam.RootPersona().OwnerRole())
		require.Empty(t, itemOf(t, a, a.aliceToken, billing.IncidentID(row.ID)).Actions)
	})

	t.Run("OR-J06-S179/a-failed-schedule-stop-is-offered-again-and-its-retry-stops-the-schedule-once", func(t *testing.T) {
		a, p := newNMIWorld(t)
		sub := nmiMembershipOn(t, a, p, catalog.Field[int]{})
		schedule := *sub.RailSubscriptionID
		armDestructive(t, a, true)
		stops := func() []billing.ProviderIntentID {
			t.Helper()
			rows, err := a.pool.Query(t.Context(), "SELECT id FROM "+pgx.Identifier{a.schema, "provider_intents"}.Sanitize()+
				" WHERE merchant_id = $1 AND subscription_id = $2 AND intent_type = 'provider_cancel' ORDER BY id", a.alpha.MerchantID().UUID(), sub.ID.UUID())
			require.NoError(t, err)
			out, err := pgx.CollectRows(rows, pgx.RowTo[billing.ProviderIntentID])
			require.NoError(t, err)
			return out
		}
		cancel := func(ops []billing.ProviderIntentID) {
			t.Helper()
			status, raw := a.request(t, http.MethodPost, "/v1/merchant/provider-intents/cancel", a.aliceToken, billing.CancelProviderIntentsParams{IDs: ops, Reason: "not now"})
			require.Equal(t, http.StatusOK, status, string(raw))
		}
		// Canceled here, its stop at NMI is canceled before it runs: the
		// schedule outlives its subscription, raised as a provider read does.
		status, raw := a.request(t, http.MethodPost, "/v1/admin/subscriptions/"+sub.ID.String()+"/cancel", a.alphaKey.Secret, map[string]any{"reason": "Customer left", "revoke_access": true})
		require.Equal(t, http.StatusOK, status, string(raw))
		require.Len(t, stops(), 1)
		cancel(stops())
		require.True(t, p.core.ScheduleLive(schedule))
		setWritePosture(t, a.world, "readonly", a.alpha.MerchantID())
		psp := sub.PSPID.UUID()
		incident := raised(t, a, incidents.Incident{Type: incidents.PullOrphanedSchedule, PSP: &psp, Subject: sub.ID.UUID().String()})
		stop := []string{string(incidents.ActionCancelProviderSchedule)}
		require.Equal(t, stop, itemOf(t, a, a.aliceToken, incident).Actions)
		approve := func() billing.IncidentActionDone {
			t.Helper()
			status, raw := actOn(t, a, a.aliceToken, incident, incidents.ActionCancelProviderSchedule, billing.IncidentActionParams{Reason: "it still bills"})
			require.Equal(t, http.StatusOK, status, string(raw))
			var out billing.IncidentActionResult
			require.NoError(t, json.Unmarshal(raw, &out))
			require.Len(t, out.Done, 1)
			return out.Done[0]
		}

		// Approved while writes are read-only, its stop waits; canceled, the
		// approval failed and the record is offered again.
		first := approve()
		require.Equal(t, billing.IncidentActionQueued, first.Outcome)
		require.Len(t, first.Operations, 1)
		require.Empty(t, itemOf(t, a, a.aliceToken, incident).Actions, "its stop may still run")
		cancel(first.Operations)
		failed := itemOf(t, a, a.aliceToken, incident)
		require.True(t, failed.ActionFailed)
		require.Equal(t, stop, failed.Actions)
		// Approved again it queues a stop of its own; approved a third time
		// while that one waits, it answers it and queues nothing.
		retry := approve()
		require.Equal(t, billing.IncidentActionQueued, retry.Outcome)
		require.Len(t, retry.Operations, 1)
		require.NotEqual(t, first.Operations, retry.Operations, "a new stop, not the canceled one")
		again := approve()
		require.Equal(t, retry.Operations, again.Operations)
		require.Len(t, stops(), 3, "the cancel's, the approval's and its retry's")
		require.Empty(t, itemOf(t, a, a.aliceToken, incident).Actions)

		// Writes on: NMI deletes the schedule once, and the record clears as
		// its approver's.
		setWritePosture(t, a.world, "full", a.alpha.MerchantID())
		fleet := startFleet(t, a.world)
		eventually(t, func() bool {
			wakeJobs(t, fleet, "openrails.provider_operation")
			return !p.core.ScheduleLive(schedule)
		}, time.Minute, 50*time.Millisecond, "NMI deletes the schedule")
		settleOperations(t, fleet)
		require.Equal(t, 1, p.core.ScheduleDeletes(schedule), "the schedule is deleted once")
		done := itemOf(t, a, a.aliceToken, incident)
		require.NotNil(t, done.ClearedAt, "its stop succeeded")
		f := incidentByID(t, a.alpha, incident)
		require.Equal(t, billing.IncidentResolved, f.State)
		require.NotNil(t, f.ResolvedBy, "as its approver's")
	})

	t.Run("OR-J06-S174/a-record-raised-again-after-its-approval-cleared-is-approved-afresh", func(t *testing.T) {
		a := newAuthorityWorld(t)
		product, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: "regranted", DisplayName: "Regranted"})
		require.NoError(t, err)
		customer := billing.CustomerID(uuid.MustParse(a.alice.ID))
		rec := recommend.GrantAccessRec(customer, product.ID, "legitimize")
		live := func() []billing.ProductAccessGrant {
			t.Helper()
			page, err := invoke[*billing.ListPage[billing.ProductAccessGrant]](t.Context(), a.alpha, "ListProductAccess",
				billing.ProductAccessListParams{CustomerIDs: []billing.CustomerID{customer}, ProductIDs: []billing.ProductID{product.ID}, LiveOnly: true})
			require.NoError(t, err)
			return page.Items
		}
		grant := func(id billing.IncidentID) billing.IncidentActionResult {
			t.Helper()
			status, raw := actOn(t, a, a.aliceToken, id, incidents.ActionGrantAccess, billing.IncidentActionParams{Reason: "legitimize"})
			require.Equal(t, http.StatusOK, status, string(raw))
			var out billing.IncidentActionResult
			require.NoError(t, json.Unmarshal(raw, &out))
			require.Len(t, out.Done, 1)
			return out
		}
		id := raiseRecommendationOn(t, a, incidents.AccessUnjustified, "ownership:grant", rec)
		require.Equal(t, billing.IncidentActionCompleted, grant(id).Done[0].Outcome)
		require.Len(t, live(), 1)
		require.NotNil(t, itemOf(t, a, a.aliceToken, id).ClearedAt, "granted, it cleared")

		// The customer loses it; the same record is raised again.
		require.NoError(t, revokeAccess(t.Context(), a.alphaRemote, live()[0]))
		require.Empty(t, live())
		require.Equal(t, id, raiseRecommendationOn(t, a, incidents.AccessUnjustified, "ownership:grant", rec))
		again := itemOf(t, a, a.aliceToken, id)
		require.Nil(t, again.ClearedAt)
		require.Nil(t, again.Action, "its earlier approval is forgotten")
		require.Nil(t, again.ActedBy)
		require.Empty(t, again.Operations)
		require.Equal(t, []string{string(incidents.ActionGrantAccess)}, again.Actions)
		// Approved again, it grants again.
		require.Equal(t, billing.IncidentActionCompleted, grant(id).Done[0].Outcome)
		require.Len(t, live(), 1, "access is granted again")
	})
}

func TestIncidentConsole(t *testing.T) {
	t.Run("OR-J38-S155/console-incidents-filter-by-state-severity-type-and-need", func(t *testing.T) {
		a := newAuthorityWorld(t)
		database := incidentDB(t, a.world)
		fixture := map[string]any{
			"config":    raised(t, a, incidents.Incident{Type: incidents.ConfigInvalid, Subject: merchantdocs.UndeclaredAccountSubject + "accounts/nmi/1111111"}).String(),
			"repairing": raised(t, a, incidents.Incident{Type: incidents.OperationUnsettled, Subject: incidents.OperationStuck, Repairing: true}, incidents.Item{Key: "operation-1"}).String(),
			"messages":  raised(t, a, incidents.Incident{Type: incidents.MessagesRateLimited}).String(),
			"resolved":  raised(t, a, incidents.Incident{Type: incidents.LedgerUnbooked}, incidents.Item{Key: "event-1"}).String(),
			"snoozed":   raised(t, a, incidents.Incident{Type: incidents.ProviderUnapplied}, incidents.Item{Key: "fact-1"}).String(),
		}
		clearItem(t, a.world, database, incidents.LedgerUnbooked, "event-1")
		// A person took one; another was snoozed when it resolved.
		for path, body := range map[string]any{
			"/v1/merchant/incidents/" + fixture["messages"].(string) + "/acknowledge": nil,
			"/v1/merchant/incidents/" + fixture["snoozed"].(string) + "/snooze":       billing.SnoozeIncidentParams{Until: ptr(a.clock.Now().Add(24 * time.Hour))},
		} {
			status, raw := a.request(t, http.MethodPost, path, a.aliceToken, body)
			require.Equal(t, http.StatusOK, status, "%s: %s", path, raw)
		}
		clearItem(t, a.world, database, incidents.ProviderUnapplied, "fact-1")
		fixture["tokens"] = map[string]string{"staff": consoleStaff(t, a, "console-incidents", billing.MerchantConfigRead)}
		counts := consoleBrowser(t, a, fixture, nil, "console-incidents-filter-by-state-severity-type-and-need")
		require.NotZero(t, counts["GET /v1/merchant/incidents"])
		require.Empty(t, writes(counts), "filtering writes nothing")
	})

	t.Run("OR-J38-S156/console-incident-page-shows-what-was-seen-and-is-acknowledged-and-snoozed", func(t *testing.T) {
		a := newAuthorityWorld(t)
		body := func(sub uuid.UUID) []byte {
			raw, err := json.Marshal(map[string]any{"subscription_id": billing.SubscriptionID(sub).String(), "amount": "15000000", "currency": "USD"})
			require.NoError(t, err)
			return raw
		}
		first, second := "subscription:"+uuid.NewString(), "subscription:"+uuid.NewString()
		// Evidence names amounts in several currencies: one beside its own,
		// one in its object's, one in the enclosing object's.
		evidence := []byte(`{"refused":2,"currency":"USD","amount":"1000000","expected_amount":"2000000","expected_currency":"EUR","lines":[{"amount":"500000"}]}`)
		id := raised(t, a, incidents.Incident{Type: incidents.RenewalStalled, Subject: incidents.RenewalRefused, Evidence: evidence},
			incidents.Item{Key: first, Body: body(uuid.New())}, incidents.Item{Key: second, Body: body(uuid.New())})
		staff := consoleStaff(t, a, "console-incident", billing.MerchantConfigRead, billing.MerchantConfigManage)
		counts := consoleBrowser(t, a, map[string]any{"tokens": map[string]string{"staff": staff}, "incident": id.String(), "items": []string{first, second}},
			nil, "console-incident-page-shows-what-was-seen-and-is-acknowledged-and-snoozed")
		require.Equal(t, 1, counts["POST /v1/merchant/incidents/"+id.String()+"/acknowledge"])
		require.Equal(t, 2, counts["POST /v1/merchant/incidents/"+id.String()+"/snooze"], "snoozed, then woken")
		f := incidentByID(t, a.alpha, id)
		require.NotNil(t, f.AcknowledgedAt)
		require.Nil(t, f.SnoozedUntil, "woken")
		require.Equal(t, billing.IncidentOpen, f.State)
	})

	t.Run("OR-J38-S157/console-hold-releases-the-count-it-holds", func(t *testing.T) {
		w := newPendingWorld(t)
		waiting := w.held(t, w.a.aliceToken)
		require.Len(t, waiting, 3, "the two renewals and the schedule's recovery wait")
		hold := incidentsOf(t, w.a.alpha, incidents.HoldControls, incidents.ControlLimited, "")
		require.Len(t, hold, 1)
		counts := consoleBrowser(t, w.a, map[string]any{"tokens": map[string]string{"staff": w.a.aliceToken}, "hold": hold[0].ID.String(), "operations": len(waiting)},
			nil, "console-hold-releases-the-count-it-holds")
		require.Equal(t, 1, counts["POST /v1/merchant/incidents/"+hold[0].ID.String()+"/actions/release_held"])
		for id, item := range w.held(t, w.a.aliceToken) {
			require.Empty(t, item.Blockers, "%s is released", id)
			by, why, _ := pendingDecision(t, w.a, *item.Intent)
			require.True(t, strings.HasPrefix(by, "staff:"), by)
			require.Equal(t, "reviewed: they renew", why, "each records who released it and why")
		}
	})

	t.Run("OR-J38-S161/console-hold-discards-the-count-it-holds", func(t *testing.T) {
		w := newPendingWorld(t)
		waiting := w.held(t, w.a.aliceToken)
		require.Len(t, waiting, 3, "the two renewals and the schedule's recovery wait")
		hold := incidentsOf(t, w.a.alpha, incidents.HoldControls, incidents.ControlLimited, "")
		require.Len(t, hold, 1)
		counts := consoleBrowser(t, w.a, map[string]any{"tokens": map[string]string{"staff": w.a.aliceToken}, "hold": hold[0].ID.String(), "operations": len(waiting)},
			nil, "console-hold-discards-the-count-it-holds")
		require.Equal(t, 1, counts["POST /v1/merchant/incidents/"+hold[0].ID.String()+"/actions/discard_held"])
		recovery := waiting[w.schedule.ID]
		require.Equal(t, "superseded", merchantIntents(t, w.a)[recovery.Intent.UUID()].Status, "discarded, the recovery never runs")
		_, _, reason := pendingDecision(t, w.a, *recovery.Intent)
		require.True(t, strings.HasSuffix(reason, ": legacy schedule"), "the discard names why: %s", reason)
		left := w.held(t, w.a.aliceToken)
		require.Len(t, left, 2, "the renewals are owed and still wait")
		require.Contains(t, left, w.alice.ID)
		require.Contains(t, left, w.bob.ID)
	})

	t.Run("OR-J38-S158/console-incident-dismissed-with-a-reason", func(t *testing.T) {
		a := newAuthorityWorld(t)
		id := raised(t, a, incidents.Incident{Type: incidents.MessagesRateLimited})
		staff := consoleStaff(t, a, "console-dismiss", billing.MerchantConfigRead, billing.MerchantConfigManage)
		counts := consoleBrowser(t, a, map[string]any{"tokens": map[string]string{"staff": staff}, "incident": id.String()},
			nil, "console-incident-dismissed-with-a-reason")
		require.Equal(t, 1, counts["POST /v1/merchant/incidents/"+id.String()+"/dismiss"], "a blank reason sends nothing")
		f := incidentByID(t, a.alpha, id)
		require.Equal(t, billing.IncidentDismissed, f.State)
		require.NotNil(t, f.Reason)
		require.Equal(t, "Expected during the migration", *f.Reason)
		require.NotNil(t, f.ResolvedBy, "it names who dismissed it")
	})

	t.Run("OR-J38-S159/console-deployment-incidents-are-roots-alone", func(t *testing.T) {
		var rootReader iam.Role
		a := newAuthorityWorldWithAuth(t, func(c *authkit.Config) {
			rootReader = c.Roles.Root.Role("incident-reader", mustPermission(t, string(billing.RootConfigRead)))
		})
		database := incidentDB(t, a.world)
		row, err := incidents.Raise(t.Context(), database.GenDirectory(), incidents.Incident{Type: incidents.ReplicasDisagree, Merchant: uuid.Nil,
			Action: "run one version on every process", Evidence: []byte(`{"disagree_on":"OpenRails version"}`)})
		require.NoError(t, err)
		deployment := billing.IncidentID(row.ID)
		mine := raised(t, a, incidents.Incident{Type: incidents.MessagesRateLimited})
		authtest.GrantRole(t, a.auth, iam.RootGroup(), iam.UserSubject(a.alice.ID), iam.RootPersona().OwnerRole())
		staff := consoleStaff(t, a, "console-merchant", billing.MerchantConfigRead, billing.MerchantConfigManage)
		// A root reader who manages the merchant's configuration.
		user := authtest.NewUser(t, a.auth)
		role, err := a.auth.CreateGroupRole(t.Context(), iam.SystemIdentity(), a.alphaGroup, iam.NewGroupRole{Name: "console-root-reader",
			Permissions: []iam.Perm{mustPermission(t, string(billing.MerchantConfigRead)), mustPermission(t, string(billing.MerchantConfigManage))}})
		require.NoError(t, err)
		_, err = a.auth.SetGroupRole(t.Context(), iam.SystemIdentity(), a.alphaGroup, iam.UserSubject(user.ID), role.Name)
		require.NoError(t, err)
		authtest.GrantRole(t, a.auth, iam.RootGroup(), iam.UserSubject(user.ID), rootReader)
		reader := signIn(t, a.auth, user).AccessToken
		access := func(token string) billing.AdminAccess {
			t.Helper()
			status, raw := a.request(t, http.MethodGet, "/v1/admin/access", token, nil)
			require.Equal(t, http.StatusOK, status, string(raw))
			var out billing.AdminAccess
			require.NoError(t, json.Unmarshal(raw, &out))
			return out
		}
		require.Equal(t, billing.AccessUpdate, access(a.aliceToken).DeploymentIncidents, "root manages the deployment's incidents")
		require.Equal(t, billing.AccessRead, access(reader).DeploymentIncidents, "a root reader reads them")
		require.Equal(t, billing.AccessUpdate, access(reader).MerchantConfig)
		require.Equal(t, billing.AccessNone, access(staff).DeploymentIncidents, "a merchant's staff do neither")
		require.Equal(t, billing.AccessUpdate, access(staff).MerchantConfig)

		counts := consoleBrowser(t, a, map[string]any{"tokens": map[string]string{"root": a.aliceToken, "reader": reader, "staff": staff},
			"deployment": deployment.String(), "merchant": mine.String()}, nil, "console-deployment-incidents-are-roots-alone")
		require.NotZero(t, counts["GET /v1/merchant/incidents/"+deployment.String()+"/items"], "root opened it")
		require.Empty(t, writes(counts), "looking writes nothing")
	})
}
