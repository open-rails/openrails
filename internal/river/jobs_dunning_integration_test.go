//go:build integration

package riverjobs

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
	"github.com/jonboulle/clockwork"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/migrate"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
)

func TestOverdueRenewalsRunsForReadOnlyMerchant(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("OPENRAILS_CRITICAL_DSN"))
	if dsn == "" {
		t.Skip("OPENRAILS_CRITICAL_DSN is not set")
	}
	ctx := t.Context()
	rawPool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(rawPool.Close)

	schema := "river_dunning_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	require.NoError(t, migrate.Apply(ctx, rawPool, migrate.Options{Schema: schema, Logger: logger}))
	t.Cleanup(func() {
		_, _ = rawPool.Exec(context.Background(), fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", pgx.Identifier{schema}.Sanitize()))
	})

	database, err := db.NewWithPGXPool(logger, rawPool, schema)
	require.NoError(t, err)

	now := time.Date(2026, time.December, 9, 12, 0, 0, 0, time.UTC)
	periodEnd := now.Add(-48 * time.Hour)
	mid := uuid.New()
	pspID := uuid.New()
	custID := uuid.New()
	prodID := uuid.New()
	subID := uuid.New()

	// Seed merchant explicitly in readonly posture.
	_, err = database.DataPool().Exec(ctx,
		`INSERT INTO billing.merchants (id, slug, status, writes, destructive_armed) VALUES ($1, $2, 'active', 'readonly', false)`,
		mid, "dun-ro-"+mid.String()[:8])
	require.NoError(t, err)
	_, err = database.DataPool().Exec(ctx,
		`INSERT INTO billing.psps (id, merchant_id, key, rail, environment, account_id) VALUES ($1, $2, 'nmi-main', 'nmi', 'test', '579145')`,
		pspID, mid)
	require.NoError(t, err)
	_, err = database.DataPool().Exec(ctx,
		`INSERT INTO billing.customers (id, merchant_id, key) VALUES ($1, $2, 'cus-ro')`,
		custID, mid)
	require.NoError(t, err)
	_, err = database.DataPool().Exec(ctx,
		`INSERT INTO billing.products (id, merchant_id, key, display_name, tier_rank, archived) VALUES ($1, $2, 'pro', 'Pro', 1, false)`,
		prodID, mid)
	require.NoError(t, err)
	_, err = database.DataPool().Exec(ctx, `
		INSERT INTO billing.subscriptions (
			id, merchant_id, customer_id, product_id, psp_id, status, rail,
			collection_policy, card_subscription, rail_subscription_id,
			started_at, current_period_ends_at, provider_read_at
		) VALUES ($1, $2, $3, $4, $5, 'active', 'nmi', 'nmi_schedule', true, 'nmi-sub-overdue', $6, $7, $6)
	`, subID, mid, custID, prodID, pspID, now.Add(-32*24*time.Hour), periodEnd)
	require.NoError(t, err)

	clk := clockwork.NewFakeClockAt(now)
	w := &DunningWorker{
		DB:        database,
		Clock:     clk,
		Lifecycle: subscriptions.NewSubscriptionLifecycleService(database, nil, nil, nil, nil, clk),
		Log:       logger,
	}

	require.NoError(t, w.overdueRenewalsForMerchant(ctx, mid, overdueCutoffs{
		nmi:   now.Add(-24 * time.Hour),
		other: now.Add(-24 * time.Hour),
	}))

	// Overdue renewals only queues read-only verification (psp_reads with 'unverified')
	// and must not skip readonly merchants.
	var reasons []string
	err = database.DataPool().QueryRow(ctx,
		`SELECT reasons FROM billing.psp_reads WHERE merchant_id = $1 AND subscription_id = $2`,
		mid, subID).Scan(&reasons)
	require.NoError(t, err, "overdue renewals must queue read-only verification for readonly merchant")
	require.Contains(t, reasons, "unverified")
}
