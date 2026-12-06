//go:build integration

package critical_test

import (
	"net/http"
	"testing"

	"github.com/google/uuid"
	"github.com/open-rails/authkit/auth"
	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/embedded"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/stretchr/testify/require"
)

func destructiveAccesses(t *testing.T, a *authorityWorld, count int, source string) []billing.EntitlementGrant {
	t.Helper()
	product, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: source, DisplayName: source})
	require.NoError(t, err)
	items := make([]billing.CreateEntitlementGrantParams, count)
	for i := range items {
		items[i] = billing.CreateEntitlementGrantParams{CustomerID: billing.CustomerID(uuid.New()), ProductID: product.ID}
	}
	grants, err := a.alpha.Entitlements().Grant(t.Context(), items, openrails.WithIdempotencyKey("destructive-"+source))
	require.NoError(t, err)
	require.Len(t, grants, count)
	return grants
}

func destructiveAccess(t *testing.T, a *authorityWorld, id billing.EntitlementGrantID) billing.EntitlementGrant {
	t.Helper()
	page, err := invoke[*billing.ListPage[billing.EntitlementGrant]](t.Context(), a.alpha, "ListEntitlementGrants", billing.EntitlementGrantListParams{IDs: []billing.EntitlementGrantID{id}})
	require.NoError(t, err)
	require.Len(t, page.Items, 1)
	return page.Items[0]
}

// hostHeldAccess is the host's backend tripping alpha's breaker, five
// revocations an hour: the sixth is refused and opens the trip.
func hostHeldAccess(t *testing.T) (*authorityWorld, []billing.EntitlementGrant, billing.Incident) {
	t.Helper()
	a := newAuthorityWorld(t, merchantHourly(5))
	grants := destructiveAccesses(t, a, 7, "hold-access")
	for i := range 5 {
		{
			_, err := a.alphaRemote.Entitlements().Revoke(t.Context(), grants[i].ID, billing.RevokeEntitlementGrantParams{Reason: "operator correction"})
			require.NoError(t, err)
		}
		require.NotNil(t, destructiveAccess(t, a, grants[i].ID).RevokedAt)
	}
	_, err := a.alphaRemote.Entitlements().Revoke(t.Context(), grants[5].ID, billing.RevokeEntitlementGrantParams{Reason: "operator correction"})
	require.Error(t, err)
	return a, grants, onlyTrip(t, a.alpha)
}

// holdEvidence is the actor whose action opened the hold's incident, its
// target, and who resolved it, as the incident states them now.
func holdEvidence(t *testing.T, client *openrails.Client, hold billing.Incident) (trigger auth.Invoker, target string, resolvedBy *string) {
	t.Helper()
	f := incidentByID(t, client, hold.ID)
	actor, ok := f.Evidence["trigger"].(map[string]any)
	require.True(t, ok, "the hold names whose action opened it: %v", f.Evidence)
	trigger.Issuer, _ = actor["issuer"].(string)
	trigger.ID, _ = actor["id"].(string)
	target, _ = f.Evidence["target"].(string)
	return trigger, target, f.ResolvedBy
}

// holdReviewer is the person a host verified to review holds.
var holdReviewer = auth.Invoker{Issuer: "https://operator.critical.invalid", ID: "verified-human"}

