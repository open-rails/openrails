//go:build integration

package critical_test

import (
	"errors"
	"log/slog"
	"net/http"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
	internalengine "github.com/open-rails/openrails/internal/engine"
	"github.com/open-rails/openrails/internal/integrations/stripeapi"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/merchantdocs"
	riverjobs "github.com/open-rails/openrails/internal/river"
	"github.com/open-rails/openrails/internal/stripemock"
	"github.com/open-rails/openrails/internal/vaulttest"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/stretchr/testify/require"
)

const sharedStripeAccount = "acct_same_classes"

type stripeMoneyClassWire struct{ live, test *stripemock.Mock }

func (w stripeMoneyClassWire) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.Hostname() != "api.stripe.com" {
		return nil, errors.New("unexpected Stripe host in fixture")
	}
	switch r.Header.Get("Authorization") {
	case "Bearer sk_live_" + sharedStripeAccount:
		return w.live.RoundTrip(r)
	case "Bearer sk_test_" + sharedStripeAccount:
		return w.test.RoundTrip(r)
	default:
		return nil, errors.New("unexpected Stripe credential in fixture")
	}
}

func TestStripeProviderPSPIdentity(t *testing.T) {
	t.Run("OR-J06-S10/live-and-test-psps-on-one-stripe-account-settle-and-refresh-independently", testStripeProviderPSPIdentity)
}

func testStripeProviderPSPIdentity(t *testing.T) {
	t.Setenv(vaulttest.AddrEnv, os.Getenv("OPENRAILS_CRITICAL_VAULT_ADDR"))
	t.Setenv(vaulttest.TokenEnv, os.Getenv("OPENRAILS_CRITICAL_VAULT_TOKEN"))
	vault := vaulttest.New(t)
	w := newWorld(t, fullWrites, func(w *world) {
		w.deps.Clock, w.deps.FXTransport = nil, nil
		w.cfg.Vault, w.deps.Vault = vault.Config(), vault.Client()
		w.cfg.PublicURL = stripeWebhookBase
		w.cfg.Merchants = append(w.cfg.Merchants, billing.MerchantDeclaration{
			MerchantDocument: billing.MerchantDocument{Slug: "alpha", Environment: billing.MerchantEnvironmentTest},
		})
		for i := range w.cfg.Merchants {
			w.cfg.Merchants[i].DisplayName = ""
		}
	})
	rt := internalengine.Graph(w.engine).Runtime
	wire := stripeMoneyClassWire{live: stripemock.NewUnstarted(stripemock.Options{Clock: w.clock.Now}), test: stripemock.NewUnstarted(stripemock.Options{Clock: w.clock.Now})}
	rt.StripeClients = stripeapi.NewWiredFactory(wire, rt.Posture())
	fleet := engineFleet(t, w, w.engine)

	testAlpha, err := declaredMerchant(w.engine, "alpha:test")
	require.NoError(t, err)
	books := []struct {
		env      string
		client   *openrails.Client
		provider *stripemock.Mock
		pspID    uuid.UUID
	}{
		{env: "live", client: w.alpha, provider: wire.live},
		{env: "test", client: testAlpha, provider: wire.test},
	}
	for i := range books {
		b := &books[i]
		mid := b.client.MerchantID()
		ctx := merchant.WithID(t.Context(), mid)
		_, err := rt.MerchantConfig.Source().PutPSP(ctx, mid, "stripe-"+b.env, merchantdocs.PSP{
			Rail: "stripe", AccountID: sharedStripeAccount, Environment: b.env,
			Secrets: map[string]string{"secret_key": "sk_" + b.env + "_" + sharedStripeAccount},
		}, 0)
		require.NoError(t, err)
		_, err = rt.MerchantConfig.Reload(ctx, mid)
		require.NoError(t, err)
		b.pspID = pspIDs(t, b.client)["stripe-"+b.env]
		require.NotEqual(t, uuid.Nil, b.pspID)
	}

	// Each environment's book registers its own endpoint with its own key on the same Stripe account.
	eventually(t, func() bool {
		pending, err := fleet.JobList(t.Context(), river.NewJobListParams().Kinds(riverjobs.KindStripeWebhookReconcile).States(
			rivertype.JobStateAvailable, rivertype.JobStateRunning, rivertype.JobStateRetryable, rivertype.JobStateScheduled))
		return err == nil && len(pending.Jobs) == 0 &&
			len(wire.live.WebhookEndpoints(sharedStripeAccount)) == 1 && len(wire.test.WebhookEndpoints(sharedStripeAccount)) == 1
	}, 20*time.Second, 25*time.Millisecond)
	for _, b := range books {
		mid := b.client.MerchantID()
		ctx := merchant.WithID(t.Context(), mid)
		digests, err := rt.DB.Gen(ctx).ListPSPWebhookDigests(ctx, gen.ListPSPWebhookDigestsParams{MerchantID: mid.UUID(), Rail: "stripe"})
		require.NoError(t, err)
		require.Len(t, digests, 1)
		require.NotNil(t, digests[0].WebhookDigest)

		endpoints := b.provider.WebhookEndpoints(sharedStripeAccount)
		require.Len(t, endpoints, 1)
		scope, found, err := rt.Merchants.PSPScopeByID(ctx, mid, b.pspID)
		require.NoError(t, err)
		require.True(t, found)
		require.Equal(t, endpoints[0]["id"], scope.WebhookEndpointID)
		require.NotEmpty(t, scope.Secret("webhook_signing_secret"))
	}

	// Each is refreshed from its own credentials and advances its own watermark.
	refresh := riverjobs.ProviderRefreshWorker{
		Rails: rt.Rails, DB: rt.DB, Config: rt.Config, Merchants: rt.Merchants, Contacts: rt.Contacts, Log: slog.Default(),
	}
	for _, b := range books {
		mid := b.client.MerchantID()
		ctx := merchant.WithID(t.Context(), mid)
		require.NoError(t, refresh.Work(ctx, &river.Job[riverjobs.ProviderRefreshRequestArgs]{
			JobRow: &rivertype.JobRow{}, Args: riverjobs.ProviderRefreshRequestArgs{MerchantID: mid.UUID()},
		}))
		at, err := rt.DB.Gen(ctx).GetPSPAppliedRefreshWatermark(ctx, gen.GetPSPAppliedRefreshWatermarkParams{MerchantID: mid.UUID(), PspID: b.pspID})
		require.NoError(t, err)
		require.False(t, at.IsZero())
	}
}
