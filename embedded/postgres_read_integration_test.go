//go:build integration

package embedded_test

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jonboulle/clockwork"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/embedded"
	"github.com/open-rails/openrails/internal/engine"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/metrics"
)

type queryCounter struct {
	mu      sync.Mutex
	queries []string
}

func (c *queryCounter) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	c.mu.Lock()
	c.queries = append(c.queries, data.SQL)
	c.mu.Unlock()
	return ctx
}

func (c *queryCounter) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func (c *queryCounter) TraceBatchStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceBatchStartData) context.Context {
	return ctx
}

func (c *queryCounter) TraceBatchQuery(_ context.Context, _ *pgx.Conn, data pgx.TraceBatchQueryData) {
	c.mu.Lock()
	c.queries = append(c.queries, data.SQL)
	c.mu.Unlock()
}

func (c *queryCounter) TraceBatchEnd(context.Context, *pgx.Conn, pgx.TraceBatchEndData) {}

func (c *queryCounter) reset() {
	c.mu.Lock()
	c.queries = nil
	c.mu.Unlock()
}

func (c *queryCounter) snapshot() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]string, len(c.queries))
	copy(out, c.queries)
	return out
}

func (c *queryCounter) contains(substr string) bool {
	for _, q := range c.snapshot() {
		if strings.Contains(q, substr) {
			return true
		}
	}
	return false
}

type noopFXTransport struct{}

func (noopFXTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(`{"rates":{"USD":1}}`)),
	}, nil
}

func testDSN(t *testing.T) string {
	t.Helper()
	for _, key := range []string{"OPENRAILS_TEST_DSN", "OPENRAILS_CRITICAL_DSN"} {
		if dsn := strings.TrimSpace(os.Getenv(key)); dsn != "" {
			return dsn
		}
	}
	t.Skip("OPENRAILS_TEST_DSN / OPENRAILS_CRITICAL_DSN is not set")
	return ""
}

func openPoolWithTracer(t *testing.T, dsn string, readOnly bool) (*pgxpool.Pool, *queryCounter) {
	t.Helper()
	cfg, err := pgxpool.ParseConfig(dsn)
	require.NoError(t, err)
	if cfg.ConnConfig.RuntimeParams == nil {
		cfg.ConnConfig.RuntimeParams = map[string]string{}
	}
	cfg.ConnConfig.RuntimeParams["TimeZone"] = "UTC"
	if readOnly {
		cfg.ConnConfig.RuntimeParams["default_transaction_read_only"] = "on"
	}
	tracer := &queryCounter{}
	cfg.ConnConfig.Tracer = tracer
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	return pool, tracer
}

