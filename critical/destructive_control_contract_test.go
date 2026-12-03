//go:build integration

package critical_test

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/authkit/auth"
	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/stretchr/testify/require"
)

func destructiveAccesses(t *testing.T, a *authorityWorld, count int, source string) []billing.ProductAccessGrant {
	t.Helper()
	product, err := invoke[*billing.Product](t.Context(), a.alpha, "CreateProduct", billing.CreateProductParams{Key: source, DisplayName: source})
	require.NoError(t, err)
	items := make([]billing.CreateProductAccessParams, count)
	for i := range items {
		items[i] = billing.CreateProductAccessParams{CustomerID: billing.CustomerID(uuid.New()), ProductID: product.ID}
	}
	grants, err := a.alpha.Access().Grant(t.Context(), "destructive-"+source, items)
	require.NoError(t, err)
	require.Len(t, grants, count)
	return grants
}

func destructiveAccess(t *testing.T, a *authorityWorld, id billing.ProductAccessID) billing.ProductAccessGrant {
	t.Helper()
	page, err := invoke[*billing.ListPage[billing.ProductAccessGrant]](t.Context(), a.alpha, "ListProductAccess", billing.ProductAccessListParams{IDs: []billing.ProductAccessID{id}})
	require.NoError(t, err)
	require.Len(t, page.Items, 1)
	return page.Items[0]
}

// hostHeldAccess is the host's backend tripping alpha's breaker, five
// revocations an hour: the sixth is refused and opens the trip.
func hostHeldAccess(t *testing.T) (*authorityWorld, []billing.ProductAccessGrant, billing.DestructiveHold) {
	t.Helper()
	a := newAuthorityWorld(t, merchantHourly(5))
	grants := destructiveAccesses(t, a, 7, "hold-access")
	for i := range 5 {
		require.NoError(t, a.alphaRemote.Access().Revoke(t.Context(), grants[i].ID, billing.RevokeProductAccessParams{Reason: "operator correction"}))
		require.NotNil(t, destructiveAccess(t, a, grants[i].ID).RevokedAt)
	}
	err := a.alphaRemote.Access().Revoke(t.Context(), grants[5].ID, billing.RevokeProductAccessParams{Reason: "operator correction"})
	require.Error(t, err)
	holds, err := invoke[*billing.ListPage[billing.DestructiveHold]](t.Context(), a.alpha, "ListDestructiveHolds", billing.DestructiveHoldListParams{})
	require.NoError(t, err)
	require.Len(t, holds.Items, 1)
	return a, grants, holds.Items[0]
}

// holdEvidence is the actor whose action opened hold, its target, and who
// cleared it: the private review the standalone server's operator lists.
func holdEvidence(t *testing.T, a *authorityWorld, hold billing.DestructiveHold) (trigger auth.Invoker, target string, clearedBy *auth.Invoker) {
	t.Helper()
	var issuer, id *string
	require.NoError(t, a.pool.QueryRow(t.Context(), "SELECT actor_issuer, actor_id, target, cleared_by_issuer, cleared_by_id FROM "+pgx.Identifier{a.schema, "destructive_holds"}.Sanitize()+" WHERE merchant_id = $1 AND id = $2",
		hold.MerchantID.UUID(), hold.ID.UUID()).Scan(&trigger.Issuer, &trigger.ID, &target, &issuer, &id))
	if issuer != nil && id != nil {
		clearedBy = &auth.Invoker{Issuer: *issuer, ID: *id}
	}
	return trigger, target, clearedBy
}

// holdReviewer is the person a host verified to review holds.
var holdReviewer = auth.Invoker{Issuer: "https://operator.critical.invalid", ID: "verified-human"}

