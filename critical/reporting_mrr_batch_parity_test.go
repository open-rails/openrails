//go:build integration

package critical_test

import (
	"context"
	"encoding/json"
	"log/slog"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/metrics"
	"github.com/stretchr/testify/require"
)

// TestMetricsBatchMRRParity proves bit-for-bit parity between the shared
// ON COMMIT DROP temp-table Batch execution path and individual Execute calls
// across MRR, churn, NRR, GRR, expansion, cohort retention, plan moves,
// entries, scheduled MRR, CMRR, cancellations (including multi-row cancel
// episodes and unpriced cancel rows), at-risk MRR, Compare ("previous"),
// byPSP, byProducts, byCurrency, stale PSP lastKnown/heldBuckets, and repeated
// batches on a single pooled connection under both CacheStatement and
// CacheDescribe query exec modes.
func TestMetricsBatchMRRParity(t *testing.T) {
	a, p, sub1 := purchasedMembershipWith(t, 720)

	// Add a second product in EUR, a second customer (Bob), a cancel + resume +
	// re-cancel episode, and a scheduled period-end cancel so every derived
	// relation (mrr_mv, mrr_ln, mrr_ep, mrr_ep_items, mrr_rk, mrr_rc, mrr_now,
	// mrr_now_items) carries non-trivial rows.
	euroPlan := mrrPlan(t, a.alpha, "parity-eur", billing.CreatePriceParams{
		Currency: "EUR", Kind: "fixed",
		FixedPriceTerms: &billing.FixedPriceTerms{
			UnitAmount:           decIn(20_000_000, catalog.Currency("EUR")),
			BillingIntervalHours: ptr(720), AccessDurationHours: ptr(720),
		},
	})
	usdBig := mrrPlan(t, a.alpha, "parity-usd-big", billing.CreatePriceParams{
		Currency: "USD", Kind: "fixed",
		FixedPriceTerms: &billing.FixedPriceTerms{
			UnitAmount:           decUSD(25_000_000),
			BillingIntervalHours: ptr(720), AccessDurationHours: ptr(720),
		},
	})
	a.clock.Advance(48 * time.Hour)
	subEur := buyAs(t, a, p, a.aliceToken, euroPlan, 20_000_000, "parity-alice-eur")
	subBob := buyAs(t, a, p, a.bobToken, usdBig, 25_000_000, "parity-bob-usd")

	// Alice cancels her first subscription at period end, then resumes it, then
	// cancels at period end again (multi-row cancel episode: decided, reversed,
	// decided).
	a.clock.Advance(24 * time.Hour)
	customerCancel(t, a, sub1.ID)
	a.clock.Advance(6 * time.Hour)
	_, err := invoke[*billing.Subscription](t.Context(), a.alpha, "ResumeSubscription", sub1.ID)
	require.NoError(t, err)
	a.clock.Advance(6 * time.Hour)
	customerCancel(t, a, sub1.ID)

	// Bob cancels immediately to produce a realized churn movement, then
	// subscribes again to produce a reactivation.
	a.clock.Advance(24 * time.Hour)
	_, err = a.alpha.Subscriptions().Cancel(t.Context(), subBob.ID, billing.CancelSubscriptionParams{
		Reason: "parity churn", RevokeAccess: true,
	})
	require.NoError(t, err)
	a.clock.Advance(24 * time.Hour)
	_ = buyAs(t, a, p, a.bobToken, usdBig, 25_000_000, "parity-bob-reactivate")

	// Keep subEur active and insert an unpriced canceled subscription + cancel
	// row in mrr_log (no level rows) to verify mrr_ep preserves unpriced cancels
	// for FamCancellations while mrr_ep_items skips them for MRR derivation.
	_ = subEur
	mid := a.alpha.MerchantID().UUID()
	now := a.clock.Now()
	unpricedSubID := uuid.New()
	unpricedDecided := now.Add(-12 * time.Hour)
	require.NotNil(t, sub1.PSPID)
	pspUUID := sub1.PSPID.UUID()
	_, err = a.pool.Exec(t.Context(), `
		INSERT INTO `+booksTable(a.world, "subscriptions")+`
			(merchant_id, id, customer_id, product_id, status, rail, psp_id, started_at, canceled_at, ended_at, cancel_type, collection_policy, card_subscription)
		VALUES ($1, $2, $3, $4, 'canceled', 'stripe', $5, $6, $7, $7, 'user', 'engine', true)`,
		mid, unpricedSubID, customerOf(a.alice), sub1.ProductID.UUID(), pspUUID,
		unpricedDecided.Add(-48*time.Hour), unpricedDecided)
	require.NoError(t, err)
	_, err = a.pool.Exec(t.Context(), `
		INSERT INTO `+booksTable(a.world, "mrr_log")+`
			(merchant_id, subscription_id, customer_id, kind, occurred_at, change_id, action, cancel_type, decided_at, ends_at, actor, origin)
		VALUES ($1, $2, $3, 'cancel', $4, $5, 'decided', 'user', $4, $4, 'test', 'api')`,
		mid, unpricedSubID, customerOf(a.alice), unpricedDecided, uuid.New())
	require.NoError(t, err)

	a.clock.Advance(12 * time.Hour)
	now = a.clock.Now()

	rng := &billing.MetricsRange{Last: "90d"}
	next := &billing.MetricsRange{Next: "12w"}
	usdFilter := map[string][]string{"currency": {"USD"}}
	queries := []billing.MetricsBatchQuery{
		{ID: "mrr_cmp", Query: billing.QueryMetricsParams{Measures: []string{"mrr"}, Filters: usdFilter, Range: rng, Compare: "previous_period"}},
		{ID: "mrr_series", Query: billing.QueryMetricsParams{Measures: []string{"mrr"}, By: []string{"time"}, Grain: "day", Filters: usdFilter, Range: rng}},
		{ID: "mrr_by_currency", Query: billing.QueryMetricsParams{Measures: []string{"mrr", "subscribers"}, By: []string{"currency"}, Range: rng, Compare: "previous_period"}},
		{ID: "churn_by_psp", Query: billing.QueryMetricsParams{Measures: []string{"subscriber_churn_rate"}, By: []string{"psp"}, Filters: usdFilter, Range: rng}},
		{ID: "mrr_by_product", Query: billing.QueryMetricsParams{Measures: []string{"mrr", "subscribers"}, By: []string{"product_id"}, Filters: usdFilter, Range: rng}},
		{ID: "mrr_by_group", Query: billing.QueryMetricsParams{Measures: []string{"mrr"}, By: []string{"product_group"}, Filters: usdFilter, Range: rng}},
		{ID: "cmrr_cmp", Query: billing.QueryMetricsParams{Measures: []string{"cmrr"}, Filters: usdFilter, Range: rng, Compare: "previous_period"}},
		{ID: "arpa_cmp", Query: billing.QueryMetricsParams{Measures: []string{"arpa"}, Filters: usdFilter, Range: rng, Compare: "previous_period"}},
		{ID: "ltv", Query: billing.QueryMetricsParams{Measures: []string{"ltv"}, Filters: usdFilter, Range: rng}},
		{ID: "mrr_moves", Query: billing.QueryMetricsParams{Measures: []string{"mrr_movements"}, By: []string{"movement"}, Filters: usdFilter, Range: rng}},
		{ID: "mrr_moves_prod", Query: billing.QueryMetricsParams{Measures: []string{"mrr_movements"}, By: []string{"product_id"}, Filters: usdFilter, Range: rng}},
		{ID: "sub_moves", Query: billing.QueryMetricsParams{Measures: []string{"subscriber_movements"}, By: []string{"movement"}, Filters: usdFilter, Range: rng}},
		{ID: "net_new_cmp", Query: billing.QueryMetricsParams{Measures: []string{"net_new_mrr"}, Filters: usdFilter, Range: rng, Compare: "previous_period"}},
		{ID: "churn_rate_cmp", Query: billing.QueryMetricsParams{Measures: []string{"subscriber_churn_rate"}, Filters: usdFilter, Range: rng, Compare: "previous_period"}},
		{ID: "subs_lost_cmp", Query: billing.QueryMetricsParams{Measures: []string{"subscribers_lost"}, Filters: usdFilter, Range: rng, Compare: "previous_period"}},
		{ID: "nrr_grr_cmp", Query: billing.QueryMetricsParams{Measures: []string{"nrr", "grr"}, Filters: usdFilter, Range: rng, Compare: "previous_period"}},
		{ID: "expansion_cmp", Query: billing.QueryMetricsParams{Measures: []string{"net_expansion_mrr", "net_expansion_rate"}, Filters: usdFilter, Range: rng, Compare: "previous_period"}},
		{ID: "cohort", Query: billing.QueryMetricsParams{Measures: []string{"cohort_retention"}, By: []string{"cohort", "months_since_start", "basis"}, Filters: usdFilter, Range: rng}},
		{ID: "plan_moves", Query: billing.QueryMetricsParams{Measures: []string{"plan_moves", "plan_holders", "plan_move_rate"}, By: []string{"from_plan"}, Range: rng}},
		{ID: "entries", Query: billing.QueryMetricsParams{Measures: []string{"entries", "entry_mrr", "entry_arpa"}, By: []string{"plan"}, Filters: usdFilter, Range: rng}},
		{ID: "first_upgrade", Query: billing.QueryMetricsParams{Measures: []string{"first_upgrade_days"}, Range: rng}},
		{ID: "scheduled", Query: billing.QueryMetricsParams{Measures: []string{"scheduled_mrr"}, By: []string{"movement"}, Filters: usdFilter, Range: next}},
		{ID: "renewals_due", Query: billing.QueryMetricsParams{Measures: []string{"renewals_due"}, Filters: usdFilter, Range: next}},
		{ID: "forecast", Query: billing.QueryMetricsParams{Measures: []string{"expected_renewal_revenue"}, Filters: usdFilter, Range: next}},
		{ID: "cancellations", Query: billing.QueryMetricsParams{Measures: []string{"cancellations"}, By: []string{"cancel_type", "reversed"}, Range: rng, Compare: "previous_period"}},
		{ID: "at_risk_cmp", Query: billing.QueryMetricsParams{Measures: []string{"mrr_at_risk"}, Filters: usdFilter, Range: rng, Compare: "previous_period"}},
		{ID: "at_risk_net", Query: billing.QueryMetricsParams{Measures: []string{"net_new_mrr_at_risk", "at_risk_recovery_rate"}, Filters: usdFilter, Range: rng}},
	}

	mctx := merchant.WithID(t.Context(), a.alpha.MerchantID())
	allowAll := func(*metrics.Plan) error { return nil }

	assertBatchMatchesCTE := func(t *testing.T, svc, cteSvc *metrics.Service, ctx context.Context, at time.Time) {
		t.Helper()
		got := map[string]*metrics.Result{}
		err := svc.Batch(ctx, at, nil, queries, allowAll, func(metrics.Page) {}, func(ans metrics.BatchAnswer) {
			require.Nil(t, ans.Invalid, "query %s invalid: %+v", ans.ID, ans.Invalid)
			require.NoError(t, ans.Err, "query %s err", ans.ID)
			require.NotNil(t, ans.Result, "query %s nil result", ans.ID)
			got[ans.ID] = ans.Result
		})
		require.NoError(t, err)
		require.Len(t, got, len(queries))

		// Verify cancellations includes the unpriced book-import cancel row.
		cancelsJSON, err := json.Marshal(got["cancellations"].Rows)
		require.NoError(t, err)
		require.Contains(t, string(cancelsJSON), `"user"`, "cancellations must include cancel rows")

		for _, q := range queries {
			plan, invalid := metrics.ValidateIn(&q.Query, at, time.UTC)
			require.Nil(t, invalid, q.ID)
			// Compare against pure direct CTE execution (never TempTables).
			want, err := cteSvc.ExecuteCTE(mctx, plan)
			require.NoError(t, err, "ExecuteCTE %s", q.ID)
			wantJSON, err := json.Marshal(want)
			require.NoError(t, err, q.ID)
			gotJSON, err := json.Marshal(got[q.ID])
			require.NoError(t, err, q.ID)
			require.JSONEq(t, string(wantJSON), string(gotJSON), "batch vs CTE parity mismatch for %s", q.ID)

			// Also verify single-query Execute (which uses TempTables for >=2 MRR
			// executions such as Compare and composites) matches pure CTEs.
			execRes, err := svc.Execute(ctx, plan)
			require.NoError(t, err, "Execute %s", q.ID)
			execJSON, err := json.Marshal(execRes)
			require.NoError(t, err, q.ID)
			require.JSONEq(t, string(wantJSON), string(execJSON), "Execute vs CTE parity mismatch for %s", q.ID)
		}
	}

	cteDB, err := db.NewWithPGXPool(slog.Default(), a.pool, a.schema)
	require.NoError(t, err)
	cteDB.SetMerchantConfig(defaultParityMerchantConfig{})
	cteSvc := metrics.NewService(cteDB)

	// 1. Fresh PSP parity (TempTables vs pure CTEs) + repeated batches on a
	// single-connection pool under both CacheStatement and CacheDescribe.
	for _, tc := range []struct {
		name string
		mode pgx.QueryExecMode
	}{
		{"cache_statement_single_conn", pgx.QueryExecModeCacheStatement},
		{"cache_describe_single_conn", pgx.QueryExecModeCacheDescribe},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := a.pool.Config().Copy()
			cfg.MaxConns = 1
			cfg.ConnConfig.DefaultQueryExecMode = tc.mode
			pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
			require.NoError(t, err)
			t.Cleanup(pool.Close)
			database, err := db.NewWithPGXPool(slog.Default(), pool, a.schema)
			require.NoError(t, err)
			database.SetMerchantConfig(defaultParityMerchantConfig{})
			svc := metrics.NewService(database)

			// Run 3 consecutive batches on the same 1-connection pool to prove
			// ephemeral pg_temp tables never poison pgx statement caches.
			for range 3 {
				assertBatchMatchesCTE(t, svc, cteSvc, mctx, now)
			}
		})
	}

	// 2. BindMerchantTx savepoint reuse: multiple sequential Batch and Execute
	// calls inside a single caller-owned transaction must never hit 42P07
	// ("relation already exists") even though ON COMMIT DROP waits for top-level
	// COMMIT.
	t.Run("bind_merchant_tx_savepoint_reuse", func(t *testing.T) {
		database, err := db.NewWithPGXPool(slog.Default(), a.pool, a.schema)
		require.NoError(t, err)
		database.SetMerchantConfig(defaultParityMerchantConfig{})
		tx, err := a.pool.Begin(t.Context())
		require.NoError(t, err)
		defer func() { _ = tx.Rollback(context.Background()) }()

		txCtx, boundDB, err := database.BindMerchantTx(t.Context(), tx, a.alpha.MerchantID())
		require.NoError(t, err)
		boundSvc := metrics.NewService(boundDB)

		for range 2 {
			assertBatchMatchesCTE(t, boundSvc, cteSvc, txCtx, now)
		}
		require.NoError(t, tx.Commit(t.Context()))
	})

	// 3. Read-only transaction fallback (SQLSTATE 25006 -> ErrTempTableUnavailable):
	// both Execute and Batch must cleanly fall back to direct CTE execution with
	// exact parity when CREATE TEMP TABLE is refused.
	t.Run("read_only_tx_falls_back_to_cte", func(t *testing.T) {
		database, err := db.NewWithPGXPool(slog.Default(), a.pool, a.schema)
		require.NoError(t, err)
		database.SetMerchantConfig(defaultParityMerchantConfig{})
		tx, err := a.pool.BeginTx(t.Context(), pgx.TxOptions{AccessMode: pgx.ReadOnly})
		require.NoError(t, err)
		defer func() { _ = tx.Rollback(context.Background()) }()

		txCtx, boundDB, err := database.BindMerchantTx(t.Context(), tx, a.alpha.MerchantID())
		require.NoError(t, err)
		roSvc := metrics.NewService(boundDB)

		assertBatchMatchesCTE(t, roSvc, cteSvc, txCtx, now)
		require.NoError(t, tx.Commit(t.Context()))
	})

	// 4. Stale PSP freshness (Stage 2 lastKnown + heldBuckets cutAt batching):
	// mark the PSP stale with read_at in the past and prove bit-for-bit parity
	// against pure CTEs (both normal and read-only fallback).
	t.Run("stale_psp_last_known_and_held_buckets", func(t *testing.T) {
		staleAt := now.Add(-36 * time.Hour)
		_, err := a.pool.Exec(t.Context(), `
			INSERT INTO `+booksTable(a.world, "psp_sync_state")+` (merchant_id, psp_id, stale_since, read_at)
			VALUES ($1, $2, $3, $3)
			ON CONFLICT (merchant_id, psp_id, custodian_id) DO UPDATE SET stale_since = EXCLUDED.stale_since, read_at = EXCLUDED.read_at, last_webhook_at = NULL, last_pull_at = NULL`,
			mid, pspUUID, staleAt)
		require.NoError(t, err)

		database, err := db.NewWithPGXPool(slog.Default(), a.pool, a.schema)
		require.NoError(t, err)
		database.SetMerchantConfig(defaultParityMerchantConfig{})
		svc := metrics.NewService(database)
		assertBatchMatchesCTE(t, svc, cteSvc, mctx, now)

		// Also verify Stage-2 stale-PSP fallback inside a READ ONLY transaction.
		tx, err := a.pool.BeginTx(t.Context(), pgx.TxOptions{AccessMode: pgx.ReadOnly})
		require.NoError(t, err)
		defer func() { _ = tx.Rollback(context.Background()) }()
		txCtx, boundDB, err := database.BindMerchantTx(t.Context(), tx, a.alpha.MerchantID())
		require.NoError(t, err)
		assertBatchMatchesCTE(t, metrics.NewService(boundDB), cteSvc, txCtx, now)
		require.NoError(t, tx.Commit(t.Context()))
	})
}

type defaultParityMerchantConfig struct{}

func (defaultParityMerchantConfig) MerchantSettings(context.Context, billing.MerchantID) (string, billing.MerchantSettings, error) {
	return "Alpha", billing.MerchantSettings{}, nil
}
func (defaultParityMerchantConfig) MerchantMessages(context.Context, billing.MerchantID) (billing.MessageSettings, error) {
	return billing.MessageSettings{}, nil
}
func (defaultParityMerchantConfig) StoredCurrencies(context.Context, billing.MerchantID) ([]billing.PricingUnit, error) {
	return nil, nil
}
func (defaultParityMerchantConfig) MerchantNotifications(context.Context, billing.MerchantID) (*billing.NotificationsConfig, error) {
	return nil, nil
}
func (defaultParityMerchantConfig) MerchantEventNotices(context.Context, billing.MerchantID) (*billing.EventNoticesConfig, error) {
	return nil, nil
}
func (defaultParityMerchantConfig) LoadMerchantConfig(context.Context, billing.MerchantID) error {
	return nil
}
