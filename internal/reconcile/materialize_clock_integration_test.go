//go:build integration

package reconcile

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/migrate"
	"github.com/open-rails/openrails/internal/modules/mrrhistory"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
)

func TestMaterializeSubscriptionUsesInjectedClock(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("OPENRAILS_CRITICAL_DSN"))
	if dsn == "" {
		t.Skip("OPENRAILS_CRITICAL_DSN is not set")
	}
	ctx := t.Context()
	rawPool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(rawPool.Close)

	schema := "reconcile_clk_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:20]
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	require.NoError(t, migrate.Apply(ctx, rawPool, migrate.Options{Schema: schema, Logger: logger}))
	t.Cleanup(func() {
		_, _ = rawPool.Exec(context.Background(), fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", pgx.Identifier{schema}.Sanitize()))
	})

	database, err := db.NewWithPGXPool(logger, rawPool, schema)
	require.NoError(t, err)

	mid := billing.MerchantID(uuid.New())
	custID := uuid.New()
	prodID := uuid.New()
	priceID := uuid.New()
	pspID := uuid.New()
	injectedNow := time.Date(2031, 5, 10, 8, 15, 30, 0, time.UTC)
	startedAt := injectedNow.Add(-24 * time.Hour)
	periodEnd := injectedNow.Add(29 * 24 * time.Hour)

	pool := database.DataPool()
	_, err = pool.Exec(ctx, `INSERT INTO billing.merchants (id, slug, status) VALUES ($1, $2, 'active')`, mid.UUID(), "clk-"+uuid.NewString()[:8])
	require.NoError(t, err)

	mctx := merchant.WithID(ctx, mid)
	err = database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		_, err := q.RegisterPSP(ctx, gen.RegisterPSPParams{ID: pspID, MerchantID: mid.UUID(), Key: "stripe-clk", Rail: "stripe", Environment: "test", AccountID: "acct_clk"})
		require.NoError(t, err)
		_, err = tx.Exec(ctx, `INSERT INTO `+schema+`.customers (merchant_id, id) VALUES ($1, $2)`, mid.UUID(), custID)
		require.NoError(t, err)
		_, err = tx.Exec(ctx, `INSERT INTO `+schema+`.products (merchant_id, id, key, display_name, tier_rank, archived) VALUES ($1, $2, 'pro', 'Pro', 0, false)`, mid.UUID(), prodID)
		require.NoError(t, err)
		_, err = tx.Exec(ctx, `INSERT INTO `+schema+`.prices (merchant_id, id, product_id, key, kind, currency, amount, billing_interval_hours, archived, revision, public_id, edits) VALUES ($1, $2, $3, 'pro-monthly', 'fixed', 'USD', 10000000, 720, false, 1, 'prc_clk_1', 0)`, mid.UUID(), priceID, prodID)
		require.NoError(t, err)
		return nil
	})
	require.NoError(t, err)

	writer := &PGLocalWriter{DB: database, Now: func() time.Time { return injectedNow }}
	res, err := writer.MaterializeSubscription(mctx, MaterializeSubscriptionAction{
		Provider:           ProviderStripe,
		Rail:               string(models.RailStripe),
		PspID:              pspID,
		RailSubscriptionID: "sub_clock_injected",
		CustomerID:         custID,
		PriceID:            priceID,
		Status:             models.StatusActive,
		StartedAt:          startedAt,
		StartStated:        true,
		PeriodStartsAt:     &startedAt,
		PeriodEndsAt:       &periodEnd,
	})
	require.NoError(t, err)
	require.True(t, res.Created)

	var createdAt, updatedAt time.Time
	err = database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT created_at, updated_at FROM `+schema+`.subscriptions WHERE merchant_id = $1 AND id = $2`,
			mid.UUID(), res.SubscriptionID).Scan(&createdAt, &updatedAt)
	})
	require.NoError(t, err)
	require.True(t, createdAt.Equal(injectedNow), "created_at = %s, want injected clock %s", createdAt, injectedNow)
	require.True(t, updatedAt.Equal(injectedNow), "updated_at = %s, want injected clock %s", updatedAt, injectedNow)

	// Materialized provider subscriptions must record their opening MRR level
	// as imported=true so subsequent Restate calls can replace provisional dates
	// without leaving permanent live rows on the import day.
	var liveLevels, importedLevels int
	require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx,
			`SELECT count(*) FILTER (WHERE imported = false), count(*) FILTER (WHERE imported = true)
			 FROM `+schema+`.mrr_log WHERE merchant_id = $1 AND subscription_id = $2 AND kind = 'level'`,
			mid.UUID(), res.SubscriptionID).Scan(&liveLevels, &importedLevels)
	}))
	require.Zero(t, liveLevels, "MaterializeSubscription must not write live (imported=false) MRR level rows")
	require.Equal(t, 1, importedLevels, "MaterializeSubscription must write an imported opening MRR level")
}

func TestMaterializeImportedMRRRestatesCleanlyAndSettleRepairsFutureStart(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("OPENRAILS_CRITICAL_DSN"))
	if dsn == "" {
		t.Skip("OPENRAILS_CRITICAL_DSN is not set")
	}
	ctx := t.Context()
	rawPool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(rawPool.Close)

	schema := "reconcile_mrr_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:20]
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	require.NoError(t, migrate.Apply(ctx, rawPool, migrate.Options{Schema: schema, Logger: logger}))
	t.Cleanup(func() {
		_, _ = rawPool.Exec(context.Background(), fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", pgx.Identifier{schema}.Sanitize()))
	})

	database, err := db.NewWithPGXPool(logger, rawPool, schema)
	require.NoError(t, err)

	mid := billing.MerchantID(uuid.New())
	custID := uuid.New()
	prodID := uuid.New()
	priceID := uuid.New()
	pspID := uuid.New()
	now := time.Date(2026, 12, 13, 0, 37, 12, 0, time.UTC)
	futureBilling := time.Date(2027, 1, 11, 0, 0, 0, 0, time.UTC)
	realStart := time.Date(2026, 12, 12, 0, 0, 0, 0, time.UTC)

	pool := database.DataPool()
	_, err = pool.Exec(ctx, `INSERT INTO billing.merchants (id, slug, status) VALUES ($1, $2, 'active')`, mid.UUID(), "mat-"+uuid.NewString()[:8])
	require.NoError(t, err)

	mctx := merchant.WithID(ctx, mid)
	require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		if _, err := q.RegisterPSP(ctx, gen.RegisterPSPParams{ID: pspID, MerchantID: mid.UUID(), Key: "nmi-live", Rail: "nmi", Environment: "live", AccountID: "gw_mat"}); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO `+schema+`.customers (merchant_id, id) VALUES ($1, $2)`, mid.UUID(), custID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO `+schema+`.products (merchant_id, id, key, display_name, tier_rank, archived) VALUES ($1, $2, 'pro', 'Pro', 0, false)`, mid.UUID(), prodID); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO `+schema+`.prices (merchant_id, id, product_id, key, kind, currency, amount, billing_interval_hours, archived, revision, public_id, edits, provider_owned, provider_psp_id, provider_snapshot, provider_access_default) VALUES ($1, $2, $3, 'pro-30d', 'fixed', 'USD', 23000000, 720, false, 1, 'prc_mat_1', 0, true, $4::uuid, jsonb_build_object('psp_id', ($4::uuid)::text, 'plan_id', 'plan_30d'), true)`, mid.UUID(), priceID, prodID, pspID)
		return err
	}))

	// 1. Materialize with clamped provisional start (now = Dec 13); later pull
	// started_at back to realStart (Dec 12) and Restate -> zero Dec 13 rows left.
	writer := &PGLocalWriter{DB: database, Now: func() time.Time { return now }}
	res, err := writer.MaterializeSubscription(mctx, MaterializeSubscriptionAction{
		Provider:           ProviderNMI,
		Rail:               string(models.RailNMI),
		PspID:              pspID,
		RailSubscriptionID: "12923056019",
		CustomerID:         custID,
		PriceID:            priceID,
		ProductID:          prodID,
		Status:             models.StatusActive,
		StartedAt:          futureBilling, // clamped to now
		StartStated:        true,
		PeriodEndsAt:       &futureBilling,
	})
	require.NoError(t, err)
	require.True(t, res.Created)

	require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		if _, err := q.RecoverSubscriptionStart(ctx, gen.RecoverSubscriptionStartParams{
			MerchantID: mid.UUID(), ID: res.SubscriptionID, StartedAt: realStart, Now: now,
		}); err != nil {
			return err
		}
		return mrrhistory.Restate(ctx, q, mid.UUID(), []uuid.UUID{res.SubscriptionID}, now)
	}))

	var levelCount, dec13Count, liveCount int
	var onlyOccurredAt time.Time
	require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx,
			`SELECT count(*),
			        count(*) FILTER (WHERE occurred_at >= '2026-12-13T00:00:00Z'),
			        count(*) FILTER (WHERE imported = false),
			        min(occurred_at)
			 FROM `+schema+`.mrr_log WHERE merchant_id = $1 AND subscription_id = $2 AND kind = 'level'`,
			mid.UUID(), res.SubscriptionID).Scan(&levelCount, &dec13Count, &liveCount, &onlyOccurredAt)
	}))
	require.Equal(t, 1, levelCount)
	require.Zero(t, dec13Count, "provisional Dec 13 level must be completely replaced when realStart arrives")
	require.Zero(t, liveCount, "materialized subscription must have zero live (imported=false) levels")
	require.True(t, onlyOccurredAt.Equal(realStart), "MRR level must be dated at realStart=%s, got %s", realStart, onlyOccurredAt)

	// 2. Existing subscription stuck with future started_at (e.g. pre-#1764 row):
	// settlePSPRead must repair started_at back to next_billing_at - 1 cycle (Dec 12).
	subFutureID := uuid.New()
	require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO `+schema+`.subscriptions (
			merchant_id, id, customer_id, product_id, price_id, psp_id, rail, collection_policy, card_subscription,
			rail_subscription_id, status, started_at, current_period_ends_at, provider_access_default_snapshot, created_at, updated_at
		) VALUES ($1, $2, $3, $4, $5, $6, 'nmi', 'nmi_schedule', true, '12924553291', 'active', $7, $7, true, $8, $8)`,
			mid.UUID(), subFutureID, custID, prodID, priceID, pspID, futureBilling, now)
		return err
	}))
	var loaded *models.Subscription
	require.NoError(t, database.RunInMerchantConn(mctx, func(ctx context.Context) error {
		var lerr error
		loaded, lerr = subscriptions.NewSubscriptionRepo(database).GetByID(ctx, subFutureID)
		if lerr != nil {
			return lerr
		}
		return settlePSPRead(ctx, database, nil, loaded, &PSPRead{
			Terms: &RemoteSubscription{
				RailSubscriptionID: "12924553291",
				Status:             SubscriptionStatusActive,
				NextBillingAt:      &futureBilling,
				IntervalDays:       30,
			},
		}, now)
	}))
	var repairedStart time.Time
	require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT started_at FROM `+schema+`.subscriptions WHERE merchant_id = $1 AND id = $2`,
			mid.UUID(), subFutureID).Scan(&repairedStart)
	}))
	require.True(t, repairedStart.Equal(realStart), "settlePSPRead must repair future started_at=%s to %s, got %s", futureBilling, realStart, repairedStart)
}
