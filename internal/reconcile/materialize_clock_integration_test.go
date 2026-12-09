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
}