func TestDestructiveControls(t *testing.T) {
	t.Run("OR-J34-S01/ceiling-persists-original-actor-target-and-denied-effect", func(t *testing.T) {
		a, grants, hold := hostHeldAccess(t)
		requireTrip(t, hold, "merchant", "hour", 5, 5)
		require.Equal(t, "revoke_access", hold.Evidence["kind"])
		require.EqualValues(t, 1, hold.Evidence["requested"])
		require.Equal(t, billing.IncidentOpen, hold.Status)
		trigger, target, resolvedBy := holdEvidence(t, a.alpha, hold)
		require.NotEmpty(t, trigger.ID)
		require.NotEmpty(t, trigger.Issuer)
		require.Equal(t, grants[5].ID.UUID().String(), target)
		require.Nil(t, resolvedBy)
		revoked := destructiveAccess(t, a, grants[0].ID)
		require.NotNil(t, revoked.RevokedAt, "the earlier access correction took effect")
		for range 2 {
			_, err := a.alphaRemote.Entitlements().Revoke(t.Context(), grants[5].ID, billing.RevokeEntitlementGrantParams{Reason: "operator correction"})
			require.Error(t, err)
		}
		require.Nil(t, destructiveAccess(t, a, grants[5].ID).RevokedAt)
		trips := incidentsOf(t, a.alpha, incidents.HoldBreaker, "", "")
		require.Len(t, trips, 1)
		require.True(t, trips[0].NeedsPerson)
		require.Equal(t, 1, incidentEvents(t, a.alpha, billing.HostEventIncidentOpened, hold.ID))

		// A deployment's configured lower merchant quota refuses the third revoke.
		low := newAuthorityWorld(t, merchantHourly(2))
		lowGrants := destructiveAccesses(t, low, 3, "low-access")
		for i := range 2 {
			{
				_, err := low.alphaRemote.Entitlements().Revoke(t.Context(), lowGrants[i].ID, billing.RevokeEntitlementGrantParams{Reason: "operator correction"})
				require.NoError(t, err)
			}
		}
		_, err := low.alphaRemote.Entitlements().Revoke(t.Context(), lowGrants[2].ID, billing.RevokeEntitlementGrantParams{Reason: "operator correction"})
		require.Error(t, err)
		requireTrip(t, onlyTrip(t, low.alpha), "merchant", "hour", 2, 2)
	})
	t.Run("OR-J34-S02/noninteractive-and-foreign-authority-cannot-clear-or-forge-actor", func(t *testing.T) {
		a, grants, hold := hostHeldAccess(t)
		// The host's own handle names no person, and the person whose action
		// opened the trip cannot reset it, however the host names them.
		trigger, _, _ := holdEvidence(t, a.alpha, hold)
		self, err := embedded.ActingFor(a.alpha, trigger)
		require.NoError(t, err)
		for _, client := range []*openrails.Client{a.alphaRemote, a.betaRemote, a.alpha, self} {
			_, err := invoke[*billing.Incident](t.Context(), client, "ResolveIncident", hold.ID, billing.ResolveIncidentParams{Reason: "untrusted clear"})
			require.Error(t, err)
		}
		// A person without the merchant's configuration authority cannot.
		support := consoleStaff(t, a, "support-person", billing.MerchantCustomerManage)
		status, raw := a.request(t, "POST", resolveHoldPath(hold.ID), support, billing.ResolveIncidentParams{Reason: "untrusted clear"})
		require.Equal(t, http.StatusForbidden, status, string(raw))
		require.Contains(t, string(raw), `"code":"permission_required"`)
		// An application naming a person as its invoker is still refused.
		path := "/v1/entitlement-grants/" + grants[5].ID.String() + "/revoke"
		status, raw = a.request(t, "POST", path, a.alphaKey.Secret, billing.RevokeEntitlementGrantParams{Reason: "operator correction"}, map[string]string{"X-Actor-ID": a.bob.ID, "X-Invoker-ID": a.bob.ID})
		require.Equal(t, 429, status, string(raw))
		require.Equal(t, billing.IncidentOpen, incidentByID(t, a.alpha, hold.ID).Status)
		require.Nil(t, destructiveAccess(t, a, grants[5].ID).RevokedAt)
		// A person holding the merchant's configuration authority resets it
		// over HTTP: a merchant's trip needs no root unlock.
		reset, err := invoke[*billing.Incident](t.Context(), a.remote(t, a.alpha.MerchantID(), a.aliceToken), "ResolveIncident", hold.ID, billing.ResolveIncidentParams{Reason: "reviewed"})
		require.NoError(t, err)
		require.Equal(t, billing.IncidentResolved, reset.Status)
		_, _, resolvedBy := holdEvidence(t, a.alpha, hold)
		require.NotNil(t, resolvedBy)
		require.Contains(t, *resolvedBy, a.alice.ID)
	})
	t.Run("OR-J34-S03/reviewed-clear-resumes-action-without-replaying-prior-effects", func(t *testing.T) {
		a, grants, hold := hostHeldAccess(t)
		reviewer, err := embedded.ActingFor(a.alpha, holdReviewer)
		require.NoError(t, err)
		reset, err := invoke[*billing.Incident](t.Context(), reviewer, "ResolveIncident", hold.ID, billing.ResolveIncidentParams{Reason: "reviewed seven independent corrections"})
		require.NoError(t, err)
		require.Equal(t, billing.IncidentResolved, reset.Status)
		require.Equal(t, hold.ID, reset.ID)
		_, _, resolvedBy := holdEvidence(t, a.alpha, hold)
		require.NotNil(t, resolvedBy)
		require.Equal(t, holdReviewer.Issuer+"|"+holdReviewer.ID, *resolvedBy, "the reset records the person the host named")
		{
			_, err := a.alphaRemote.Entitlements().Revoke(t.Context(), grants[5].ID, billing.RevokeEntitlementGrantParams{Reason: "operator correction"})
			require.NoError(t, err)
		}
		revoked := destructiveAccess(t, a, grants[5].ID)
		require.NotNil(t, revoked.RevokedAt)
		{
			_, err := a.alphaRemote.Entitlements().Revoke(t.Context(), grants[5].ID, billing.RevokeEntitlementGrantParams{Reason: "operator correction"})
			require.NoError(t, err)
		}
		same(t, revoked.RevokedAt, destructiveAccess(t, a, grants[5].ID).RevokedAt)
		require.Nil(t, destructiveAccess(t, a, grants[6].ID).RevokedAt)
		require.Equal(t, 1, incidentEvents(t, a.alpha, billing.HostEventIncidentResolved, hold.ID))
		require.Equal(t, billing.IncidentResolved, incidentByID(t, a.alpha, hold.ID).Status)
	})
	t.Run("OR-J34-S04/an-application-cannot-resolve-or-dismiss-a-trip", func(t *testing.T) {
		a, grants, hold := hostHeldAccess(t)
		_, err := invoke[*billing.IncidentActionResult](t.Context(), a.alphaRemote, "ActOnIncident", hold.ID, incidents.ActionReleaseHeld, billing.IncidentActionParams{Reason: "attempt bypass"})
		requireCode(t, err, billing.CodePersonRequired)
		_, err = invoke[*billing.Incident](t.Context(), a.alphaRemote, "ResolveIncident", hold.ID, billing.ResolveIncidentParams{Reason: "hide incident"})
		requireCode(t, err, billing.CodePersonRequired)
		_, err = invoke[*billing.Incident](t.Context(), a.alphaRemote, "DismissIncident", hold.ID, billing.DismissIncidentParams{Reason: "hide incident"})
		requireCode(t, err, billing.CodeIncidentNotActionable)
		// Incident operations cannot clear financial authority.
		_, err = a.alphaRemote.Entitlements().Revoke(t.Context(), grants[6].ID, billing.RevokeEntitlementGrantParams{Reason: "another correction"})
		require.Error(t, err)
		require.Equal(t, hold.ID, onlyTrip(t, a.alpha).ID)
		require.Nil(t, destructiveAccess(t, a, grants[5].ID).RevokedAt)
	})
	t.Run("OR-J34-S31/a-remote-handle-refuses-acting-for", func(t *testing.T) {
		a := newAuthorityWorld(t)
		_, err := embedded.ActingFor(a.alphaRemote, holdReviewer)
		require.Error(t, err, "a remote handle's credential names its caller")
		reviewer, err := embedded.ActingFor(a.alpha, holdReviewer)
		require.NoError(t, err)
		_, err = openrails.NewGate(reviewer, openrails.GateDeps{})
		require.Error(t, err, "a gate serves every request, so it takes the merchant's own handle")
		product, err := invoke[*billing.Product](t.Context(), reviewer, "CreateProduct", billing.CreateProductParams{Key: "acted-for", DisplayName: "Acted for"})
		require.NoError(t, err)
		require.Equal(t, "acted-for", product.Key)
	})
}
