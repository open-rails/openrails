//go:build integration

package critical_test

import (
	"bytes"
	"context"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/integrations/stripeapi"
	striperail "github.com/open-rails/openrails/internal/rails/stripe"
	"github.com/open-rails/openrails/internal/stripemock"
	"github.com/riverqueue/river/rivertype"
	"github.com/stretchr/testify/require"
)

// inOwnDatabase moves the world into a PostgreSQL database of its own on the
// fixture's server, dropped with it.
func inOwnDatabase(t *testing.T) func(*world) {
	return func(w *world) {
		admin, name := w.pool, w.schema
		_, err := admin.Exec(t.Context(), "CREATE DATABASE "+pgx.Identifier{name}.Sanitize())
		require.NoError(t, err)
		t.Cleanup(func() {
			_, err := admin.Exec(context.Background(), "DROP DATABASE IF EXISTS "+pgx.Identifier{name}.Sanitize()+" WITH (FORCE)")
			require.NoError(t, err)
		})
		config := admin.Config().Copy()
		config.ConnConfig.Database = name
		pool, err := pgxpool.NewWithConfig(t.Context(), config)
		require.NoError(t, err)
		w.pool, w.deps.Postgres = pool, pool
	}
}

// databaseOf is the database digest an endpoint carries.
func databaseOf(endpoint stripemock.Object) string {
	return endpoint["metadata"].(map[string]string)["openrails_database"]
}

