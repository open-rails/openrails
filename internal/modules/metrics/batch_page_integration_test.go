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
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/eventstore"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/migrate"
	"github.com/open-rails/openrails/internal/modules/mrrhistory"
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

func TestBatchCachingProjectedParallelAndPSPFreshness(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("OPENRAILS_CRITICAL_DSN"))
	if dsn == "" {
		t.Skip("OPENRAILS_CRITICAL_DSN is not set")
	}
	ctx := t.Context()
	rawPool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(rawPool.Close)

	schema := "metrics_perf_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:20]
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	require.NoError(t, migrate.Apply(ctx, rawPool, migrate.Options{Schema: schema, Logger: logger}))
	t.Cleanup(func() {
		_, _ = rawPool.Exec(context.Background(), fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", pgx.Identifier{schema}.Sanitize()))
	})

	database, err := db.NewWithPGXPool(logger, rawPool, schema)
	require.NoError(t, err)

	mid := billing.MerchantID(uuid.New())
	custID := uuid.New()
	pspSub := uuid.New()
	pspPayOnly := uuid.New()
	pspEmpty := uuid.New()
	prodID := uuid.New()
	priceID := uuid.New()
	subID := uuid.New()
	itemID := uuid.New()
	now := time.Date(2026, 12, 12, 4, 0, 0, 0, time.UTC)

	_, err = database.DataPool().Exec(ctx, `INSERT INTO billing.merchants (id, slug, status) VALUES ($1, $2, 'active')`, mid.UUID(), "mperf-"+uuid.NewString()[:8])
	require.NoError(t, err)

	mctx := merchant.WithID(ctx, mid)
	err = database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx,
			`INSERT INTO `+schema+`.psps (merchant_id, id, key, rail, environment, account_id)
			 VALUES ($1, $2, 'stripe-sub', 'stripe', 'test', 'acct_sub'),
			        ($1, $3, 'stripe-pay', 'stripe', 'test', 'acct_pay'),
			        ($1, $4, 'solana-empty', 'solana', 'devnet', 'acct_sol')`,
			mid.UUID(), pspSub, pspPayOnly, pspEmpty)
		require.NoError(t, err)
		_, err = tx.Exec(ctx, `INSERT INTO `+schema+`.customers (merchant_id, id) VALUES ($1, $2)`, mid.UUID(), custID)
		require.NoError(t, err)
		_, err = tx.Exec(ctx, `INSERT INTO `+schema+`.products (merchant_id, id, key, display_name, tier_rank, archived) VALUES ($1, $2, 'pro', 'Pro', 0, false)`, mid.UUID(), prodID)
		require.NoError(t, err)
		_, err = tx.Exec(ctx,
			`INSERT INTO `+schema+`.prices (merchant_id, id, product_id, key, public_id, kind, amount, currency, billing_interval_months, archived, revision, edits)
			 VALUES ($1, $2, $3, 'pro-usd', 'pro:pro-usd', 'fixed', 2000, 'USD', 1, false, 1, 0)`,
			mid.UUID(), priceID, prodID)
		require.NoError(t, err)
		_, err = tx.Exec(ctx,
			`INSERT INTO `+schema+`.subscriptions (merchant_id, id, customer_id, psp_id, product_id, price_id, status, rail, collection_policy, card_subscription, started_at, created_at, updated_at)
			 VALUES ($1, $2, $3, $4, $5, $6, 'active', 'stripe', 'provider', true, $7, $7, $7)`,
			mid.UUID(), subID, custID, pspSub, prodID, priceID, now.Add(-48*time.Hour))
		require.NoError(t, err)
		_, err = tx.Exec(ctx,
			`INSERT INTO `+schema+`.subscription_items (merchant_id, id, subscription_id, customer_id, product_id, price_id, is_primary, quantity, created_at, updated_at)
			 VALUES ($1, $2, $3, $4, $5, $6, true, 1, $7, $7)`,
			mid.UUID(), itemID, subID, custID, prodID, priceID, now.Add(-48*time.Hour))
		require.NoError(t, err)
		_, err = tx.Exec(ctx,
			`INSERT INTO `+schema+`.mrr_log (merchant_id, subscription_id, subscription_item_id, customer_id, kind, occurred_at, change_id, currency, product_id, price_id, mrr_before, mrr, cause, imported, returned)
			 VALUES ($1, $2, $3, $4, 'level', $5, $6, 'USD', $7, $8, 0, 2000, 'subscribed', false, false)`,
			mid.UUID(), subID, itemID, custID, now.Add(-48*time.Hour), uuid.New(), prodID, priceID)
		require.NoError(t, err)
		invID := uuid.New()
		_, err = tx.Exec(ctx,
			`INSERT INTO `+schema+`.invoices (merchant_id, id, customer_id, psp_id, origin, status, currency, subtotal, total, number, payment_status, collection_method, collection_owner, finalized_at, completed_at)
			 VALUES ($1, $2, $3, $4, 'merchant', 'paid', 'USD', 5000, 5000, 1001, 'succeeded', 'charge_automatically', 'provider', $5, $5)`,
			mid.UUID(), invID, custID, pspPayOnly, now.Add(-24*time.Hour))
		require.NoError(t, err)
		_, err = tx.Exec(ctx,
			`INSERT INTO `+schema+`.payments (merchant_id, id, customer_id, psp_id, invoice_id, channel, rail, transaction_id, amount, currency, occurred_at)
			 VALUES ($1, $2, $3, $4, $5, 'rail', 'stripe', 'ch_pay_only', 5000, 'USD', $6)`,
			mid.UUID(), uuid.New(), custID, pspPayOnly, invID, now.Add(-24*time.Hour))
		require.NoError(t, err)
		return nil
	})
	require.NoError(t, err)

	// 1. Verify ListPSPFreshness LATERAL index-only query matches exact PSP flags.
	err = database.ReadMerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := database.NewWithPgxTx(tx).Gen(ctx).ListPSPFreshness(ctx, gen.ListPSPFreshnessParams{MerchantID: mid.UUID()})
		require.NoError(t, err)
		byKey := map[string]gen.ListPSPFreshnessRow{}
		for _, r := range rows {
			byKey[r.Key] = r
		}
		require.Len(t, byKey, 3)
		require.True(t, byKey["stripe-sub"].LiveSubscriptions)
		require.True(t, byKey["stripe-sub"].HasData)
		require.False(t, byKey["stripe-pay"].LiveSubscriptions)
		require.True(t, byKey["stripe-pay"].HasData)
		require.False(t, byKey["solana-empty"].LiveSubscriptions)
		require.False(t, byKey["solana-empty"].HasData)
		return nil
	})
	require.NoError(t, err)

	// 2. Backfill Layer-2/Layer-3 projection so projected MRR queries decouple onto the parallel worker pool.
	_, err = mrrhistory.BackfillMerchant(ctx, database.DataPool(), mid.UUID())
	require.NoError(t, err)

	clockNow := now
	svc := NewService(database)
	svc.Cache(nil, func() time.Time { return clockNow }, nil, nil)
	allow := func(*Plan) error { return nil }
	rng := &billing.MetricsRange{Last: "30d"}
	usd := map[string][]string{"currency": {"USD"}}
	queries := []billing.MetricsBatchQuery{
		{ID: "mrr", Query: billing.QueryMetricsParams{Measures: []string{"mrr"}, Filters: usd, Range: rng}},
		{ID: "mrr_moves", Query: billing.QueryMetricsParams{Measures: []string{"mrr_movements"}, Filters: usd, Range: rng}},
		{ID: "scheduled_mrr", Query: billing.QueryMetricsParams{Measures: []string{"scheduled_mrr"}, Filters: usd, Range: &billing.MetricsRange{Next: "12w"}}},
		{ID: "renewals_due", Query: billing.QueryMetricsParams{Measures: []string{"renewals_due"}, Filters: usd, Range: &billing.MetricsRange{Next: "12w"}}},
		{ID: "cash", Query: billing.QueryMetricsParams{Measures: []string{"cash"}, Filters: usd, Range: rng}},
	}
	runBatch := func() map[string]*Result {
		out := map[string]*Result{}
		err := svc.Batch(mctx, clockNow, nil, queries, allow, func(Page) {}, func(a BatchAnswer) {
			require.NoError(t, a.Err, a.ID)
			require.Nil(t, a.Invalid, a.ID)
			out[a.ID] = a.Result
		})
		require.NoError(t, err)
		return out
	}

	first := runBatch()
	require.Equal(t, MoneyCell{Amount: 2000, Scale: 6}, first["mrr"].Rows[0][0])
	require.Equal(t, MoneyCell{Amount: 5000, Scale: 6}, first["cash"].Rows[0][0])

	// Insert a second payment without advancing the clock.
	err = database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
		invID := uuid.New()
		_, err := tx.Exec(ctx,
			`INSERT INTO `+schema+`.invoices (merchant_id, id, customer_id, psp_id, origin, status, currency, subtotal, total, number, payment_status, collection_method, collection_owner, finalized_at, completed_at)
			 VALUES ($1, $2, $3, $4, 'merchant', 'paid', 'USD', 3000, 3000, 1002, 'succeeded', 'charge_automatically', 'provider', $5, $5)`,
			mid.UUID(), invID, custID, pspPayOnly, now.Add(-1*time.Hour))
		require.NoError(t, err)
		_, err = tx.Exec(ctx,
			`INSERT INTO `+schema+`.payments (merchant_id, id, customer_id, psp_id, invoice_id, channel, rail, transaction_id, amount, currency, occurred_at)
			 VALUES ($1, $2, $3, $4, $5, 'rail', 'stripe', 'ch_pay_second', 3000, 'USD', $6)`,
			mid.UUID(), uuid.New(), custID, pspPayOnly, invID, now.Add(-1*time.Hour))
		return err
	})
	require.NoError(t, err)

	// Direct Execute reads live cash (8000), while warm Batch serves cached cash (5000 -> "0.005") within BooksCacheTTL.
	cashPlan, invalid := ValidateIn(&billing.QueryMetricsParams{Measures: []string{"cash"}, Filters: usd, Range: rng}, clockNow, time.UTC)
	require.Nil(t, invalid)
	directCash, err := svc.Execute(mctx, cashPlan)
	require.NoError(t, err)
	require.Equal(t, MoneyCell{Amount: 8000, Scale: 6}, directCash.Rows[0][0])

	warm := runBatch()
	require.Equal(t, "0.005", warm["cash"].Rows[0][0])

	// Past BooksCacheTTL (2m): Batch recomputes cash (8000).
	clockNow = clockNow.Add(BooksCacheTTL)
	refreshed := runBatch()
	require.Equal(t, MoneyCell{Amount: 8000, Scale: 6}, refreshed["cash"].Rows[0][0])
}

