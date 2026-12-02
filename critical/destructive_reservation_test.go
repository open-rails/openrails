//go:build integration

package critical_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/destructive"
	"github.com/stretchr/testify/require"
)

// reservationWorld is a merchant allowed two destructive actions an hour, an
// actor with four product-access windows to revoke, and a fixture that stages
// the reservation a crash between admission and start leaves behind.
type reservationWorld struct {
	*authorityWorld
	grants             []billing.ProductAccessGrant
	key                string
	actorIssuer, actor string
	actorKey           string
}

const reservationReason = "operator correction"

func newReservationWorld(t *testing.T, configure ...func(*world)) *reservationWorld {
	t.Helper()
	a := newAuthorityWorld(t, append(configure, merchantHourly(2))...)
	grants := destructiveAccesses(t, a, 4, "reserved-access")
	return &reservationWorld{authorityWorld: a, grants: grants, key: roleKey(t, a, "support", billing.MerchantCustomerManage)}
}

// revoke revokes grant over HTTP, answering the status, Retry-After and body.
func (w *reservationWorld) revoke(t *testing.T, grant billing.ProductAccessGrant) (int, string, []byte) {
	t.Helper()
	body, err := json.Marshal(billing.RevokeProductAccessParams{Reason: reservationReason})
	require.NoError(t, err)
	request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, w.server.URL+"/v1/admin/product-access/"+grant.ID.String()+"/revoke", bytes.NewReader(body))
	require.NoError(t, err)
	request.Header.Set("Authorization", "Bearer "+w.key)
	request.Header.Set("Content-Type", "application/json")
	response, err := w.server.Client().Do(request)
	require.NoError(t, err)
	defer response.Body.Close()
	var raw bytes.Buffer
	_, err = raw.ReadFrom(response.Body)
	require.NoError(t, err)
	return response.StatusCode, response.Header.Get("Retry-After"), raw.Bytes()
}

func (w *reservationWorld) actions() string {
	return pgx.Identifier{w.schema, "destructive_actions"}.Sanitize()
}

// learnActor reads the actor of the revocation of grant.
func (w *reservationWorld) learnActor(t *testing.T, grant billing.ProductAccessGrant) {
	t.Helper()
	require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT actor_issuer, actor_id, actor_key FROM "+w.actions()+" WHERE merchant_id = $1 AND target = $2",
		w.alpha.MerchantID().UUID(), grant.ID.UUID().String()).Scan(&w.actorIssuer, &w.actor, &w.actorKey))
}

// reserve stages the reservation a crash leaves, admitted now; for a grant,
// under the key its revocation by the world's actor uses.
func (w *reservationWorld) reserve(t *testing.T, grant *billing.ProductAccessGrant) uuid.UUID {
	t.Helper()
	target, actionKey := uuid.NewString(), "crashed-"+uuid.NewString()
	if grant != nil {
		target = grant.ID.UUID().String()
		actionKey = "access-revoke:" + target + ":actor:" + w.actorKey + ":terms:" + destructive.Digest(struct {
			Reason string
			AsOf   *time.Time
		}{Reason: reservationReason})
	}
	id := uuid.New()
	_, err := w.pool.Exec(t.Context(), "INSERT INTO "+w.actions()+" (merchant_id, id, kind, target, action_key, request_digest, origin, actor_issuer, actor_id, actor_key, units, admitted_at, state) VALUES ($1, $2, 'revoke_access', $3, $4, $5, 'staff', $6, $7, $8, 1, $9, 'reserved')",
		w.alpha.MerchantID().UUID(), id, target, actionKey, destructive.Digest(struct {
			Reason string
			AsOf   *time.Time
		}{Reason: reservationReason}), w.actorIssuer, w.actor, w.actorKey, w.clock.Now().UTC())
	require.NoError(t, err)
	return id
}

func (w *reservationWorld) state(t *testing.T, id uuid.UUID) string {
	t.Helper()
	var state string
	require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT state FROM "+w.actions()+" WHERE merchant_id = $1 AND id = $2", w.alpha.MerchantID().UUID(), id).Scan(&state))
	return state
}

func TestDestructiveReservations(t *testing.T) {
	t.Run("OR-J34-S32/local-reservations-leave-external-capacity-available", func(t *testing.T) {
		w := newReservationWorld(t)
		status, _, raw := w.revoke(t, w.grants[0])
		require.Equal(t, http.StatusNoContent, status, string(raw))
		w.learnActor(t, w.grants[0])
		w.reserve(t, nil)
		dispatches(t, w.world, w.alpha, 2, "external-after-local-reservation")
		heldDispatch(t, providerDispatch(t.Context(), w.world, w.alpha, "third-external"))
		require.EqualValues(t, 2, onlyTrip(t, w.alpha).Observed)
	})
	t.Run("OR-J34-S33/a-local-reservation-can-start-during-an-external-hold", func(t *testing.T) {
		w := newReservationWorld(t)
		status, _, raw := w.revoke(t, w.grants[0])
		require.Equal(t, http.StatusNoContent, status, string(raw))
		w.learnActor(t, w.grants[0])
		reserved := w.reserve(t, &w.grants[1])
		dispatches(t, w.world, w.alpha, 2, "external-fill")
		heldDispatch(t, providerDispatch(t.Context(), w.world, w.alpha, "third-external"))
		status, _, raw = w.revoke(t, w.grants[1])
		require.Equal(t, http.StatusNoContent, status, string(raw))
		require.Equal(t, "succeeded", w.state(t, reserved))
		require.NotNil(t, destructiveAccess(t, w.authorityWorld, w.grants[1].ID).RevokedAt)
		require.Nil(t, onlyTrip(t, w.alpha).ClearedAt)
	})
}