func TestDestructiveControls(t *testing.T) {
	t.Run("OR-J34-S01/ceiling-persists-original-actor-target-and-denied-effect", func(t *testing.T) {
		a, grants, hold := hostHeldAccess(t)
		require.Equal(t, "merchant", hold.Scope)
		require.Equal(t, "revoke_access", hold.Action)
		require.Equal(t, "hour", hold.Window)
		require.EqualValues(t, 5, hold.Observed)
		require.EqualValues(t, 1, hold.Requested)
		require.EqualValues(t, 5, hold.Ceiling)
		require.Nil(t, hold.ClearedAt)
		trigger, target, clearedBy := holdEvidence(t, a, hold)
		require.NotEmpty(t, trigger.ID)
		require.NotEmpty(t, trigger.Issuer)
		require.Equal(t, grants[5].ID.UUID().String(), target)
		require.Nil(t, clearedBy)
		revoked := destructiveAccess(t, a, grants[0].ID)
		require.NotNil(t, revoked.RevokedAt, "the earlier access correction took effect")
		for range 2 {
			err := a.alphaRemote.Access().Revoke(t.Context(), grants[5].ID, billing.RevokeProductAccessParams{Reason: "operator correction"})
			require.Error(t, err)
		}
		require.Nil(t, destructiveAccess(t, a, grants[5].ID).RevokedAt)
		findings, err := invoke[*billing.ListPage[billing.Finding]](t.Context(), a.alpha, "ListFindings", billing.FindingListParams{Type: "life.block.breaker"})
		require.NoError(t, err)
		require.Len(t, findings.Items, 1)
		require.Equal(t, "requires_review", string(findings.Items[0].Status))
		events, err := invoke[*billing.EventPage](t.Context(), a.alpha, "ListEvents", billing.EventListParams{Types: []string{string(billing.HostEventDestructiveHoldOpened)}, Limit: 100})
		require.NoError(t, err)
		require.Len(t, events.Events, 1)
		require.Contains(t, string(events.Events[0].Data), hold.ID.String())
		public, _ := json.Marshal(findings.Items[0])
		require.NotContains(t, string(public), "trigger_actor")

		// A deployment's configured lower merchant quota refuses the third revoke.
		low := newAuthorityWorld(t, merchantHourly(2))
		lowGrants := destructiveAccesses(t, low, 3, "low-access")
		for i := range 2 {
			require.NoError(t, low.alphaRemote.Access().Revoke(t.Context(), lowGrants[i].ID, billing.RevokeProductAccessParams{Reason: "operator correction"}))
		}
		err = low.alphaRemote.Access().Revoke(t.Context(), lowGrants[2].ID, billing.RevokeProductAccessParams{Reason: "operator correction"})
		require.Error(t, err)
		lowHolds, err := invoke[*billing.ListPage[billing.DestructiveHold]](t.Context(), low.alpha, "ListDestructiveHolds", billing.DestructiveHoldListParams{})
		require.NoError(t, err)
		require.Len(t, lowHolds.Items, 1)
		require.Equal(t, "merchant", lowHolds.Items[0].Scope)
		require.EqualValues(t, 2, lowHolds.Items[0].Ceiling)
	})
	t.Run("OR-J34-S02/noninteractive-and-foreign-authority-cannot-clear-or-forge-actor", func(t *testing.T) {
		a, grants, hold := hostHeldAccess(t)
		// The host's own handle names no person, and the person whose action
		// opened the trip cannot reset it, however the host names them.
		trigger, _, _ := holdEvidence(t, a, hold)
		self, err := a.alpha.ActingFor(trigger)
		require.NoError(t, err)
		for _, client := range []*openrails.Client{a.alphaRemote, a.betaRemote, a.alpha, self} {
			_, err := invoke[*billing.DestructiveHold](t.Context(), client, "ClearDestructiveHold", hold.ID, billing.ClearDestructiveHoldParams{Reason: "untrusted clear"})
			require.Error(t, err)
		}
		// A person without the merchant's configuration authority cannot.
		clear := "/v1/merchant/destructive-holds/" + hold.ID.String() + "/clear"
		support := consoleStaff(t, a, "support-person", billing.MerchantCustomerManage)
		status, raw := a.request(t, "POST", clear, support, billing.ClearDestructiveHoldParams{Reason: "untrusted clear"})
		require.Equal(t, http.StatusForbidden, status, string(raw))
		require.Contains(t, string(raw), `"code":"permission_required"`)
		// An application naming a person as its invoker is still refused.
		path := "/v1/admin/product-access/" + grants[5].ID.String() + "/revoke"
		status, raw = a.request(t, "POST", path, a.alphaKey.Secret, billing.RevokeProductAccessParams{Reason: "operator correction"}, map[string]string{"X-Actor-ID": a.bob.ID, "X-Invoker-ID": a.bob.ID})
		require.Equal(t, 429, status, string(raw))
		stored, err := invoke[*billing.ListPage[billing.DestructiveHold]](t.Context(), a.alpha, "ListDestructiveHolds", billing.DestructiveHoldListParams{IDs: []billing.DestructiveHoldID{hold.ID}})
		require.NoError(t, err)
		require.Len(t, stored.Items, 1)
		require.Nil(t, stored.Items[0].ClearedAt)
		require.Nil(t, destructiveAccess(t, a, grants[5].ID).RevokedAt)
		// A person holding the merchant's configuration authority resets it
		// over HTTP: a merchant's trip needs no root unlock.
		cleared, err := invoke[*billing.DestructiveHold](t.Context(), a.remote(t, a.alpha.MerchantID(), a.aliceToken), "ClearDestructiveHold", hold.ID, billing.ClearDestructiveHoldParams{Reason: "reviewed"})
		require.NoError(t, err)
		require.NotNil(t, cleared.ClearedAt)
		_, _, clearedBy := holdEvidence(t, a, hold)
		require.NotNil(t, clearedBy)
		require.Equal(t, a.alice.ID, clearedBy.ID)
	})
	t.Run("OR-J34-S03/reviewed-clear-resumes-action-without-replaying-prior-effects", func(t *testing.T) {
		a, grants, hold := hostHeldAccess(t)
		reviewer, err := a.alpha.ActingFor(holdReviewer)
		require.NoError(t, err)
		cleared, err := invoke[*billing.DestructiveHold](t.Context(), reviewer, "ClearDestructiveHold", hold.ID, billing.ClearDestructiveHoldParams{Reason: "reviewed seven independent corrections"})
		require.NoError(t, err)
		require.NotNil(t, cleared.ClearedAt)
		require.Equal(t, hold.ID, cleared.ID)
		_, _, clearedBy := holdEvidence(t, a, hold)
		require.Equal(t, &holdReviewer, clearedBy, "the clear records the person the host named")
		require.NoError(t, a.alphaRemote.Access().Revoke(t.Context(), grants[5].ID, billing.RevokeProductAccessParams{Reason: "operator correction"}))
		revoked := destructiveAccess(t, a, grants[5].ID)
		require.NotNil(t, revoked.RevokedAt)
		require.NoError(t, a.alphaRemote.Access().Revoke(t.Context(), grants[5].ID, billing.RevokeProductAccessParams{Reason: "operator correction"}))
		require.Equal(t, revoked.RevokedAt, destructiveAccess(t, a, grants[5].ID).RevokedAt)
		require.Nil(t, destructiveAccess(t, a, grants[6].ID).RevokedAt)
		events, err := invoke[*billing.EventPage](t.Context(), a.alpha, "ListEvents", billing.EventListParams{Types: []string{string(billing.HostEventDestructiveHoldCleared)}, Limit: 100})
		require.NoError(t, err)
		require.Len(t, events.Events, 1)
		stored, err := invoke[*billing.ListPage[billing.DestructiveHold]](t.Context(), a.alpha, "ListDestructiveHolds", billing.DestructiveHoldListParams{IDs: []billing.DestructiveHoldID{hold.ID}})
		require.NoError(t, err)
		require.Len(t, stored.Items, 1)
		require.NotNil(t, stored.Items[0].ClearedAt)
	})
	t.Run("OR-J34-S04/finding-resolution-cannot-bypass-destructive-hold", func(t *testing.T) {
		a, grants, hold := hostHeldAccess(t)
		findings, err := invoke[*billing.ListPage[billing.Finding]](t.Context(), a.alpha, "ListFindings", billing.FindingListParams{Type: "life.block.breaker"})
		require.NoError(t, err)
		require.Len(t, findings.Items, 1)
		_, err = invoke[*billing.FindingResolution](t.Context(), a.alphaRemote, "ResolveFinding", findings.Items[0].ID, billing.ResolveFindingParams{Outcome: billing.FindingApprove, Notes: "attempt bypass"})
		require.Error(t, err)
		_, err = invoke[*billing.FindingResolution](t.Context(), a.alphaRemote, "ResolveFinding", findings.Items[0].ID, billing.ResolveFindingParams{Outcome: billing.FindingResolve, Notes: "hide incident"})
		require.Error(t, err)
		var refusal *billing.StatusError
		require.ErrorAs(t, err, &refusal)
		require.Equal(t, billing.CodePermissionRequired, refusal.Code)
		// Finding presentation operations cannot clear financial authority.
		err = a.alphaRemote.Access().Revoke(t.Context(), grants[6].ID, billing.RevokeProductAccessParams{Reason: "another correction"})
		require.Error(t, err)
		stored, err := invoke[*billing.ListPage[billing.DestructiveHold]](t.Context(), a.alpha, "ListDestructiveHolds", billing.DestructiveHoldListParams{})
		require.NoError(t, err)
		require.Len(t, stored.Items, 1)
		require.Equal(t, hold.ID, stored.Items[0].ID)
		require.Nil(t, stored.Items[0].ClearedAt)
		require.Nil(t, destructiveAccess(t, a, grants[5].ID).RevokedAt)
	})
	t.Run("OR-J34-S31/a-remote-handle-refuses-acting-for", func(t *testing.T) {
		a := newAuthorityWorld(t)
		_, err := a.alphaRemote.ActingFor(holdReviewer)
		require.Error(t, err, "a remote handle's credential names its caller")
		reviewer, err := a.alpha.ActingFor(holdReviewer)
		require.NoError(t, err)
		_, err = openrails.NewGate(reviewer, openrails.GateDeps{})
		require.Error(t, err, "a gate serves every request, so it takes the merchant's own handle")
		product, err := invoke[*billing.Product](t.Context(), reviewer, "CreateProduct", billing.CreateProductParams{Key: "acted-for", DisplayName: "Acted for"})
		require.NoError(t, err)
		require.Equal(t, "acted-for", product.Key)
	})
}
