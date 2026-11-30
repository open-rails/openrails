//go:build integration

package critical_test

import (
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/internal/db/gen"
	embedded "github.com/open-rails/openrails/internal/engine"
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

// Old River rows have no PSP UUID. Their jobs hand off to the live and test
// PSPs of the account without using either sibling's credentials themselves.
type oldStripeWebhookPass struct {
	MerchantID uuid.UUID `json:"merchant_id"`
	AccountID  string    `json:"account_id"`
}

func (oldStripeWebhookPass) Kind() string { return riverjobs.KindStripeWebhookReconcile }

func TestStripeProviderPSPIdentity(t *testing.T) {
	t.Run("OR-J06-S60/stripe-money-classes-reconcile-and-recover-independently", testStripeProviderPSPIdentity)
}

func testStripeProviderPSPIdentity(t *testing.T) {
	t.Setenv(vaulttest.AddrEnv, os.Getenv("OPENRAILS_CRITICAL_VAULT_ADDR"))
	t.Setenv(vaulttest.TokenEnv, os.Getenv("OPENRAILS_CRITICAL_VAULT_TOKEN"))
	vault := vaulttest.New(t)
	w := newWorld(t, fullWrites, func(w *world) {
		w.deps.Clock, w.deps.FXTransport = nil, nil
		w.cfg.Vault, w.deps.Vault = vault.Config(), vault.Client()
		w.cfg.PublicURL = stripeWebhookBase
		for i := range w.cfg.Merchants {
			w.cfg.Merchants[i].DisplayName = ""
		}
	})
	rt := embedded.Graph(w.engine).Runtime
	wire := stripeMoneyClassWire{live: stripemock.NewUnstarted(stripemock.Options{}), test: stripemock.NewUnstarted(stripemock.Options{})}
	rt.StripeClients = stripeapi.NewWiredFactory(wire, rt.Posture())
	fleet := engineFleet(t, w, w.engine)

	mid := w.alpha.MerchantID()
	ctx := merchant.WithID(t.Context(), mid)
	for _, env := range []string{"live", "test"} {
		_, err := rt.MerchantConfig.Source().PutPSP(ctx, mid, "stripe-"+env, merchantdocs.PSP{
			Rail: "stripe", AccountID: sharedStripeAccount, Environment: env,
			Secrets: map[string]string{"secret_key": "sk_" + env + "_" + sharedStripeAccount},
		}, 0)
		require.NoError(t, err)
	}
	_, err := rt.MerchantConfig.Reload(ctx, mid)
	require.NoError(t, err)
	ids := pspIDs(t, w.alpha)
	live, test := ids["stripe-live"], ids["stripe-test"]
	require.NotEqual(t, uuid.Nil, live)
	require.NotEqual(t, uuid.Nil, test)

	completed := func() map[uuid.UUID]int {
		rows, err := fleet.JobList(ctx, river.NewJobListParams().Kinds(riverjobs.KindStripeWebhookReconcile).States(rivertype.JobStateCompleted))
		if err != nil {
			return nil
		}
		count := map[uuid.UUID]int{}
		for _, row := range rows.Jobs {
			var args riverjobs.StripeWebhookReconcileArgs
			if json.Unmarshal(row.EncodedArgs, &args) == nil && args.AccountID == sharedStripeAccount {
				count[args.PSPID]++
			}
		}
		return count
	}
	require.Eventually(t, func() bool {
		count := completed()
		pending, err := fleet.JobList(ctx, river.NewJobListParams().Kinds(riverjobs.KindStripeWebhookReconcile).States(
			rivertype.JobStateAvailable, rivertype.JobStateRunning, rivertype.JobStateRetryable, rivertype.JobStateScheduled))
		return err == nil && len(pending.Jobs) == 0 && count[live] > 0 && count[test] > 0
	}, 20*time.Second, 25*time.Millisecond)
	digests, err := rt.DB.Gen(ctx).ListPSPWebhookDigests(ctx, gen.ListPSPWebhookDigestsParams{MerchantID: mid.UUID(), Rail: "stripe"})
	require.NoError(t, err)
	require.Len(t, digests, 2)
	for _, psp := range digests {
		require.NotNil(t, psp.WebhookDigest)
	}
	for id, provider := range map[uuid.UUID]*stripemock.Mock{live: wire.live, test: wire.test} {
		endpoints := provider.WebhookEndpoints(sharedStripeAccount)
		require.Len(t, endpoints, 1)
		scope, found, err := rt.Merchants.PSPScopeByID(ctx, mid, id)
		require.NoError(t, err)
		require.True(t, found)
		require.Equal(t, endpoints[0]["id"], scope.WebhookEndpointID)
		require.NotEmpty(t, scope.Secret("webhook_signing_secret"))
	}

	prior := completed()
	legacy, err := fleet.Insert(ctx, oldStripeWebhookPass{MerchantID: mid.UUID(), AccountID: sharedStripeAccount},
		&river.InsertOpts{Queue: openrails.QueueBilling})
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		job, err := fleet.JobGet(ctx, legacy.Job.ID)
		count := completed()
		return err == nil && job.State == rivertype.JobStateCompleted && count[live] > prior[live] && count[test] > prior[test]
	}, 20*time.Second, 25*time.Millisecond)
	require.Len(t, wire.live.WebhookEndpoints(sharedStripeAccount), 1)
	require.Len(t, wire.test.WebhookEndpoints(sharedStripeAccount), 1)

	refresh := riverjobs.ProviderRefreshWorker{
		DB: rt.DB, Config: rt.Config, Merchants: rt.Merchants, Contacts: rt.Contacts, StripeClients: rt.StripeClients, Log: slog.Default(),
	}
	require.NoError(t, refresh.Work(ctx, &river.Job[riverjobs.ProviderRefreshRequestArgs]{
		JobRow: &rivertype.JobRow{}, Args: riverjobs.ProviderRefreshRequestArgs{MerchantID: mid.UUID()},
	}))
	for _, id := range []uuid.UUID{live, test} {
		at, err := rt.DB.Gen(ctx).GetPSPAppliedRefreshWatermark(ctx, gen.GetPSPAppliedRefreshWatermarkParams{MerchantID: mid.UUID(), PspID: id})
		require.NoError(t, err)
		require.False(t, at.IsZero())
	}
}
