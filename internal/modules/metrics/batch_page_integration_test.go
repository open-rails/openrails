//go:build integration

package metrics

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/eventstore"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/migrate"
)

func TestBatchPagePreflightParallel(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("OPENRAILS_CRITICAL_DSN"))
	if dsn == "" {
		t.Skip("OPENRAILS_CRITICAL_DSN is not set")
	}
	ctx := t.Context()
	rawPool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(rawPool.Close)

	schema := "metrics_page_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:20]
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	require.NoError(t, migrate.Apply(ctx, rawPool, migrate.Options{Schema: schema, Logger: logger}))
	t.Cleanup(func() {
		_, _ = rawPool.Exec(context.Background(), fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", pgx.Identifier{schema}.Sanitize()))
	})

	database, err := db.NewWithPGXPool(logger, rawPool, schema)
	require.NoError(t, err)

	mid := billing.MerchantID(uuid.New())
	custID := uuid.New()
	pspID := uuid.New()
	prodActive := uuid.New()
	prodArchived := uuid.New()
	priceActive := uuid.New()
	priceArchived := uuid.New()
	now := time.Date(2026, 12, 6, 15, 0, 0, 0, time.UTC)

	_, err = database.DataPool().Exec(ctx, `INSERT INTO billing.merchants (id, slug, status) VALUES ($1, $2, 'active')`, mid.UUID(), "mpage-"+uuid.NewString()[:8])
	require.NoError(t, err)

	mctx := merchant.WithID(ctx, mid)
	err = database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO `+schema+`.psps (merchant_id, id, key, rail, environment, account_id) VALUES ($1, $2, 'stripe-main', 'stripe', 'test', 'acct_page')`, mid.UUID(), pspID)
		require.NoError(t, err)
		_, err = tx.Exec(ctx, `INSERT INTO `+schema+`.customers (merchant_id, id) VALUES ($1, $2)`, mid.UUID(), custID)
		require.NoError(t, err)
		_, err = tx.Exec(ctx,
			`INSERT INTO `+schema+`.products (merchant_id, id, key, display_name, tier_rank, archived)
			 VALUES ($1, $2, 'pro', 'Pro', 0, false),
			        ($1, $3, 'legacy', 'Legacy', 0, true)`,
			mid.UUID(), prodActive, prodArchived)
		require.NoError(t, err)
		_, err = tx.Exec(ctx,
			`INSERT INTO `+schema+`.prices (merchant_id, id, product_id, key, public_id, kind, amount, currency, billing_interval_hours, archived, revision, edits)
			 VALUES ($1, $2, $3, 'pro-usd', 'price_pro_usd', 'fixed', 2500, 'USD', 720, false, 1, 0),
			        ($1, $4, $5, 'legacy-usd', 'price_legacy_usd', 'fixed', 1000, 'USD', 720, false, 1, 0)`,
			mid.UUID(), priceActive, prodActive, priceArchived, prodArchived)
		require.NoError(t, err)
		// Seed invoices + payments in USD ($50) and EUR (€10) inside the 30d window.
		invUSD, invEUR := uuid.New(), uuid.New()
		_, err = tx.Exec(ctx,
			`INSERT INTO `+schema+`.invoices (merchant_id, id, customer_id, psp_id, origin, status, currency, subtotal, total, number, payment_status, collection_method, collection_owner, finalized_at, completed_at)
			 VALUES ($1, $2, $3, $4, 'merchant', 'paid', 'USD', 5000, 5000, 1001, 'succeeded', 'charge_automatically', 'provider', $5, $5),
			        ($1, $6, $3, $4, 'merchant', 'paid', 'EUR', 1000, 1000, 1002, 'succeeded', 'charge_automatically', 'provider', $5, $5)`,
			mid.UUID(), invUSD, custID, pspID, now.Add(-24*time.Hour), invEUR)
		require.NoError(t, err)
		_, err = tx.Exec(ctx,
			`INSERT INTO `+schema+`.payments (merchant_id, id, customer_id, psp_id, invoice_id, channel, rail, transaction_id, amount, currency, occurred_at)
			 VALUES ($1, $2, $3, $4, $5, 'rail', 'stripe', 'ch_usd_1', 5000, 'USD', $6),
			        ($1, $7, $3, $4, $8, 'rail', 'stripe', 'ch_eur_1', 1000, 'EUR', $6)`,
			mid.UUID(), uuid.New(), custID, pspID, invUSD, now.Add(-24*time.Hour), uuid.New(), invEUR)
		require.NoError(t, err)
		return nil
	})
	require.NoError(t, err)

	svc := NewService(database)
	allow := func(p *Plan) error {
		if p.ReadsUsage() {
			return eventstore.ErrUnavailable
		}
		return nil
	}
	pageReq := &billing.MetricsPage{Range: billing.MetricsRange{Last: "30d"}}
	queries := []billing.MetricsBatchQuery{
		{ID: "cash", Query: billing.QueryMetricsParams{Measures: []string{"cash"}, Range: &billing.MetricsRange{Last: "30d"}}},
	}

	// Run multiple concurrent Batch calls under -race to verify parallel page preflight safety and deterministic results.
	type workerResult struct {
		page    Page
		answers []BatchAnswer
		err     error
	}
	results := make([]workerResult, 4)
	var wg sync.WaitGroup
	for i := range results {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			var res workerResult
			res.err = svc.Batch(mctx, now, pageReq, queries, allow, func(p Page) { res.page = p }, func(a BatchAnswer) { res.answers = append(res.answers, a) })
			results[idx] = res
		}(i)
	}
	wg.Wait()
	for i, res := range results {
		require.NoError(t, res.err, "worker %d", i)
		require.Equal(t, []string{"USD", "EUR"}, res.page.Currencies, "worker %d", i)
		require.Equal(t, "USD", res.page.Currency, "worker %d", i)
		require.Len(t, res.page.Products, 2, "worker %d", i)
		require.Equal(t, "Pro", res.page.Products[0].Name, "worker %d", i)
		require.Equal(t, "Legacy", res.page.Products[1].Name, "worker %d", i)
		require.Len(t, res.answers, 1, "worker %d", i)
		require.NoError(t, res.answers[0].Err, "worker %d", i)
		require.Nil(t, res.answers[0].Invalid, "worker %d", i)
		require.Equal(t, "USD", res.answers[0].Currency, "worker %d", i)
	}

	// Context cancellation propagates cleanly without deadlock or goroutine leak.
	canceledCtx, cancel := context.WithCancel(mctx)
	cancel()
	err = svc.Batch(canceledCtx, now, pageReq, queries, allow, func(Page) {}, func(BatchAnswer) {})
	require.ErrorIs(t, err, context.Canceled)
}