func TestStripeWebhookDatabase(t *testing.T) {
	t.Run("OR-J06-S176/a-second-database-on-one-stripe-account-raises-an-incident-and-leaves-the-first-endpoint-alone", func(t *testing.T) {
		a, p := newPSPWorld(t, func(w *world) { w.cfg.PublicURL = stripeWebhookBase })
		fleet := engineFleet(t, a.world, a.engine)
		_, err := invoke[*billing.PSP](t.Context(), a.alphaRemote, "CreatePSP", pspInput())
		require.NoError(t, err)
		eventually(t, func() bool {
			return len(p.provider.core.WebhookEndpoints("acct_e2e")) == 1 && len(stripeWebhookPasses(t, fleet, rivertype.JobStateCompleted)) > 0 &&
				len(stripeWebhookPasses(t, fleet, rivertype.JobStateAvailable, rivertype.JobStateRunning, rivertype.JobStateRetryable, rivertype.JobStateScheduled)) == 0
		}, 20*time.Second, 20*time.Millisecond)
		first := p.provider.core.WebhookEndpoints("acct_e2e")[0]
		require.NotEmpty(t, databaseOf(first), "the endpoint carries the database that manages it")
		writes := len(p.provider.core.Mutations(""))

		// Another deployment, on a database of its own, declares the same
		// Stripe account.
		b := newWorld(t, fullWrites, inOwnDatabase(t), func(w *world) {
			w.cfg.PublicURL = "https://billing-other-deployment.example.test"
			w.deps.StripeTransport = a.deps.StripeTransport
			alpha := cfgMerchant(w.cfg, "alpha")
			alpha.PSPs = billing.PSPs{"stripe": openrails.StripePSP{AccountID: "acct_e2e", Environment: billing.EnvironmentTest, SecretKey: "sk_test_critical",
				WebhookSigningSecret: "whsec_other_deployment", PublishableKey: "pk_test_critical"}.PSPConfig()}
			setCfgMerchant(&w.cfg, "alpha", alpha)
		})
		other := engineFleet(t, b, b.engine)
		runRegistered(t, other, "openrails.stripe_webhook_reconcile", 1)
		var open []billing.Incident
		eventually(t, func() bool {
			open = incidentsOf(t, b.alpha, incidents.ConfigForeignDatabase, "", "")
			return len(open) == 1 &&
				len(stripeWebhookPasses(t, other, rivertype.JobStateAvailable, rivertype.JobStateRunning, rivertype.JobStateRetryable, rivertype.JobStateScheduled)) == 0
		}, 20*time.Second, 20*time.Millisecond, "the second deployment's pass finds the first's endpoint")
		require.Equal(t, "critical", open[0].Severity)
		require.NotNil(t, open[0].PSPID)
		require.NotNil(t, open[0].Action)
		require.Contains(t, *open[0].Action, first["id"].(string))
		endpoints := p.provider.core.WebhookEndpoints("acct_e2e")
		require.Len(t, endpoints, 1, "the second deployment registers none of its own")
		require.Equal(t, first, endpoints[0], "the first deployment's endpoint is untouched")
		require.Len(t, p.provider.core.Mutations(""), writes, "nothing is written to Stripe")

		// The first deployment's own pass sees only its endpoint.
		runRegistered(t, fleet, "openrails.stripe_webhook_reconcile", 1)
		eventually(t, func() bool {
			return len(stripeWebhookPasses(t, fleet, rivertype.JobStateAvailable, rivertype.JobStateRunning, rivertype.JobStateRetryable, rivertype.JobStateScheduled)) == 0
		}, 20*time.Second, 20*time.Millisecond)
		require.Empty(t, incidentsOf(t, a.alpha, incidents.ConfigForeignDatabase, "", ""))
		require.Equal(t, first, p.provider.core.WebhookEndpoints("acct_e2e")[0])
	})

	t.Run("OR-J06-S177/a-restored-copy-notices-its-sources-endpoint-and-takes-it-once-the-mark-is-cleared", func(t *testing.T) {
		source, p := newPaymentWorld(t, func(w *world) { w.cfg.PublicURL = stripeWebhookBase })
		url := stripeWebhookBase + "/v1/webhooks/stripe/acct_e2e"
		id := p.core.SeedWebhookEndpoint("acct_e2e", url, stripeapi.APIVersion, striperail.HandledStripeEventTypes)
		fleet := hostFleet(t, source.world)
		fleet.PeriodicJobs().Clear()
		require.NoError(t, source.engine.Start(t.Context()))
		require.NoError(t, fleet.Start(t.Context()))
		runRegistered(t, fleet, "openrails.stripe_webhook_reconcile", 1)
		eventually(t, func() bool {
			endpoints := p.core.WebhookEndpoints("acct_e2e")
			return len(endpoints) == 1 && databaseOf(endpoints[0]) != ""
		}, 20*time.Second, 20*time.Millisecond, "adopting the dashboard's endpoint marks it with the source's database")
		adopted := p.core.WebhookEndpoints("acct_e2e")[0]
		require.Equal(t, id, adopted["id"])
		require.Equal(t, "true", adopted["metadata"].(map[string]string)["openrails_managed"])

		// The book is restored into another database, at the same public URL;
		// the source stops and the operator arms the copy.
		archive := archiveBytes(t, source.alpha)
		target, client := archiveTarget(t, source.world, func(w *world) { w.cfg.PublicURL = stripeWebhookBase })
		_, err := importArchive(t.Context(), client, bytes.NewReader(archive))
		require.NoError(t, err)
		require.NoError(t, fleet.Stop(t.Context()))
		require.NoError(t, source.engine.Close(context.Background()))
		require.NoError(t, target.engine.Close(t.Context()))
		cfg := target.cfg
		cfg.Merchants = slices.Clone(target.cfg.Merchants)
		setCfgMerchant(&cfg, "restored-source", billing.MerchantDeclaration{Issuer: alphaSite, MerchantDocument: billing.MerchantDocument{DisplayName: "Restored",
			PSPs: billing.PSPs{"stripe": openrails.StripePSP{AccountID: "acct_e2e", Environment: billing.EnvironmentTest, SecretKey: "sk_test_critical",
				WebhookSigningSecret: "whsec_critical_fixture", PublishableKey: "pk_test_critical"}.PSPConfig()}}})
		target.engine, err = openrails.New(t.Context(), cfg, target.deps)
		require.NoError(t, err)
		client, err = target.engine.Merchant(source.alpha.MerchantID())
		require.NoError(t, err)
		setWritePosture(t, target, "full", client.MerchantID())
		writes := len(p.core.Mutations(""))
		restored := engineFleet(t, target, target.engine)
		runRegistered(t, restored, "openrails.stripe_webhook_reconcile", 1)
		var open []billing.Incident
		eventually(t, func() bool {
			open = incidentsOf(t, client, incidents.ConfigForeignDatabase, "", "")
			return len(open) == 1
		}, 20*time.Second, 20*time.Millisecond, "the copy finds its source's mark on the endpoint")
		require.Equal(t, "critical", open[0].Severity)
		require.Equal(t, []stripemock.Object{adopted}, p.core.WebhookEndpoints("acct_e2e"), "the endpoint, at the copy's own URL, is left alone")
		require.Len(t, p.core.Mutations(""), writes, "nothing is written to Stripe")

		// The source is gone for good: the operator clears its mark, and the
		// copy's next pass takes the endpoint as its own.
		p.core.SetWebhookEndpointMetadata("acct_e2e", id, "openrails_database", "")
		runRegistered(t, restored, "openrails.stripe_webhook_reconcile", 1)
		eventually(t, func() bool {
			endpoints := p.core.WebhookEndpoints("acct_e2e")
			return len(endpoints) == 1 && databaseOf(endpoints[0]) != "" && len(incidentsOf(t, client, incidents.ConfigForeignDatabase, "", "")) == 0
		}, 20*time.Second, 20*time.Millisecond, "the copy marks the endpoint and the incident resolves")
		taken := p.core.WebhookEndpoints("acct_e2e")[0]
		require.Equal(t, id, taken["id"])
		require.Equal(t, url, taken["url"])
		require.NotEqual(t, databaseOf(adopted), databaseOf(taken), "a copy's database is another")
		resolved := incidentsOf(t, client, incidents.ConfigForeignDatabase, "", billing.IncidentResolved)
		require.Len(t, resolved, 1)
	})
}