func TestBatchPageWarmCacheFractionalCashAndCurrencySort(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("OPENRAILS_CRITICAL_DSN"))
	if dsn == "" {
		t.Skip("OPENRAILS_CRITICAL_DSN is not set")
	}
	ctx := t.Context()
	rawPool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(rawPool.Close)

	schema := "metrics_page_cache_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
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
	now := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)

	_, err = database.DataPool().Exec(ctx, `INSERT INTO billing.merchants (id, slug, status) VALUES ($1, $2, 'active')`, mid.UUID(), "mpagecache-"+uuid.NewString()[:8])
	require.NoError(t, err)

	mctx := merchant.WithID(ctx, mid)
	err = database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO `+schema+`.psps (merchant_id, id, key, rail, environment, account_id) VALUES ($1, $2, 'stripe-main', 'stripe', 'test', 'acct_page_cache')`, mid.UUID(), pspID)
		require.NoError(t, err)
		_, err = tx.Exec(ctx, `INSERT INTO `+schema+`.customers (merchant_id, id) VALUES ($1, $2)`, mid.UUID(), custID)
		require.NoError(t, err)

		// Seed fractional-cent USD ($73,080.60 -> "73080.6"), whole-dollar GBP (£72,892 -> "72892"),
		// scale-4 JPY (¥60,000 -> "60000"), and EUR (€50,000 -> "50000").
		type seed struct {
			currency string
			amount   int64
			num      int64
			txID     string
		}
		for _, s := range []seed{
			{"USD", 73_080_600_000, 1001, "ch_usd_frac"},
			{"GBP", 72_892_000_000, 1002, "ch_gbp_whole"},
			{"JPY", 600_000_000, 1003, "ch_jpy_scale4"},
			{"EUR", 50_000_000_000, 1004, "ch_eur_whole"},
		} {
			invID := uuid.New()
			_, err = tx.Exec(ctx,
				`INSERT INTO `+schema+`.invoices (merchant_id, id, customer_id, psp_id, origin, status, currency, subtotal, total, number, payment_status, collection_method, collection_owner, finalized_at, completed_at)
				 VALUES ($1, $2, $3, $4, 'merchant', 'paid', $5, $6, $6, $7, 'succeeded', 'charge_automatically', 'provider', $8, $8)`,
				mid.UUID(), invID, custID, pspID, s.currency, s.amount, s.num, now.Add(-24*time.Hour))
			require.NoError(t, err)
			_, err = tx.Exec(ctx,
				`INSERT INTO `+schema+`.payments (merchant_id, id, customer_id, psp_id, invoice_id, channel, rail, transaction_id, amount, currency, occurred_at)
				 VALUES ($1, $2, $3, $4, $5, 'rail', 'stripe', $6, $7, $8, $9)`,
				mid.UUID(), uuid.New(), custID, pspID, invID, s.txID, s.amount, s.currency, now.Add(-24*time.Hour))
			require.NoError(t, err)
		}
		return nil
	})
	require.NoError(t, err)

	svc := NewService(database)
	svc.Cache(nil, func() time.Time { return now }, nil, nil)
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

	run := func() (Page, map[string]BatchAnswer) {
		var settled Page
		answers := map[string]BatchAnswer{}
		err := svc.Batch(mctx, now, pageReq, queries, allow, func(p Page) { settled = p }, func(a BatchAnswer) {
			require.NoError(t, a.Err, a.ID)
			require.Nil(t, a.Invalid, a.ID)
			answers[a.ID] = a
		})
		require.NoError(t, err)
		return settled, answers
	}

	wantOrder := []string{"USD", "GBP", "JPY", "EUR"}

	// First call: cold cache (live MoneyCell values).
	coldPage, coldAnswers := run()
	require.Equal(t, wantOrder, coldPage.Currencies)
	require.Equal(t, "USD", coldPage.Currency)
	require.Equal(t, MoneyCell{Amount: 73_080_600_000, Scale: 6}, coldAnswers["cash"].Result.Rows[0][0])

	// Second call: warm cache (JSON-decoded major-unit decimal strings "73080.6", "72892", "60000", "50000").
	warmPage, warmAnswers := run()
	require.Equal(t, wantOrder, warmPage.Currencies, "warm cache must preserve currency sort order without crashing or double-scaling")
	require.Equal(t, "USD", warmPage.Currency)
	require.Equal(t, "73080.6", warmAnswers["cash"].Result.Rows[0][0])
}