func TestEmbeddedPostgresReadReplicaRouting(t *testing.T) {
	dsn := testDSN(t)
	ctx := t.Context()

	primaryPool, primaryTracer := openPoolWithTracer(t, dsn, false)
	readPool, readTracer := openPoolWithTracer(t, dsn, true)

	schema := "emb_ro_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
	t.Cleanup(func() {
		_, _ = primaryPool.Exec(context.Background(), fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", pgx.Identifier{schema}.Sanitize()))
		_, _ = primaryPool.Exec(context.Background(), fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", pgx.Identifier{schema + "_river"}.Sanitize()))
	})

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	clock := clockwork.NewFakeClockAt(time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC))
	slug := "ro-shop-" + uuid.NewString()[:8]

	cfg := embedded.Config{
		Database: billing.DatabaseConfig{Schema: schema},
		Merchants: []billing.MerchantDeclaration{{
			MerchantDocument: billing.MerchantDocument{
				Slug:        slug,
				DisplayName: "Read Replica Test Shop",
			},
			Issuer: "https://issuer.example.test",
		}},
	}

	eng, err := embedded.New(ctx, cfg, embedded.Deps{
		Postgres:     primaryPool,
		PostgresRead: readPool,
		Logger:       logger,
		Clock:        clock,
		FXTransport:  noopFXTransport{},
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = eng.Close(context.Background()) })

	mid, err := eng.DeclaredMerchant(slug)
	require.NoError(t, err)
	shop, err := eng.Merchant(mid)
	require.NoError(t, err)

	// Apply a minimal catalog (write path: must run on primary without failing on read-only replica).
	doc, err := catalog.ParseApplicationYAML([]byte(`
schema_version: 1
products:
  pro:
    display_name: Pro
    entitlements:
      - feature.pro
    prices:
      once:
        kind: fixed
        fixed:
          amount: 9.99 USD
`))
	require.NoError(t, err)
	_, err = shop.Catalog().Apply(ctx, doc)
	require.NoError(t, err)

	// Grant entitlement to a customer (write path: must hit primary).
	customerID := billing.CustomerID(uuid.New())
	var proID billing.ProductID
	for p, err := range shop.Catalog().ListProducts(ctx, billing.ProductListParams{}) {
		require.NoError(t, err)
		if p.Key == "pro" {
			proID = p.ID
		}
	}
	require.False(t, proID.IsZero())

	hours := 24
	_, err = shop.Entitlements().CreateGrant(ctx, billing.CreateEntitlementGrantParams{
		CustomerID: customerID,
		ProductID:  proID,
		Hours:      &hours,
		Reason:     billing.GrantReasonComp,
	}, openrails.WithIdempotencyKey("grant-ro-1"))
	require.NoError(t, err)

	t.Run("job progress probe reads River tables on primary", func(t *testing.T) {
		primaryTracer.reset()
		readTracer.reset()

		var found bool
		for _, p := range eng.Probes() {
			if p.Name == "openrails_job_progress" {
				found = true
				// Start() was not called so no leader exists, which returns an error after querying river_job/river_leader.
				_ = p.Check(ctx)
			}
		}
		require.True(t, found)
		// river_leader is UNLOGGED, which PostgreSQL standbys reject during recovery (SQLSTATE 0A000).
		require.True(t, primaryTracer.contains("river_leader"), "openrails_job_progress must query river_leader on primary")
		require.True(t, primaryTracer.contains("river_job"), "openrails_job_progress must query river_job on primary")
		require.False(t, readTracer.contains("river_leader"), "openrails_job_progress must not query river_leader on PostgresRead")
		require.False(t, readTracer.contains("river_job"), "openrails_job_progress must not query river_job on PostgresRead")
	})

	t.Run("read-only entitlement checks and grant lists route to PostgresRead", func(t *testing.T) {
		primaryTracer.reset()
		readTracer.reset()

		res, err := shop.Entitlements().Check(ctx, billing.CheckEntitlementsParams{
			CustomerID:   customerID,
			Entitlements: []string{"feature.pro"},
		})
		require.NoError(t, err)
		require.True(t, res.Entitlements["feature.pro"])
		require.NotEmpty(t, readTracer.snapshot(), "entitlement check must query PostgresRead")
		require.False(t, primaryTracer.contains("product_access"), "entitlement check must not read product_access on primary")

		primaryTracer.reset()
		readTracer.reset()
		var grantCount int
		for _, err := range shop.Entitlements().ListGrants(ctx, billing.EntitlementGrantListParams{
			CustomerIDs: []billing.CustomerID{customerID},
		}) {
			require.NoError(t, err)
			grantCount++
		}
		require.Equal(t, 1, grantCount)
		require.True(t, readTracer.contains("product_access"), "ListGrants must query PostgresRead")
		require.False(t, primaryTracer.contains("product_access"), "ListGrants must not query primary")
	})

	t.Run("read-only listings route to PostgresRead", func(t *testing.T) {
		primaryTracer.reset()
		readTracer.reset()

		for _, err := range shop.Payments().List(ctx, billing.PaymentListParams{}) {
			require.NoError(t, err)
		}
		require.True(t, readTracer.contains("payments"), "Payments.List must query PostgresRead")
		require.False(t, primaryTracer.contains("payments"), "Payments.List must not query primary")

		primaryTracer.reset()
		readTracer.reset()
		for _, err := range shop.Invoices().List(ctx, billing.InvoiceListParams{}) {
			require.NoError(t, err)
		}
		require.True(t, readTracer.contains("invoices"), "Invoices.List must query PostgresRead")
		require.False(t, primaryTracer.contains("invoices"), "Invoices.List must not query primary")

		primaryTracer.reset()
		readTracer.reset()
		for _, err := range shop.Subscriptions().List(ctx, billing.SubscriptionListParams{}) {
			require.NoError(t, err)
		}
		require.True(t, readTracer.contains("subscriptions"), "Subscriptions.List must query PostgresRead")
		require.False(t, primaryTracer.contains("subscriptions"), "Subscriptions.List must not query primary")

		primaryTracer.reset()
		readTracer.reset()
		var listedCustomers int
		for _, err := range shop.Customers().List(ctx, billing.CustomerListParams{}) {
			require.NoError(t, err)
			listedCustomers++
		}
		require.Equal(t, 1, listedCustomers)
		require.True(t, readTracer.contains("customers"), "Customers.List must query PostgresRead")
		require.False(t, primaryTracer.contains("customers"), "Customers.List must not query primary")
	})

	t.Run("metrics and dashboard reads route to PostgresRead", func(t *testing.T) {
		rt := engine.Graph(eng).Runtime
		mctx := merchant.WithID(ctx, mid)
		scopedCtx, release, err := rt.DB.WithMerchantConn(mctx)
		require.NoError(t, err)
		defer release()

		primaryTracer.reset()
		readTracer.reset()

		mq, verr := metrics.DecodeQuery(strings.NewReader(`{"measures":["subscribers","mrr"],"range":{"last":"30d"}}`))
		require.Nil(t, verr)
		plan, verr := metrics.ValidateIn(mq, clock.Now(), time.UTC)
		require.Nil(t, verr)
		_, err = rt.MetricsService.Execute(scopedCtx, plan)
		require.NoError(t, err)
		require.NotEmpty(t, readTracer.snapshot(), "MetricsService.Execute must query PostgresRead")

		primaryTracer.reset()
		readTracer.reset()
		_, err = rt.DashboardService.Get(scopedCtx)
		require.NoError(t, err)
		require.True(t, readTracer.contains("dashboard_configs"), "DashboardService.Get must query PostgresRead")
		require.False(t, primaryTracer.contains("dashboard_configs"), "DashboardService.Get must not query primary")
	})

	t.Run("PostgresRead nil falls back cleanly to Postgres", func(t *testing.T) {
		fallbackEng, err := embedded.New(ctx, cfg, embedded.Deps{
			Postgres:    primaryPool,
			Logger:      logger,
			Clock:       clock,
			FXTransport: noopFXTransport{},
		})
		require.NoError(t, err)
		defer func() { _ = fallbackEng.Close(context.Background()) }()

		fallbackShop, err := fallbackEng.Merchant(mid)
		require.NoError(t, err)

		primaryTracer.reset()
		readTracer.reset()

		res, err := fallbackShop.Entitlements().Check(ctx, billing.CheckEntitlementsParams{
			CustomerID:   customerID,
			Entitlements: []string{"feature.pro"},
		})
		require.NoError(t, err)
		require.True(t, res.Entitlements["feature.pro"])
		require.NotEmpty(t, primaryTracer.snapshot(), "nil PostgresRead must fall back to primary")
		require.Empty(t, readTracer.snapshot(), "nil PostgresRead must not touch readPool")
	})
}
