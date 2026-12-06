//go:build integration

package critical_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	embedded "github.com/open-rails/openrails/internal/engine"
	"github.com/open-rails/openrails/internal/merchantarchive"
	"github.com/open-rails/openrails/internal/modules/webhookendpoints"
	"github.com/open-rails/openrails/internal/vaulttest"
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
	a := newAuthorityWorld(t, func(w *world) {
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

func TestWebhookEndpoints(t *testing.T) {
	t.Run("crud-secret-lifecycle-rotation-pagination-audit-and-archive-safety", func(t *testing.T) {
		a, _ := newWebhookEndpointWorld(t)
		ctx := t.Context()
		rt := embedded.Graph(a.engine).Runtime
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
		rt := embedded.Graph(a.engine).Runtime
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
}
