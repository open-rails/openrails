//go:build integration

package critical_test

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/open-rails/authkit/authtest"
	"github.com/open-rails/authkit/iam"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/merchantdocs"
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
		clearItem(t, a.world, database, incidents.LedgerUnbooked, "event-1")
		require.Equal(t, billing.IncidentResolved, incidentByID(t, a.alpha, closed).State)
		status, raw := a.request(t, http.MethodPost, "/v1/merchant/incidents/"+taken.String()+"/acknowledge", a.aliceToken, nil)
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

func TestIncidentConsole(t *testing.T) {
	t.Run("OR-J38-S145/console-incidents-filter-by-state-severity-type-and-need", func(t *testing.T) {
		a := newAuthorityWorld(t)
		database := incidentDB(t, a.world)
		fixture := map[string]any{
			"config":    raised(t, a, incidents.Incident{Type: incidents.ConfigInvalid, Subject: merchantdocs.UndeclaredAccountSubject + "accounts/nmi/1111111"}).String(),
			"repairing": raised(t, a, incidents.Incident{Type: incidents.OperationUnsettled, Subject: incidents.OperationStuck, Repairing: true}, incidents.Item{Key: "operation-1"}).String(),
			"messages":  raised(t, a, incidents.Incident{Type: incidents.MessagesRateLimited}).String(),
			"resolved":  raised(t, a, incidents.Incident{Type: incidents.LedgerUnbooked}, incidents.Item{Key: "event-1"}).String(),
		}
		clearItem(t, a.world, database, incidents.LedgerUnbooked, "event-1")
		fixture["tokens"] = map[string]string{"staff": consoleStaff(t, a, "console-incidents", billing.MerchantConfigRead)}
		counts := consoleBrowser(t, a, fixture, nil, "console-incidents-filter-by-state-severity-type-and-need")
		require.NotZero(t, counts["GET /v1/merchant/incidents"])
		require.Empty(t, writes(counts), "filtering writes nothing")
	})

	t.Run("OR-J38-S146/console-incident-page-shows-what-was-seen-and-is-acknowledged-and-snoozed", func(t *testing.T) {
		a := newAuthorityWorld(t)
		body := func(sub uuid.UUID) []byte {
			raw, err := json.Marshal(map[string]any{"subscription_id": billing.SubscriptionID(sub).String(), "amount": "15000000", "currency": "USD"})
			require.NoError(t, err)
			return raw
		}
		first, second := "subscription:"+uuid.NewString(), "subscription:"+uuid.NewString()
		id := raised(t, a, incidents.Incident{Type: incidents.RenewalStalled, Subject: incidents.RenewalRefused, Evidence: []byte(`{"refused":2}`)},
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

	t.Run("OR-J38-S147/console-hold-releases-the-count-it-holds", func(t *testing.T) {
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

	t.Run("OR-J38-S148/console-incident-dismissed-with-a-reason", func(t *testing.T) {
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

	t.Run("OR-J38-S149/console-deployment-incidents-are-roots-alone", func(t *testing.T) {
		a := newAuthorityWorld(t)
		database := incidentDB(t, a.world)
		row, err := incidents.Raise(t.Context(), database.GenDirectory(), incidents.Incident{Type: incidents.ReplicasDisagree, Merchant: uuid.Nil,
			Action: "run one version on every process", Evidence: []byte(`{"disagree_on":"OpenRails version"}`)})
		require.NoError(t, err)
		deployment := billing.IncidentID(row.ID)
		mine := raised(t, a, incidents.Incident{Type: incidents.MessagesRateLimited})
		authtest.GrantRole(t, a.auth, iam.RootGroup(), iam.UserSubject(a.alice.ID), iam.RootPersona().OwnerRole())
		staff := consoleStaff(t, a, "console-merchant", billing.MerchantConfigRead, billing.MerchantConfigManage)
		access := func(token string) billing.AdminAccess {
			t.Helper()
			status, raw := a.request(t, http.MethodGet, "/v1/admin/access", token, nil)
			require.Equal(t, http.StatusOK, status, string(raw))
			var out billing.AdminAccess
			require.NoError(t, json.Unmarshal(raw, &out))
			return out
		}
		require.True(t, access(a.aliceToken).DeploymentIncidents, "root reads the deployment's incidents")
		require.False(t, access(staff).DeploymentIncidents, "a merchant's staff do not")
		require.Equal(t, billing.AccessUpdate, access(staff).MerchantConfig)

		counts := consoleBrowser(t, a, map[string]any{"tokens": map[string]string{"root": a.aliceToken, "staff": staff},
			"deployment": deployment.String(), "merchant": mine.String()}, nil, "console-deployment-incidents-are-roots-alone")
		require.NotZero(t, counts["GET /v1/merchant/incidents/"+deployment.String()+"/items"], "root opened it")
		require.Empty(t, writes(counts), "looking writes nothing")
	})
}
