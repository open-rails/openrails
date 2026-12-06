//go:build integration

package critical_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/helpers/notify/webhook"
	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/billing/ops"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/db/gen"
	internalengine "github.com/open-rails/openrails/internal/engine"
	"github.com/open-rails/openrails/internal/eventlog"
	"github.com/open-rails/openrails/internal/eventnotice"
	"github.com/open-rails/openrails/internal/jobargs"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/merchantarchive"
	"github.com/open-rails/openrails/internal/modules/webhookendpoints"
	riverjobs "github.com/open-rails/openrails/internal/river"
	"github.com/open-rails/openrails/internal/vaulttest"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/stretchr/testify/require"
)

func newWebhookEndpointWorld(t *testing.T) (*authorityWorld, *vaulttest.Vault) {
	t.Helper()
	addr, token := os.Getenv("OPENRAILS_CRITICAL_VAULT_ADDR"), os.Getenv("OPENRAILS_CRITICAL_VAULT_TOKEN")
	require.NotEmpty(t, addr, "webhook endpoint tests require real Vault")
	require.NotEmpty(t, token)
	t.Setenv(vaulttest.AddrEnv, addr)
	t.Setenv(vaulttest.TokenEnv, token)
	v := vaulttest.New(t)
	a := newAuthorityWorld(t, fullWrites, func(w *world) {
		w.cfg.Vault = v.Config()
		w.deps.Vault = v.Client()
		for i := range w.cfg.Merchants {
			w.cfg.Merchants[i].DisplayName = ""
		}
	})
	return a, v
}

type failingSecretStore struct {
	putErr       error
	deleteErr    error
	deleteCalled bool
	inner        webhookendpoints.SecretStore
}

func (f *failingSecretStore) Get(ctx context.Context, mid billing.MerchantID, id billing.WebhookEndpointID) (webhookendpoints.SecretBundle, int64, bool, error) {
	return f.inner.Get(ctx, mid, id)
}

func (f *failingSecretStore) Put(ctx context.Context, mid billing.MerchantID, id billing.WebhookEndpointID, b webhookendpoints.SecretBundle, expectedCAS int64) (int64, error) {
	if f.putErr != nil {
		return 0, f.putErr
	}
	return f.inner.Put(ctx, mid, id, b, expectedCAS)
}

func (f *failingSecretStore) Delete(ctx context.Context, mid billing.MerchantID, id billing.WebhookEndpointID) error {
	f.deleteCalled = true
	if f.deleteErr != nil {
		return f.deleteErr
	}
	return f.inner.Delete(ctx, mid, id)
}

type errSecretReader struct {
	err error
}

func (e errSecretReader) ActiveSecrets(context.Context, billing.MerchantID, billing.WebhookEndpointID, time.Time) ([]string, error) {
	return nil, e.err
}

func TestWebhookEndpoints(t *testing.T) {
	t.Run("crud-secret-lifecycle-rotation-pagination-audit-and-archive-safety", func(t *testing.T) {
		a, _ := newWebhookEndpointWorld(t)
		ctx := t.Context()
		rt := internalengine.Graph(a.engine).Runtime
		mid := a.alpha.MerchantID()

		// Advance the merchant's eventlog_streams.position so we verify new
		// endpoints initialize cursor_position to the current head (no backfill).
		_, err := a.pool.Exec(ctx,
			"UPDATE "+pgx.Identifier{a.schema, "eventlog_streams"}.Sanitize()+" SET position = 77 WHERE merchant_id = $1",
			mid.UUID())
		require.NoError(t, err)

		configCred := consoleStaff(t, a, "webhook-admin", billing.MerchantConfigRead, billing.MerchantConfigManage)

		// 1. Create via HTTP (201) with uppercase scheme -> normalized to lowercase, returns signing_secret once.
		status, rawCreate := a.request(t, http.MethodPost, "/v1/webhook-endpoints", configCred, map[string]any{
			"url":         "HTTPS://hooks.example.com/openrails",
			"description": "Primary billing receiver",
			"event_types": []string{"payment.settled", "invoice.paid", "invoice.paid"},
		})
		require.Equal(t, http.StatusCreated, status, string(rawCreate))

		var created billing.WebhookEndpointWithSecret
		require.NoError(t, json.Unmarshal(rawCreate, &created))
		require.True(t, strings.HasPrefix(created.ID.String(), "we_"))
		require.Equal(t, "https://hooks.example.com/openrails", created.URL)
		require.NotNil(t, created.Description)
		require.Equal(t, "Primary billing receiver", *created.Description)
		require.Equal(t, billing.WebhookEndpointStatusEnabled, created.Status)
		require.Equal(t, []string{"invoice.paid", "payment.settled"}, created.EventTypes)
		require.True(t, strings.HasPrefix(created.SigningSecret, "whsec_"))
		require.Len(t, created.SecretHint, 4)
		require.NotContains(t, created.SecretHint, "=")
		require.True(t, strings.HasSuffix(strings.TrimRight(created.SigningSecret, "="), created.SecretHint))
		require.NotContains(t, created.SecretHint, "whsec_")
		require.Equal(t, int32(1), created.SecretVersion)
		require.Nil(t, created.SecretRotatedAt)
		require.Nil(t, created.PreviousSecretExpiresAt)

		// Verify cursor_position initialized from eventlog_streams.position (77)
		// and NO secret material is present in Postgres.
		var cursorPos int64
		var rowJSON string
		require.NoError(t, a.pool.QueryRow(ctx,
			"SELECT cursor_position, to_jsonb(t)::text FROM "+pgx.Identifier{a.schema, "webhook_endpoints"}.Sanitize()+" t WHERE merchant_id = $1 AND id = $2",
			mid.UUID(), created.ID.UUID()).Scan(&cursorPos, &rowJSON))
		require.Equal(t, int64(77), cursorPos)
		require.NotContains(t, rowJSON, "whsec_")
		require.NotContains(t, rowJSON, created.SigningSecret)

		// 2. GET single -> never returns signing_secret.
		status, rawGet := a.request(t, http.MethodGet, "/v1/webhook-endpoints/"+created.ID.String(), configCred, nil)
		require.Equal(t, http.StatusOK, status, string(rawGet))
		require.NotContains(t, string(rawGet), "signing_secret")
		require.NotContains(t, string(rawGet), created.SigningSecret)

		gotSDK, err := a.alpha.WebhookEndpoints().Get(ctx, created.ID)
		require.NoError(t, err)
		require.Equal(t, created.ID, gotSDK.ID)
		require.Equal(t, created.URL, gotSDK.URL)
		require.Equal(t, created.Description, gotSDK.Description)
		require.Equal(t, created.Status, gotSDK.Status)
		require.Equal(t, created.EventTypes, gotSDK.EventTypes)
		require.Equal(t, created.SecretHint, gotSDK.SecretHint)
		require.Equal(t, created.SecretVersion, gotSDK.SecretVersion)
		sameInstant(t, created.CreatedAt, gotSDK.CreatedAt)
		sameInstant(t, created.UpdatedAt, gotSDK.UpdatedAt)

		// 3. PATCH -> updates URL, clears description, disables endpoint, updates event types, never returns secret.
		status, rawPatch := a.request(t, http.MethodPatch, "/v1/webhook-endpoints/"+created.ID.String(), configCred, map[string]any{
			"url":         "http://127.0.0.1:9090/webhooks",
			"description": "",
			"status":      "disabled",
			"event_types": []string{"*"},
		})
		require.Equal(t, http.StatusOK, status, string(rawPatch))
		require.NotContains(t, string(rawPatch), "signing_secret")
		var patched billing.WebhookEndpoint
		require.NoError(t, json.Unmarshal(rawPatch, &patched))
		require.Equal(t, "http://127.0.0.1:9090/webhooks", patched.URL)
		require.Nil(t, patched.Description)
		require.Equal(t, billing.WebhookEndpointStatusDisabled, patched.Status)
		require.Equal(t, []string{"*"}, patched.EventTypes)

		// Explicit empty event_types fails identically over HTTP and embedded SDK (400 webhook_invalid).
		status, rawEmptyEvents := a.request(t, http.MethodPatch, "/v1/webhook-endpoints/"+created.ID.String(), configCred, map[string]any{
			"event_types": []string{},
		})
		require.Equal(t, http.StatusBadRequest, status, string(rawEmptyEvents))
		require.Contains(t, string(rawEmptyEvents), string(billing.CodeWebhookInvalid))

		emptyTypes := []string{}
		_, err = a.alpha.WebhookEndpoints().Update(ctx, created.ID, billing.UpdateWebhookEndpointParams{
			EventTypes: &emptyTypes,
		})
		var emptyErr *billing.StatusError
		require.ErrorAs(t, err, &emptyErr)
		require.Equal(t, http.StatusBadRequest, emptyErr.Status)
		require.Equal(t, billing.CodeWebhookInvalid, emptyErr.Code)

		// Validation refusals -> 400 webhook_invalid.
		status, rawBadURL := a.request(t, http.MethodPatch, "/v1/webhook-endpoints/"+created.ID.String(), configCred, map[string]any{
			"url": "https://169.254.169.254/latest/meta-data",
		})
		require.Equal(t, http.StatusBadRequest, status, string(rawBadURL))
		require.Contains(t, string(rawBadURL), string(billing.CodeWebhookInvalid))

		status, rawBadEvent := a.request(t, http.MethodPatch, "/v1/webhook-endpoints/"+created.ID.String(), configCred, map[string]any{
			"event_types": []string{"not.real.event"},
		})
		require.Equal(t, http.StatusBadRequest, status, string(rawBadEvent))
		require.Contains(t, string(rawBadEvent), string(billing.CodeWebhookInvalid))

		// 4. Create a second (enabled) endpoint via Go SDK and test List filtering + cursor pagination.
		a.clock.Advance(time.Second)
		second, err := a.alpha.WebhookEndpoints().Create(ctx, billing.CreateWebhookEndpointParams{
			URL:        "https://hooks2.example.com/events",
			EventTypes: []string{string(billing.HostEventSubscriptionCreated)},
		})
		require.NoError(t, err)
		require.True(t, strings.HasPrefix(second.SigningSecret, "whsec_"))

		// HTTP List with limit=1 and cursor pagination, never leaks signing_secret.
		status, rawList1 := a.request(t, http.MethodGet, "/v1/webhook-endpoints?limit=1", configCred, nil)
		require.Equal(t, http.StatusOK, status, string(rawList1))
		require.NotContains(t, string(rawList1), "signing_secret")
		var page1 billing.ListPage[billing.WebhookEndpoint]
		require.NoError(t, json.Unmarshal(rawList1, &page1))
		require.Len(t, page1.Items, 1)
		require.Equal(t, second.ID, page1.Items[0].ID)
		require.True(t, page1.HasMore)
		require.NotEmpty(t, page1.Next)

		status, rawList2 := a.request(t, http.MethodGet, "/v1/webhook-endpoints?limit=1&cursor="+page1.Next, configCred, nil)
		require.Equal(t, http.StatusOK, status, string(rawList2))
		var page2 billing.ListPage[billing.WebhookEndpoint]
		require.NoError(t, json.Unmarshal(rawList2, &page2))
		require.Len(t, page2.Items, 1)
		require.Equal(t, created.ID, page2.Items[0].ID)
		require.False(t, page2.HasMore)

		// Filter by status=disabled via Go SDK iterator.
		var disabled []billing.WebhookEndpoint
		for ep, err := range a.alpha.WebhookEndpoints().List(ctx, billing.WebhookEndpointListParams{
			Status: ptr(billing.WebhookEndpointStatusDisabled),
		}) {
			require.NoError(t, err)
			disabled = append(disabled, ep)
		}
		require.Len(t, disabled, 1)
		require.Equal(t, created.ID, disabled[0].ID)

		// 5. Rotate secret with grace window (3600s) -> dual-key verification.
		origSecret := created.SigningSecret
		status, rawRot := a.request(t, http.MethodPost, "/v1/webhook-endpoints/"+created.ID.String()+"/rotate-secret", configCred, map[string]any{
			"grace_period_seconds": 3600,
		})
		require.Equal(t, http.StatusOK, status, string(rawRot))
		var rotated billing.WebhookEndpointWithSecret
		require.NoError(t, json.Unmarshal(rawRot, &rotated))
		require.Equal(t, int32(2), rotated.SecretVersion)
		require.NotEqual(t, origSecret, rotated.SigningSecret)
		require.True(t, strings.HasPrefix(rotated.SigningSecret, "whsec_"))
		require.NotContains(t, rotated.SecretHint, "=")
		require.True(t, strings.HasSuffix(strings.TrimRight(rotated.SigningSecret, "="), rotated.SecretHint))
		require.NotNil(t, rotated.SecretRotatedAt)
		require.NotNil(t, rotated.PreviousSecretExpiresAt)
		sameInstant(t, rotated.SecretRotatedAt.Add(time.Hour), *rotated.PreviousSecretExpiresAt)

		// Check Vault holds both secrets during grace window and drops previous after expiry.
		activeNow, err := rt.WebhookEndpoints.ActiveSecrets(ctx, mid, created.ID, a.clock.Now())
		require.NoError(t, err)
		require.Equal(t, []string{rotated.SigningSecret, origSecret}, activeNow)

		// Verify Standard Webhooks dual-signature header works with VerifyEventNotice for both keys.
		noticeBody, err := json.Marshal(billing.EventNotice{
			Type: billing.EventLogUpdated,
			Data: billing.EventNoticeData{MerchantID: mid, Position: 77},
		})
		require.NoError(t, err)
		signAt := time.Now().UTC()
		hdr := http.Header{}
		hdr.Set("webhook-id", "msg_rot_1")
		hdr.Set("webhook-timestamp", strconv.FormatInt(signAt.Unix(), 10))
		hdr.Set("webhook-signature", billing.SignStandardWebhook("msg_rot_1", signAt, noticeBody, activeNow...))
		_, err = openrails.VerifyEventNotice(hdr, noticeBody, rotated.SigningSecret)
		require.NoError(t, err)
		_, err = openrails.VerifyEventNotice(hdr, noticeBody, origSecret)
		require.NoError(t, err)

		activeAfterExpiry, err := rt.WebhookEndpoints.ActiveSecrets(ctx, mid, created.ID, rotated.PreviousSecretExpiresAt.Add(time.Second))
		require.NoError(t, err)
		require.Equal(t, []string{rotated.SigningSecret}, activeAfterExpiry)

		// 6. Rotate with grace_period_seconds == 0 -> immediate cutoff.
		immediate, err := a.alpha.WebhookEndpoints().RotateSecret(ctx, created.ID, billing.RotateWebhookSecretParams{
			GracePeriodSeconds: ptr(0),
		})
		require.NoError(t, err)
		require.Equal(t, int32(3), immediate.SecretVersion)
		require.Nil(t, immediate.PreviousSecretExpiresAt)
		activeImmediate, err := rt.WebhookEndpoints.ActiveSecrets(ctx, mid, created.ID, a.clock.Now())
		require.NoError(t, err)
		require.Equal(t, []string{immediate.SigningSecret}, activeImmediate)

		// 7. Delete -> returns 200 DeleteResult, soft-deletes row, removes Vault secret post-commit, subsequent reads return 404 resource_not_found.
		status, rawDel := a.request(t, http.MethodDelete, "/v1/webhook-endpoints/"+created.ID.String(), configCred, nil)
		require.Equal(t, http.StatusOK, status, string(rawDel))
		var delRes billing.DeleteResult
		require.NoError(t, json.Unmarshal(rawDel, &delRes))
		require.Equal(t, created.ID.String(), delRes.ID)
		require.True(t, delRes.Deleted)

		// Secret is removed from Vault.
		_, err = rt.WebhookEndpoints.ActiveSecrets(ctx, mid, created.ID, a.clock.Now())
		require.Error(t, err)

		// All endpoint-scoped operations return 404 resource_not_found with param "webhook_endpoint".
		for _, tc := range []struct {
			method string
			path   string
			body   any
		}{
			{http.MethodGet, "/v1/webhook-endpoints/" + created.ID.String(), nil},
			{http.MethodPatch, "/v1/webhook-endpoints/" + created.ID.String(), map[string]any{"status": "enabled"}},
			{http.MethodDelete, "/v1/webhook-endpoints/" + created.ID.String(), nil},
			{http.MethodPost, "/v1/webhook-endpoints/" + created.ID.String() + "/rotate-secret", map[string]any{}},
		} {
			st, body := a.request(t, tc.method, tc.path, configCred, tc.body)
			require.Equal(t, http.StatusNotFound, st, "%s %s: %s", tc.method, tc.path, string(body))
			var env struct {
				Error struct {
					Code  string `json:"code"`
					Param string `json:"param"`
				} `json:"error"`
			}
			require.NoError(t, json.Unmarshal(body, &env))
			require.Equal(t, string(billing.CodeResourceNotFound), env.Error.Code)
			require.Equal(t, "webhook_endpoint", env.Error.Param)
		}

		// Non-existent endpoint ID also returns 404 resource_not_found with param "webhook_endpoint".
		missingID := billing.WebhookEndpointID(uuid.New())
		stMissing, bodyMissing := a.request(t, http.MethodGet, "/v1/webhook-endpoints/"+missingID.String(), configCred, nil)
		require.Equal(t, http.StatusNotFound, stMissing, string(bodyMissing))
		require.Contains(t, string(bodyMissing), string(billing.CodeResourceNotFound))
		require.Contains(t, string(bodyMissing), `"webhook_endpoint"`)

		// 8. Verify merchant_config_changes recorded create/update/rotate/delete with ZERO secret material.
		rows, err := a.pool.Query(ctx,
			"SELECT action, changes::text FROM "+pgx.Identifier{a.schema, "merchant_config_changes"}.Sanitize()+
				" WHERE merchant_id = $1 AND object_type = 'webhook_endpoint' AND object_id = $2 ORDER BY occurred_at, id",
			mid.UUID(), created.ID.String())
		require.NoError(t, err)
		defer rows.Close()
		var actions []string
		for rows.Next() {
			var action, changes string
			require.NoError(t, rows.Scan(&action, &changes))
			actions = append(actions, action)
			require.NotContains(t, changes, "whsec_")
			require.NotContains(t, changes, origSecret)
			require.NotContains(t, changes, rotated.SigningSecret)
			require.NotContains(t, changes, immediate.SigningSecret)
		}
		require.NoError(t, rows.Err())
		require.Equal(t, []string{"create", "update", "update", "update", "delete"}, actions)

		// 9. Merchant archive export succeeds cleanly and never leaks any whsec_ secret.
		var archiveBuf bytes.Buffer
		require.NoError(t, merchantarchive.Export(ctx, rt.DB, a.clock, mid, &archiveBuf))
		require.NotEmpty(t, archiveBuf.Bytes())
		require.NotContains(t, archiveBuf.String(), "whsec_")
		require.NotContains(t, archiveBuf.String(), origSecret)
		require.NotContains(t, archiveBuf.String(), second.SigningSecret)
	})

	t.Run("max-16-active-endpoints-and-vault-failure-safety", func(t *testing.T) {
		a, v := newWebhookEndpointWorld(t)
		ctx := t.Context()
		rt := internalengine.Graph(a.engine).Runtime
		mid := a.alpha.MerchantID()

		// Create 16 endpoints (the maximum).
		createdIDs := make([]billing.WebhookEndpointID, 0, billing.MaxWebhookEndpoints)
		for i := range billing.MaxWebhookEndpoints {
			ep, err := a.alpha.WebhookEndpoints().Create(ctx, billing.CreateWebhookEndpointParams{
				URL:        "https://hooks.example.com/ep-" + strconv.Itoa(i),
				EventTypes: []string{"*"},
			})
			require.NoError(t, err, "endpoint %d", i)
			createdIDs = append(createdIDs, ep.ID)
		}

		// 17th fails with 409 webhook_endpoint_limit_reached.
		_, err := a.alpha.WebhookEndpoints().Create(ctx, billing.CreateWebhookEndpointParams{
			URL:        "https://hooks.example.com/ep-overflow",
			EventTypes: []string{"*"},
		})
		var statusErr *billing.StatusError
		require.ErrorAs(t, err, &statusErr)
		require.Equal(t, http.StatusConflict, statusErr.Status)
		require.Equal(t, billing.CodeWebhookEndpointLimitReached, statusErr.Code)

		// Soft-deleting one frees a slot.
		delRes, err := a.alpha.WebhookEndpoints().Delete(ctx, createdIDs[0])
		require.NoError(t, err)
		require.True(t, delRes.Deleted)

		// Simulate Vault failure on Create -> Postgres transaction rolls back, active count stays 15.
		vaultStore, err := webhookendpoints.NewVaultSecretStore(rt.Vault.KV, v.Config().ScopePrefix)
		require.NoError(t, err)
		failingCreateSvc := webhookendpoints.NewService(rt.Log, rt.DB, &failingSecretStore{
			putErr: errors.New("simulated vault write outage"),
			inner:  vaultStore,
		}, rt.Clock)
		_, err = failingCreateSvc.Create(ctx, mid, billing.CreateWebhookEndpointParams{
			URL:        "https://hooks.example.com/rollback-test",
			EventTypes: []string{"*"},
		})
		require.Error(t, err)

		var activeCount int64
		require.NoError(t, a.pool.QueryRow(ctx,
			"SELECT count(*) FROM "+pgx.Identifier{a.schema, "webhook_endpoints"}.Sanitize()+" WHERE merchant_id = $1 AND deleted_at IS NULL",
			mid.UUID()).Scan(&activeCount))
		require.Equal(t, int64(billing.MaxWebhookEndpoints-1), activeCount)

		// A DB failure during Delete (cancelled context) MUST NOT delete the Vault secret!
		spyStore := &failingSecretStore{inner: vaultStore}
		spySvc := webhookendpoints.NewService(rt.Log, rt.DB, spyStore, rt.Clock)
		cancelledCtx, cancel := context.WithCancel(ctx)
		cancel()
		_, err = spySvc.Delete(cancelledCtx, mid, createdIDs[1])
		require.Error(t, err)
		require.False(t, spyStore.deleteCalled, "Vault.Delete must not be called when DB tx fails")
		secretsStillIntact, err := rt.WebhookEndpoints.ActiveSecrets(ctx, mid, createdIDs[1], a.clock.Now())
		require.NoError(t, err)
		require.Len(t, secretsStillIntact, 1)

		// When Vault.Delete fails AFTER DB commit, Delete still succeeds and the endpoint is soft-deleted (404).
		postCommitFailStore := &failingSecretStore{
			deleteErr: errors.New("simulated post-commit vault delete outage"),
			inner:     vaultStore,
		}
		postCommitFailSvc := webhookendpoints.NewService(rt.Log, rt.DB, postCommitFailStore, rt.Clock)
		res, err := postCommitFailSvc.Delete(ctx, mid, createdIDs[1])
		require.NoError(t, err)
		require.True(t, res.Deleted)
		require.True(t, postCommitFailStore.deleteCalled)
		_, err = a.alpha.WebhookEndpoints().Get(ctx, createdIDs[1])
		var notFoundErr *billing.StatusError
		require.ErrorAs(t, err, &notFoundErr)
		require.Equal(t, http.StatusNotFound, notFoundErr.Status)
		require.Equal(t, billing.CodeResourceNotFound, notFoundErr.Code)

		// Normal creation fills a freed slot cleanly.
		replacement, err := a.alpha.WebhookEndpoints().Create(ctx, billing.CreateWebhookEndpointParams{
			URL:        "https://hooks.example.com/replacement",
			EventTypes: []string{string(billing.HostEventInvoicePaid)},
		})
		require.NoError(t, err)
		require.True(t, slices.Contains(replacement.EventTypes, string(billing.HostEventInvoicePaid)))
	})

	t.Run("dispatch-delivery-dual-key-rotation-test-deliveries-and-replay", func(t *testing.T) {
		a, _ := newWebhookEndpointWorld(t)
		ctx := t.Context()
		rt := internalengine.Graph(a.engine).Runtime
		mid := a.alpha.MerchantID()
		configCred := consoleStaff(t, a, "webhook-delivery-admin", billing.MerchantConfigRead, billing.MerchantConfigManage)

		type receivedWebhook struct {
			Header http.Header
			Body   []byte
		}
		type receiver struct {
			mu       sync.Mutex
			status   int
			respBody []byte
			got      []receivedWebhook
		}
		newReceiver := func() (*receiver, *httptest.Server) {
			rec := &receiver{status: http.StatusOK, respBody: []byte(`{"ok":true}`)}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				rec.mu.Lock()
				rec.got = append(rec.got, receivedWebhook{Header: r.Header.Clone(), Body: body})
				st := rec.status
				rb := rec.respBody
				rec.mu.Unlock()
				w.WriteHeader(st)
				_, _ = w.Write(rb)
			}))
			t.Cleanup(srv.Close)
			return rec, srv
		}
		countOf := func(rec *receiver) int {
			rec.mu.Lock()
			defer rec.mu.Unlock()
			return len(rec.got)
		}
		snapshotOf := func(rec *receiver) []receivedWebhook {
			rec.mu.Lock()
			defer rec.mu.Unlock()
			return slices.Clone(rec.got)
		}
		verifySig := func(t *testing.T, hdr http.Header, body []byte, secret string, now time.Time) {
			t.Helper()
			key, err := webhook.ParseSecret(secret)
			require.NoError(t, err)
			_, err = webhook.Verify(hdr, body, now, key)
			require.NoError(t, err)
		}

		recAll, srvAll := newReceiver()
		recFiltered, srvFiltered := newReceiver()

		epAll, err := a.alpha.WebhookEndpoints().Create(ctx, billing.CreateWebhookEndpointParams{
			URL:        srvAll.URL + "/hooks",
			EventTypes: []string{"*"},
		})
		require.NoError(t, err)

		epFiltered, err := a.alpha.WebhookEndpoints().Create(ctx, billing.CreateWebhookEndpointParams{
			URL:        srvFiltered.URL + "/hooks",
			EventTypes: []string{string(billing.HostEventPaymentSettled)},
		})
		require.NoError(t, err)

		// Append 3 host events + 1 internal notification event BEFORE starting the fleet,
		// verifying coalesced single dispatch job enqueue under LockEventLogStream.
		mctx := merchant.WithID(ctx, mid)
		appendFact := func(ev eventlog.Event) {
			t.Helper()
			require.NoError(t, rt.DB.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
				return eventlog.Append(ctx, rt.DB.NewWithPgxTx(tx).Gen(ctx), ev)
			}))
		}
		now := a.clock.Now().UTC()
		appendFact(eventlog.Event{
			MerchantID: mid.UUID(), ID: "evt_wh_pay_1", Source: "host",
			Type: string(billing.HostEventPaymentSettled), OccurredAt: now,
			SubjectType: "payment", SubjectID: "pay_1",
			Data: []byte(`{"currency":"USD","amount":"15000000"}`),
		})
		appendFact(eventlog.Event{
			MerchantID: mid.UUID(), ID: "evt_wh_cust_1", Source: "host",
			Type: string(billing.HostEventCustomerCreated), OccurredAt: now,
			SubjectType: "customer", SubjectID: "cust_1",
			Data: []byte(`{"customer_id":"cust_1"}`),
		})
		appendFact(eventlog.Event{
			MerchantID: mid.UUID(), ID: "evt_wh_inv_1", Source: "host",
			Type: string(billing.HostEventInvoicePaid), OccurredAt: now,
			SubjectType: "invoice", SubjectID: "in_1",
			Data: []byte(`{"invoice_id":"in_1"}`),
		})
		appendFact(eventlog.Event{
			MerchantID: mid.UUID(), ID: "ntf_internal_1", Source: "notification",
			Type: "balance_low", OccurredAt: now,
			SubjectType: "customer", SubjectID: "cust_1",
			Data: []byte(`{}`),
		})

		// Exactly ONE coalesced openrails.webhook_dispatch job exists for the burst.
		var dispatchCount int
		require.NoError(t, a.pool.QueryRow(ctx,
			"SELECT count(*) FROM "+pgx.Identifier{a.schema + "_river", "river_job"}.Sanitize()+
				" WHERE kind = $1 AND state IN ('available', 'pending', 'retryable', 'running', 'scheduled')",
			jobargs.KindWebhookDispatch).Scan(&dispatchCount))
		require.Equal(t, 1, dispatchCount)

		// Start fleet and wait for deliveries to complete.
		startFleet(t, a.world)
		eventually(t, func() bool {
			return countOf(recAll) == 3 && countOf(recFiltered) == 1
		}, 30*time.Second, 25*time.Millisecond, "all matching host events are delivered")

		allGot := snapshotOf(recAll)
		require.Len(t, allGot, 3)
		gotTypes := make([]string, 0, len(allGot))
		for _, item := range allGot {
			verifySig(t, item.Header, item.Body, epAll.SigningSecret, a.clock.Now())
			var evt billing.Event
			require.NoError(t, json.Unmarshal(item.Body, &evt))
			require.Equal(t, item.Header.Get("webhook-id"), evt.ID)
			require.NotEmpty(t, item.Header.Get("webhook-timestamp"))
			require.Equal(t, mid, evt.MerchantID)
			require.Equal(t, "host", evt.Source)
			gotTypes = append(gotTypes, evt.Type)
			if evt.ID == "evt_wh_pay_1" {
				// Wire money formatting matches GET /v1/events (major-unit decimal).
				var payload map[string]any
				require.NoError(t, json.Unmarshal(evt.Data, &payload))
				require.Equal(t, "15", payload["amount"])
			}
		}
		require.ElementsMatch(t, []string{
			string(billing.HostEventPaymentSettled),
			string(billing.HostEventCustomerCreated),
			string(billing.HostEventInvoicePaid),
		}, gotTypes)

		filteredGot := snapshotOf(recFiltered)
		require.Len(t, filteredGot, 1)
		verifySig(t, filteredGot[0].Header, filteredGot[0].Body, epFiltered.SigningSecret, a.clock.Now())
		var filteredEvt billing.Event
		require.NoError(t, json.Unmarshal(filteredGot[0].Body, &filteredEvt))
		require.Equal(t, "evt_wh_pay_1", filteredEvt.ID)

		// Dual-key rotation: rotate epAll with 1h grace window, emit a new event,
		// and verify BOTH new and previous signing secrets validate the delivered header.
		origSecret := epAll.SigningSecret
		rotated, err := a.alpha.WebhookEndpoints().RotateSecret(ctx, epAll.ID, billing.RotateWebhookSecretParams{
			GracePeriodSeconds: ptr(3600),
		})
		require.NoError(t, err)
		require.NotEqual(t, origSecret, rotated.SigningSecret)

		a.clock.Advance(time.Second)
		appendFact(eventlog.Event{
			MerchantID: mid.UUID(), ID: "evt_wh_rot_1", Source: "host",
			Type: string(billing.HostEventCustomerUpdated), OccurredAt: a.clock.Now().UTC(),
			SubjectType: "customer", SubjectID: "cust_1",
			Data: []byte(`{"customer_id":"cust_1"}`),
		})
		eventually(t, func() bool { return countOf(recAll) == 4 }, 30*time.Second, 25*time.Millisecond, "rotated event delivered")

		rotGot := snapshotOf(recAll)[3]
		sigHdr := rotGot.Header.Get("webhook-signature")
		require.Len(t, strings.Fields(sigHdr), 2, "dual-key header carries two signatures: %q", sigHdr)
		verifySig(t, rotGot.Header, rotGot.Body, rotated.SigningSecret, a.clock.Now())
		verifySig(t, rotGot.Header, rotGot.Body, origSecret, a.clock.Now())

		// Cross-check Standard Webhooks dual-key signing interop with openrails.VerifyEventNotice.
		noticeBody, err := json.Marshal(billing.EventNotice{
			Type: billing.EventLogUpdated,
			Data: billing.EventNoticeData{MerchantID: mid, Position: 4},
		})
		require.NoError(t, err)
		noticeNow := time.Now().UTC()
		noticeHdr := http.Header{}
		noticeHdr.Set("webhook-id", "msg_rot_interop")
		noticeHdr.Set("webhook-timestamp", strconv.FormatInt(noticeNow.Unix(), 10))
		noticeHdr.Set("webhook-signature", billing.SignStandardWebhook("msg_rot_interop", noticeNow, noticeBody, rotated.SigningSecret, origSecret))
		_, err = openrails.VerifyEventNotice(noticeHdr, noticeBody, rotated.SigningSecret)
		require.NoError(t, err)
		_, err = openrails.VerifyEventNotice(noticeHdr, noticeBody, origSecret)
		require.NoError(t, err)

		// POST /v1/webhook-endpoints/{id}/test -> 202, delivers webhook.test payload.
		a.clock.Advance(time.Second)
		status, rawTest := a.request(t, http.MethodPost, "/v1/webhook-endpoints/"+epAll.ID.String()+"/test", configCred, nil)
		require.Equal(t, http.StatusAccepted, status, string(rawTest))
		var testDel billing.WebhookDelivery
		require.NoError(t, json.Unmarshal(rawTest, &testDel))
		require.True(t, strings.HasPrefix(testDel.ID.String(), "whd_"))
		require.Equal(t, epAll.ID, testDel.EndpointID)
		require.True(t, strings.HasPrefix(testDel.EventID, "evt_test_"))
		require.Equal(t, "webhook.test", testDel.EventType)
		require.True(t, testDel.IsTest)
		require.Equal(t, billing.WebhookDeliveryStatusPending, testDel.Status)

		eventually(t, func() bool { return countOf(recAll) == 5 }, 30*time.Second, 25*time.Millisecond, "test ping delivered")
		testGot := snapshotOf(recAll)[4]
		verifySig(t, testGot.Header, testGot.Body, rotated.SigningSecret, a.clock.Now())
		var testPayload struct {
			ID        string `json:"id"`
			Type      string `json:"type"`
			CreatedAt string `json:"created_at"`
			Data      struct {
				EndpointID string `json:"endpoint_id"`
			} `json:"data"`
		}
		require.NoError(t, json.Unmarshal(testGot.Body, &testPayload))
		require.Equal(t, testDel.EventID, testPayload.ID)
		require.Equal(t, "webhook.test", testPayload.Type)
		require.Equal(t, epAll.ID.String(), testPayload.Data.EndpointID)

		// Test ping failure: single attempt only (immediately transitions to failed, no retry).
		recAll.mu.Lock()
		recAll.status = http.StatusInternalServerError
		recAll.respBody = append([]byte("boom\x00\xff"), bytes.Repeat([]byte("x"), 2048)...)
		recAll.mu.Unlock()

		a.clock.Advance(time.Second)
		failedPing, err := a.alpha.WebhookEndpoints().Test(ctx, epAll.ID)
		require.NoError(t, err)
		eventually(t, func() bool {
			for d, err := range a.alpha.WebhookEndpoints().ListDeliveries(ctx, epAll.ID, billing.WebhookDeliveryListParams{
				Status: ptr(billing.WebhookDeliveryStatusFailed),
			}) {
				if err == nil && d.ID == failedPing.ID {
					return true
				}
			}
			return false
		}, 30*time.Second, 25*time.Millisecond, "failed test ping transitions immediately to failed")

		var foundFailed *billing.WebhookDelivery
		for d, err := range a.alpha.WebhookEndpoints().ListDeliveries(ctx, epAll.ID, billing.WebhookDeliveryListParams{
			Status:    ptr(billing.WebhookDeliveryStatusFailed),
			EventType: ptr("webhook.test"),
		}) {
			require.NoError(t, err)
			if d.ID == failedPing.ID {
				copyDel := d
				foundFailed = &copyDel
			}
		}
		require.NotNil(t, foundFailed)
		require.Equal(t, int32(1), foundFailed.Attempts)
		require.NotNil(t, foundFailed.LastStatusCode)
		require.Equal(t, int32(500), *foundFailed.LastStatusCode)
		require.NotNil(t, foundFailed.LastErrorDetail)
		require.Equal(t, "HTTP 500", *foundFailed.LastErrorDetail)
		require.NotNil(t, foundFailed.LastResponseExcerpt)
		require.LessOrEqual(t, len(*foundFailed.LastResponseExcerpt), 1024)
		require.NotContains(t, *foundFailed.LastResponseExcerpt, "\x00")
		require.Nil(t, foundFailed.NextRetryAt)

		// GET /v1/webhook-endpoints/{id}/deliveries pagination + filtering.
		status, rawPage1 := a.request(t, http.MethodGet, "/v1/webhook-endpoints/"+epAll.ID.String()+"/deliveries?limit=2", configCred, nil)
		require.Equal(t, http.StatusOK, status, string(rawPage1))
		var dPage1 billing.ListPage[billing.WebhookDelivery]
		require.NoError(t, json.Unmarshal(rawPage1, &dPage1))
		require.Len(t, dPage1.Items, 2)
		require.True(t, dPage1.HasMore)
		require.NotEmpty(t, dPage1.Next)

		status, rawPage2 := a.request(t, http.MethodGet, "/v1/webhook-endpoints/"+epAll.ID.String()+"/deliveries?limit=10&cursor="+dPage1.Next, configCred, nil)
		require.Equal(t, http.StatusOK, status, string(rawPage2))
		var dPage2 billing.ListPage[billing.WebhookDelivery]
		require.NoError(t, json.Unmarshal(rawPage2, &dPage2))
		require.Len(t, dPage2.Items, 4) // 6 total deliveries on epAll (4 host + 2 test)
		require.False(t, dPage2.HasMore)

		// Restore 200 on receiver and replay the failed delivery via HTTP 202.
		recAll.mu.Lock()
		recAll.status = http.StatusOK
		recAll.respBody = []byte("replayed ok")
		recAll.mu.Unlock()

		a.clock.Advance(time.Second)
		status, rawReplay := a.request(t, http.MethodPost, "/v1/webhook-endpoints/"+epAll.ID.String()+"/deliveries/"+failedPing.ID.String()+"/replay", configCred, nil)
		require.Equal(t, http.StatusAccepted, status, string(rawReplay))
		var replayed billing.WebhookDelivery
		require.NoError(t, json.Unmarshal(rawReplay, &replayed))
		require.NotEqual(t, failedPing.ID, replayed.ID)
		require.Equal(t, failedPing.EventID, replayed.EventID)
		require.Equal(t, failedPing.EventType, replayed.EventType)
		require.Equal(t, failedPing.IsTest, replayed.IsTest)
		require.Equal(t, billing.WebhookDeliveryStatusPending, replayed.Status)

		eventually(t, func() bool {
			for d, err := range a.alpha.WebhookEndpoints().ListDeliveries(ctx, epAll.ID, billing.WebhookDeliveryListParams{
				Status: ptr(billing.WebhookDeliveryStatusSucceeded),
			}) {
				if err == nil && d.ID == replayed.ID {
					return true
				}
			}
			return false
		}, 30*time.Second, 25*time.Millisecond, "replayed delivery succeeds")

		// Missing delivery returns 404 resource_not_found with param "webhook_delivery".
		missingDel := billing.WebhookDeliveryID(uuid.New())
		status, rawMissDel := a.request(t, http.MethodPost, "/v1/webhook-endpoints/"+epAll.ID.String()+"/deliveries/"+missingDel.String()+"/replay", configCred, nil)
		require.Equal(t, http.StatusNotFound, status, string(rawMissDel))
		require.Contains(t, string(rawMissDel), string(billing.CodeResourceNotFound))
		require.Contains(t, string(rawMissDel), `"webhook_delivery"`)

		// Disabled endpoint refuses /test and /replay with 409 resource_conflict.
		_, err = a.alpha.WebhookEndpoints().Update(ctx, epAll.ID, billing.UpdateWebhookEndpointParams{
			Status: ptr(billing.WebhookEndpointStatusDisabled),
		})
		require.NoError(t, err)
		status, rawDisTest := a.request(t, http.MethodPost, "/v1/webhook-endpoints/"+epAll.ID.String()+"/test", configCred, nil)
		require.Equal(t, http.StatusConflict, status, string(rawDisTest))
		require.Contains(t, string(rawDisTest), string(billing.CodeResourceConflict))

		status, rawDisReplay := a.request(t, http.MethodPost, "/v1/webhook-endpoints/"+epAll.ID.String()+"/deliveries/"+failedPing.ID.String()+"/replay", configCred, nil)
		require.Equal(t, http.StatusConflict, status, string(rawDisReplay))
		require.Contains(t, string(rawDisReplay), string(billing.CodeResourceConflict))

		// Deleted endpoint refuses /deliveries, /test, /replay with 404 resource_not_found param "webhook_endpoint".
		_, err = a.alpha.WebhookEndpoints().Delete(ctx, epAll.ID)
		require.NoError(t, err)
		for _, tc := range []struct {
			method string
			path   string
		}{
			{http.MethodGet, "/v1/webhook-endpoints/" + epAll.ID.String() + "/deliveries"},
			{http.MethodPost, "/v1/webhook-endpoints/" + epAll.ID.String() + "/test"},
			{http.MethodPost, "/v1/webhook-endpoints/" + epAll.ID.String() + "/deliveries/" + failedPing.ID.String() + "/replay"},
		} {
			st, body := a.request(t, tc.method, tc.path, configCred, nil)
			require.Equal(t, http.StatusNotFound, st, "%s %s: %s", tc.method, tc.path, string(body))
			require.Contains(t, string(body), string(billing.CodeResourceNotFound))
			require.Contains(t, string(body), `"webhook_endpoint"`)
		}
	})

	t.Run("retries-exhaustion-ssrf-erased-event-and-retention-sweep", func(t *testing.T) {
		a, _ := newWebhookEndpointWorld(t)
		ctx := t.Context()
		rt := internalengine.Graph(a.engine).Runtime
		mid := a.alpha.MerchantID()
		mctx := merchant.WithID(ctx, mid)

		// Receiver that always answers 503.
		failSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte("service unavailable"))
		}))
		t.Cleanup(failSrv.Close)

		ep, err := a.alpha.WebhookEndpoints().Create(ctx, billing.CreateWebhookEndpointParams{
			URL:        failSrv.URL + "/fail",
			EventTypes: []string{"*"},
		})
		require.NoError(t, err)

		// Append host event and run dispatch worker directly (fleet not started so we control every retry).
		require.NoError(t, rt.DB.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
			return eventlog.Append(ctx, rt.DB.NewWithPgxTx(tx).Gen(ctx), eventlog.Event{
				MerchantID: mid.UUID(), ID: "evt_retry_1", Source: "host",
				Type: string(billing.HostEventPaymentFailed), OccurredAt: a.clock.Now().UTC(),
				SubjectType: "payment", SubjectID: "pay_fail_1",
				Data: []byte(`{"currency":"USD","amount":"500"}`),
			})
		}))

		dispatchWorker := &riverjobs.WebhookDispatchWorker{DB: rt.DB, Clock: a.clock, Log: rt.Log}
		require.NoError(t, dispatchWorker.Work(ctx, &river.Job[jobargs.WebhookDispatchArgs]{
			Args: jobargs.WebhookDispatchArgs{MerchantID: mid.UUID()},
		}))

		var delID uuid.UUID
		require.NoError(t, a.pool.QueryRow(ctx,
			"SELECT id FROM "+pgx.Identifier{a.schema, "webhook_deliveries"}.Sanitize()+
				" WHERE merchant_id = $1 AND endpoint_id = $2 AND event_id = 'evt_retry_1'",
			mid.UUID(), ep.ID.UUID()).Scan(&delID))

		deliverWorker := &riverjobs.WebhookDeliverWorker{
			DB:        rt.DB,
			Endpoints: rt.WebhookEndpoints,
			Client:    riverjobs.NewWebhookHTTPClient(),
			Clock:     a.clock,
			Log:       rt.Log,
		}

		// Drive attempts 1..7 -> stays pending with next_retry_at set; attempt 8 -> failed with JobCancelError.
		for attempt := 1; attempt <= jobargs.WebhookDeliverMaxAttempts; attempt++ {
			err := deliverWorker.Work(ctx, &river.Job[jobargs.WebhookDeliverArgs]{
				JobRow: &rivertype.JobRow{Attempt: attempt, MaxAttempts: jobargs.WebhookDeliverMaxAttempts},
				Args:   jobargs.WebhookDeliverArgs{MerchantID: mid.UUID(), DeliveryID: delID},
			})
			require.Error(t, err)

			var dStatus string
			var dAttempts int32
			var nextRetry *time.Time
			require.NoError(t, a.pool.QueryRow(ctx,
				"SELECT status, attempts, next_retry_at FROM "+pgx.Identifier{a.schema, "webhook_deliveries"}.Sanitize()+
					" WHERE merchant_id = $1 AND id = $2",
				mid.UUID(), delID).Scan(&dStatus, &dAttempts, &nextRetry))
			require.Equal(t, int32(attempt), dAttempts)
			if attempt < jobargs.WebhookDeliverMaxAttempts {
				require.Equal(t, "pending", dStatus)
				require.NotNil(t, nextRetry)
			} else {
				var cancelErr *rivertype.JobCancelError
				require.ErrorAs(t, err, &cancelErr)
				require.Equal(t, "failed", dStatus)
				require.Nil(t, nextRetry)
			}
		}

		// SSRF re-validation on delivery: tamper URL in DB to metadata IP -> refuses without retry.
		_, err = a.pool.Exec(ctx,
			"UPDATE "+pgx.Identifier{a.schema, "webhook_endpoints"}.Sanitize()+
				" SET url = 'https://169.254.169.254/latest/meta-data' WHERE merchant_id = $1 AND id = $2",
			mid.UUID(), ep.ID.UUID())
		require.NoError(t, err)
		ssrfDelID := uuid.New()
		_, err = a.pool.Exec(ctx,
			"INSERT INTO "+pgx.Identifier{a.schema, "webhook_deliveries"}.Sanitize()+
				" (merchant_id, id, endpoint_id, event_id, event_type, is_test, status, created_at) VALUES ($1, $2, $3, 'evt_retry_1', 'payment.failed', false, 'pending', $4)",
			mid.UUID(), ssrfDelID, ep.ID.UUID(), a.clock.Now().UTC())
		require.NoError(t, err)
		err = deliverWorker.Work(ctx, &river.Job[jobargs.WebhookDeliverArgs]{
			JobRow: &rivertype.JobRow{Attempt: 1, MaxAttempts: jobargs.WebhookDeliverMaxAttempts},
			Args:   jobargs.WebhookDeliverArgs{MerchantID: mid.UUID(), DeliveryID: ssrfDelID},
		})
		var ssrfCancel *rivertype.JobCancelError
		require.ErrorAs(t, err, &ssrfCancel)
		var ssrfStatus, ssrfDetail string
		require.NoError(t, a.pool.QueryRow(ctx,
			"SELECT status, last_error_detail FROM "+pgx.Identifier{a.schema, "webhook_deliveries"}.Sanitize()+
				" WHERE merchant_id = $1 AND id = $2",
			mid.UUID(), ssrfDelID).Scan(&ssrfStatus, &ssrfDetail))
		require.Equal(t, "failed", ssrfStatus)
		require.Contains(t, ssrfDetail, "not allowed")

		// Transport error sanitization: closed loopback port never leaks raw dial tcp error.
		_, err = a.pool.Exec(ctx,
			"UPDATE "+pgx.Identifier{a.schema, "webhook_endpoints"}.Sanitize()+
				" SET url = 'http://127.0.0.1:1/closed' WHERE merchant_id = $1 AND id = $2",
			mid.UUID(), ep.ID.UUID())
		require.NoError(t, err)
		dialDelID := uuid.New()
		_, err = a.pool.Exec(ctx,
			"INSERT INTO "+pgx.Identifier{a.schema, "webhook_deliveries"}.Sanitize()+
				" (merchant_id, id, endpoint_id, event_id, event_type, is_test, status, created_at) VALUES ($1, $2, $3, 'evt_test_dial', 'webhook.test', true, 'pending', $4)",
			mid.UUID(), dialDelID, ep.ID.UUID(), a.clock.Now().UTC())
		require.NoError(t, err)
		_ = deliverWorker.Work(ctx, &river.Job[jobargs.WebhookDeliverArgs]{
			JobRow: &rivertype.JobRow{Attempt: 1, MaxAttempts: 1},
			Args:   jobargs.WebhookDeliverArgs{MerchantID: mid.UUID(), DeliveryID: dialDelID},
		})
		var dialDetail string
		require.NoError(t, a.pool.QueryRow(ctx,
			"SELECT last_error_detail FROM "+pgx.Identifier{a.schema, "webhook_deliveries"}.Sanitize()+
				" WHERE merchant_id = $1 AND id = $2",
			mid.UUID(), dialDelID).Scan(&dialDetail))
		require.Equal(t, "delivery failed: the destination could not be reached", dialDetail)

		// Erased host event skip: marks delivery failed with "event_erased" and zero attempts.
		_, err = a.pool.Exec(ctx,
			"UPDATE "+pgx.Identifier{a.schema, "webhook_endpoints"}.Sanitize()+
				" SET url = $3 WHERE merchant_id = $1 AND id = $2",
			mid.UUID(), ep.ID.UUID(), failSrv.URL+"/fail")
		require.NoError(t, err)
		_, err = a.pool.Exec(ctx,
			"UPDATE "+pgx.Identifier{a.schema, "eventlog_events"}.Sanitize()+
				" SET subject_id = NULL, data = '{}'::jsonb, erased_at = now() WHERE merchant_id = $1 AND id = 'evt_retry_1'",
			mid.UUID())
		require.NoError(t, err)
		erasedDelID := uuid.New()
		_, err = a.pool.Exec(ctx,
			"INSERT INTO "+pgx.Identifier{a.schema, "webhook_deliveries"}.Sanitize()+
				" (merchant_id, id, endpoint_id, event_id, event_type, is_test, status, created_at) VALUES ($1, $2, $3, 'evt_retry_1', 'payment.failed', false, 'pending', $4)",
			mid.UUID(), erasedDelID, ep.ID.UUID(), a.clock.Now().UTC())
		require.NoError(t, err)
		require.NoError(t, deliverWorker.Work(ctx, &river.Job[jobargs.WebhookDeliverArgs]{
			JobRow: &rivertype.JobRow{Attempt: 1, MaxAttempts: jobargs.WebhookDeliverMaxAttempts},
			Args:   jobargs.WebhookDeliverArgs{MerchantID: mid.UUID(), DeliveryID: erasedDelID},
		}))
		var erasedStatus, erasedDetail string
		var erasedAttempts int32
		require.NoError(t, a.pool.QueryRow(ctx,
			"SELECT status, attempts, last_error_detail FROM "+pgx.Identifier{a.schema, "webhook_deliveries"}.Sanitize()+
				" WHERE merchant_id = $1 AND id = $2",
			mid.UUID(), erasedDelID).Scan(&erasedStatus, &erasedAttempts, &erasedDetail))
		require.Equal(t, "failed", erasedStatus)
		require.Equal(t, int32(0), erasedAttempts)
		require.Equal(t, "event_erased", erasedDetail)

		// Retention sweep (CleanupExpiredDataWorker): prunes >90d webhook_deliveries
		// and >90d soft-deleted webhook_endpoints while preserving fresh rows.
		expiredAt := a.clock.Now().UTC().Add(-91 * 24 * time.Hour)
		freshAt := a.clock.Now().UTC().Add(-10 * 24 * time.Hour)

		expiredDelID := uuid.New()
		freshDelID := uuid.New()
		_, err = a.pool.Exec(ctx,
			"INSERT INTO "+pgx.Identifier{a.schema, "webhook_deliveries"}.Sanitize()+
				" (merchant_id, id, endpoint_id, event_id, event_type, is_test, status, created_at) VALUES "+
				"($1, $2, $3, 'evt_old', 'webhook.test', true, 'succeeded', $4), "+
				"($1, $5, $3, 'evt_fresh', 'webhook.test', true, 'succeeded', $6)",
			mid.UUID(), expiredDelID, ep.ID.UUID(), expiredAt, freshDelID, freshAt)
		require.NoError(t, err)

		oldDeletedEp, err := a.alpha.WebhookEndpoints().Create(ctx, billing.CreateWebhookEndpointParams{
			URL: "https://hooks.example.com/old-deleted", EventTypes: []string{"*"},
		})
		require.NoError(t, err)
		_, err = a.alpha.WebhookEndpoints().Delete(ctx, oldDeletedEp.ID)
		require.NoError(t, err)
		_, err = a.pool.Exec(ctx,
			"UPDATE "+pgx.Identifier{a.schema, "webhook_endpoints"}.Sanitize()+
				" SET deleted_at = $3 WHERE merchant_id = $1 AND id = $2",
			mid.UUID(), oldDeletedEp.ID.UUID(), expiredAt)
		require.NoError(t, err)

		recentDeletedEp, err := a.alpha.WebhookEndpoints().Create(ctx, billing.CreateWebhookEndpointParams{
			URL: "https://hooks.example.com/recent-deleted", EventTypes: []string{"*"},
		})
		require.NoError(t, err)
		_, err = a.alpha.WebhookEndpoints().Delete(ctx, recentDeletedEp.ID)
		require.NoError(t, err)
		_, err = a.pool.Exec(ctx,
			"UPDATE "+pgx.Identifier{a.schema, "webhook_endpoints"}.Sanitize()+
				" SET deleted_at = $3 WHERE merchant_id = $1 AND id = $2",
			mid.UUID(), recentDeletedEp.ID.UUID(), freshAt)
		require.NoError(t, err)

		cleanupWorker := riverjobs.CleanupExpiredDataWorker{
			DB:     rt.DB,
			Clock:  a.clock,
			Config: riverjobs.DefaultCleanupConfig(),
			Log:    rt.Log,
		}
		require.NoError(t, cleanupWorker.Work(ctx, &river.Job[riverjobs.CleanupExpiredDataArgs]{}))

		countRow := func(table string, id uuid.UUID) int {
			t.Helper()
			var n int
			require.NoError(t, a.pool.QueryRow(ctx,
				"SELECT count(*) FROM "+pgx.Identifier{a.schema, table}.Sanitize()+" WHERE merchant_id = $1 AND id = $2",
				mid.UUID(), id).Scan(&n))
			return n
		}
		require.Equal(t, 0, countRow("webhook_deliveries", expiredDelID), "91d delivery purged")
		require.Equal(t, 1, countRow("webhook_deliveries", freshDelID), "10d delivery preserved")
		require.Equal(t, 0, countRow("webhook_endpoints", oldDeletedEp.ID.UUID()), "91d soft-deleted endpoint purged")
		require.Equal(t, 1, countRow("webhook_endpoints", recentDeletedEp.ID.UUID()), "10d soft-deleted endpoint preserved")
		require.Equal(t, 1, countRow("webhook_endpoints", ep.ID.UUID()), "active endpoint preserved")
	})

	t.Run("reenable-no-backfill-readonly-snooze-pre-http-errors-and-pending-guard", func(t *testing.T) {
		a, _ := newWebhookEndpointWorld(t)
		ctx := t.Context()
		rt := internalengine.Graph(a.engine).Runtime
		mid := a.alpha.MerchantID()
		mctx := merchant.WithID(ctx, mid)

		var mu sync.Mutex
		var receivedEventIDs []string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			receivedEventIDs = append(receivedEventIDs, r.Header.Get("webhook-id"))
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("ok"))
		}))
		t.Cleanup(srv.Close)

		gotIDs := func() []string {
			mu.Lock()
			defer mu.Unlock()
			return slices.Clone(receivedEventIDs)
		}

		appendHost := func(id string, evType billing.HostEventType) {
			t.Helper()
			require.NoError(t, rt.DB.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
				return eventlog.Append(ctx, rt.DB.NewWithPgxTx(tx).Gen(ctx), eventlog.Event{
					MerchantID: mid.UUID(), ID: id, Source: "host",
					Type: string(evType), OccurredAt: a.clock.Now().UTC(),
					SubjectType: "customer", SubjectID: "cust_1",
					Data: []byte(`{"customer_id":"cust_1"}`),
				})
			}))
		}

		// 1. Disabled -> Enabled advances cursor_position so disabled-window events are never backfilled.
		ep, err := a.alpha.WebhookEndpoints().Create(ctx, billing.CreateWebhookEndpointParams{
			URL:        srv.URL + "/hooks",
			EventTypes: []string{"*"},
		})
		require.NoError(t, err)

		_, err = a.alpha.WebhookEndpoints().Update(ctx, ep.ID, billing.UpdateWebhookEndpointParams{
			Status: ptr(billing.WebhookEndpointStatusDisabled),
		})
		require.NoError(t, err)

		// Emit events while disabled.
		appendHost("evt_disabled_1", billing.HostEventCustomerCreated)
		appendHost("evt_disabled_2", billing.HostEventCustomerUpdated)

		// Re-enable -> cursor jumps to current stream head.
		_, err = a.alpha.WebhookEndpoints().Update(ctx, ep.ID, billing.UpdateWebhookEndpointParams{
			Status: ptr(billing.WebhookEndpointStatusEnabled),
		})
		require.NoError(t, err)

		// Emit event after re-enable.
		appendHost("evt_after_reenable_1", billing.HostEventCustomerUpdated)

		dispatchWorker := &riverjobs.WebhookDispatchWorker{DB: rt.DB, Clock: a.clock, Log: rt.Log}
		require.NoError(t, dispatchWorker.Work(ctx, &river.Job[jobargs.WebhookDispatchArgs]{
			Args: jobargs.WebhookDispatchArgs{MerchantID: mid.UUID()},
		}))

		var dispatchedEventIDs []string
		rows, err := a.pool.Query(ctx,
			"SELECT event_id FROM "+pgx.Identifier{a.schema, "webhook_deliveries"}.Sanitize()+
				" WHERE merchant_id = $1 AND endpoint_id = $2 ORDER BY created_at",
			mid.UUID(), ep.ID.UUID())
		require.NoError(t, err)
		for rows.Next() {
			var evID string
			require.NoError(t, rows.Scan(&evID))
			dispatchedEventIDs = append(dispatchedEventIDs, evID)
		}
		rows.Close()
		require.NoError(t, rows.Err())
		require.Equal(t, []string{"evt_after_reenable_1"}, dispatchedEventIDs, "events from disabled window must never be backfilled")

		// 2. Pending-only status transition guard (AND status = 'pending'):
		// Deliver evt_after_reenable_1 so it succeeds, then verify a stale failure update affects 0 rows.
		var succeededDelID uuid.UUID
		require.NoError(t, a.pool.QueryRow(ctx,
			"SELECT id FROM "+pgx.Identifier{a.schema, "webhook_deliveries"}.Sanitize()+
				" WHERE merchant_id = $1 AND endpoint_id = $2 AND event_id = 'evt_after_reenable_1'",
			mid.UUID(), ep.ID.UUID()).Scan(&succeededDelID))

		deliverWorker := &riverjobs.WebhookDeliverWorker{
			DB:        rt.DB,
			Endpoints: rt.WebhookEndpoints,
			Client:    riverjobs.NewWebhookHTTPClient(),
			Clock:     a.clock,
			Log:       rt.Log,
		}
		require.NoError(t, deliverWorker.Work(ctx, &river.Job[jobargs.WebhookDeliverArgs]{
			JobRow: &rivertype.JobRow{Attempt: 1, MaxAttempts: jobargs.WebhookDeliverMaxAttempts},
			Args:   jobargs.WebhookDeliverArgs{MerchantID: mid.UUID(), DeliveryID: succeededDelID},
		}))
		require.Equal(t, []string{"evt_after_reenable_1"}, gotIDs())

		// Attempt a stale RecordWebhookDeliveryFailure against the already-succeeded row -> 0 rows affected.
		var staleRows int64
		require.NoError(t, rt.DB.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
			var txErr error
			staleRows, txErr = gen.New(tx).RecordWebhookDeliveryFailure(ctx, gen.RecordWebhookDeliveryFailureParams{
				MerchantID:      mid.UUID(),
				ID:              succeededDelID,
				Status:          "failed",
				LastErrorDetail: ptr("HTTP 500"),
				AttemptedAt:     a.clock.Now().UTC(),
			})
			return txErr
		}))
		require.Equal(t, int64(0), staleRows, "stale failure must not overwrite succeeded delivery")

		// 3. Pre-HTTP errors never strand deliveries in pending:
		// 3a. webhookendpoints.ErrReadOnly -> terminal skip with JobCancelError on attempt 1.
		roDelID := uuid.New()
		_, err = a.pool.Exec(ctx,
			"INSERT INTO "+pgx.Identifier{a.schema, "webhook_deliveries"}.Sanitize()+
				" (merchant_id, id, endpoint_id, event_id, event_type, is_test, status, created_at) VALUES ($1, $2, $3, 'evt_test_ro', 'webhook.test', true, 'pending', $4)",
			mid.UUID(), roDelID, ep.ID.UUID(), a.clock.Now().UTC())
		require.NoError(t, err)
		roWorker := &riverjobs.WebhookDeliverWorker{
			DB:        rt.DB,
			Endpoints: errSecretReader{err: webhookendpoints.ErrReadOnly},
			Client:    riverjobs.NewWebhookHTTPClient(),
			Clock:     a.clock,
			Log:       rt.Log,
		}
		err = roWorker.Work(ctx, &river.Job[jobargs.WebhookDeliverArgs]{
			JobRow: &rivertype.JobRow{Attempt: 1, MaxAttempts: jobargs.WebhookDeliverMaxAttempts},
			Args:   jobargs.WebhookDeliverArgs{MerchantID: mid.UUID(), DeliveryID: roDelID},
		})
		var cancelErr *rivertype.JobCancelError
		require.ErrorAs(t, err, &cancelErr)
		var roStatus, roDetail string
		require.NoError(t, a.pool.QueryRow(ctx,
			"SELECT status, last_error_detail FROM "+pgx.Identifier{a.schema, "webhook_deliveries"}.Sanitize()+
				" WHERE merchant_id = $1 AND id = $2",
			mid.UUID(), roDelID).Scan(&roStatus, &roDetail))
		require.Equal(t, "failed", roStatus)
		require.Equal(t, "signing_secret_unavailable", roDetail)

		// 3b. Transient Vault outage: retries on attempt 1 (stays pending), transitions to failed on final attempt.
		vaultDelID := uuid.New()
		_, err = a.pool.Exec(ctx,
			"INSERT INTO "+pgx.Identifier{a.schema, "webhook_deliveries"}.Sanitize()+
				" (merchant_id, id, endpoint_id, event_id, event_type, is_test, status, created_at) VALUES ($1, $2, $3, 'evt_test_vault_down', 'webhook.test', true, 'pending', $4)",
			mid.UUID(), vaultDelID, ep.ID.UUID(), a.clock.Now().UTC())
		require.NoError(t, err)
		vaultDownWorker := &riverjobs.WebhookDeliverWorker{
			DB:        rt.DB,
			Endpoints: errSecretReader{err: errors.New("vault 503 internal details")},
			Client:    riverjobs.NewWebhookHTTPClient(),
			Clock:     a.clock,
			Log:       rt.Log,
		}
		err = vaultDownWorker.Work(ctx, &river.Job[jobargs.WebhookDeliverArgs]{
			JobRow: &rivertype.JobRow{Attempt: 1, MaxAttempts: jobargs.WebhookDeliverMaxAttempts},
			Args:   jobargs.WebhookDeliverArgs{MerchantID: mid.UUID(), DeliveryID: vaultDelID},
		})
		require.Error(t, err)
		var transientStatus string
		require.NoError(t, a.pool.QueryRow(ctx,
			"SELECT status FROM "+pgx.Identifier{a.schema, "webhook_deliveries"}.Sanitize()+
				" WHERE merchant_id = $1 AND id = $2",
			mid.UUID(), vaultDelID).Scan(&transientStatus))
		require.Equal(t, "pending", transientStatus)

		err = vaultDownWorker.Work(ctx, &river.Job[jobargs.WebhookDeliverArgs]{
			JobRow: &rivertype.JobRow{Attempt: jobargs.WebhookDeliverMaxAttempts, MaxAttempts: jobargs.WebhookDeliverMaxAttempts},
			Args:   jobargs.WebhookDeliverArgs{MerchantID: mid.UUID(), DeliveryID: vaultDelID},
		})
		require.Error(t, err)
		var finalPreStatus, finalPreDetail string
		require.NoError(t, a.pool.QueryRow(ctx,
			"SELECT status, last_error_detail FROM "+pgx.Identifier{a.schema, "webhook_deliveries"}.Sanitize()+
				" WHERE merchant_id = $1 AND id = $2",
			mid.UUID(), vaultDelID).Scan(&finalPreStatus, &finalPreDetail))
		require.Equal(t, "failed", finalPreStatus)
		require.Equal(t, "signing_secret_unavailable", finalPreDetail, "must not leak raw internal error")

		// 4. Merchant ReadOnly posture snoozes WebhookDeliverWorker with eventnotice.Hold
		// and wakes immediately when writes return to live!
		_, err = a.alpha.Merchant().UpdateControls(ctx, ops.UpdateMerchantControlsParams{
			Writes: catalog.Value(ops.ProviderWritesReadOnly),
			Reason: "readonly webhook hold test",
		})
		require.NoError(t, err)

		testDel, err := a.alpha.WebhookEndpoints().Test(ctx, ep.ID)
		require.NoError(t, err)

		// Direct worker call verifies exact JobSnoozeError(eventnotice.Hold) and zero HTTP call.
		snoozeErr := deliverWorker.Work(ctx, &river.Job[jobargs.WebhookDeliverArgs]{
			JobRow: &rivertype.JobRow{Attempt: 1, MaxAttempts: jobargs.WebhookDeliverMaxAttempts},
			Args:   jobargs.WebhookDeliverArgs{MerchantID: mid.UUID(), DeliveryID: testDel.ID.UUID()},
		})
		var snooze *rivertype.JobSnoozeError
		require.ErrorAs(t, snoozeErr, &snooze)
		require.Equal(t, eventnotice.Hold, snooze.Duration)
		require.Equal(t, []string{"evt_after_reenable_1"}, gotIDs(), "readonly merchant must send zero outbound webhooks")

		// Start live fleet: River runs the queued job, snoozes it into 'scheduled', still zero HTTP call.
		startFleet(t, a.world)
		eventually(t, func() bool {
			var state string
			err := a.pool.QueryRow(ctx,
				"SELECT state::text FROM "+pgx.Identifier{a.schema + "_river", "river_job"}.Sanitize()+
					" WHERE kind = $1 AND args->>'delivery_id' = $2",
				jobargs.KindWebhookDeliver, testDel.ID.UUID().String()).Scan(&state)
			return err == nil && state == "scheduled"
		}, 15*time.Second, 25*time.Millisecond, "readonly webhook deliver job snoozes into scheduled")
		require.Equal(t, []string{"evt_after_reenable_1"}, gotIDs())

		// Resume merchant writes -> WakeNotices wakes the snoozed job immediately and delivers it!
		_, err = a.alpha.Merchant().UpdateControls(ctx, ops.UpdateMerchantControlsParams{
			Writes: catalog.Value(ops.ProviderWritesFull),
			Reason: "resume writes",
		})
		require.NoError(t, err)
		eventually(t, func() bool {
			return slices.Contains(gotIDs(), testDel.EventID)
		}, 15*time.Second, 25*time.Millisecond, "snoozed webhook delivery wakes and delivers when merchant writes resume")
	})
}
