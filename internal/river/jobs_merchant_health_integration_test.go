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
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/migrate"
)

func TestObserveStillBillingSurfacesDuplicateSubscriptionsWhenReadOnlyPG(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("OPENRAILS_CRITICAL_DSN"))
	if dsn == "" {
		t.Skip("OPENRAILS_CRITICAL_DSN is not set")
	}
	ctx := t.Context()
	rawPool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(rawPool.Close)

	schema := "river_dup_ro_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	require.NoError(t, migrate.Apply(ctx, rawPool, migrate.Options{Schema: schema, RiverSchema: schema, Logger: logger}))
	t.Cleanup(func() {
		_, _ = rawPool.Exec(context.Background(), fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", pgx.Identifier{schema}.Sanitize()))
	})

	database, err := db.NewWithPGXPool(logger, rawPool, schema)
	require.NoError(t, err)

	now := time.Date(2026, 12, 13, 1, 0, 0, 0, time.UTC)
	mid := uuid.New()
	pspID := uuid.New()
	custID := uuid.New()
	prodID := uuid.New()
	priceID := uuid.New()

	// Merchant in readonly posture with two active duplicate subscriptions and
	// zero provider_schedules rows (not matched by ListDriftObserveMerchants).
	_, err = rawPool.Exec(ctx, `INSERT INTO `+schema+`.merchants (id, slug, status, writes) VALUES ($1, $2, 'active', 'readonly')`, mid, "ro-"+uuid.NewString()[:8])
	require.NoError(t, err)
	_, err = rawPool.Exec(ctx, `INSERT INTO `+schema+`.psps (merchant_id, id, key, rail, environment, account_id) VALUES ($1, $2, 'nmi-1', 'nmi', 'test', 'gw-1')`, mid, pspID)
	require.NoError(t, err)
	_, err = rawPool.Exec(ctx, `INSERT INTO `+schema+`.customers (merchant_id, id) VALUES ($1, $2)`, mid, custID)
	require.NoError(t, err)
	_, err = rawPool.Exec(ctx, `INSERT INTO `+schema+`.products (merchant_id, id, key, display_name, tier_rank, archived) VALUES ($1, $2, 'vip', 'VIP', 0, false)`, mid, prodID)
	require.NoError(t, err)
	_, err = rawPool.Exec(ctx, `
		INSERT INTO `+schema+`.prices (merchant_id, id, key, revision, edits, public_id, product_id, kind, archived, provider_owned, amount, currency, billing_interval_hours, access_duration_hours, provider_access_default, created_at, updated_at)
		VALUES ($1, $2, 'm1', 1, 0, 'vip_m', $3, 'fixed', false, false, 10000000, 'USD', 720, 720, false, $4, $4)
	`, mid, priceID, prodID, now)
	require.NoError(t, err)

	sub1, sub2 := uuid.New(), uuid.New()
	_, err = rawPool.Exec(ctx, `
		INSERT INTO `+schema+`.subscriptions (merchant_id, id, customer_id, product_id, price_id, psp_id, rail, collection_policy, card_subscription, rail_subscription_id, status, started_at, current_period_starts_at, current_period_ends_at, provider_read_at)
		VALUES
		  ($1, $2, $3, $4, $5, $6, 'nmi', 'nmi_schedule', true, 'sched-ro-1', 'active', $7, $7, $8, $9),
		  ($1, $10, $3, $4, $5, $6, 'nmi', 'nmi_schedule', true, 'sched-ro-2', 'active', $11, $11, $8, $9)
	`, mid, sub1, custID, prodID, priceID, pspID, now.Add(-20*24*time.Hour), now.Add(10*24*time.Hour), now, sub2, now.Add(-5*24*time.Hour))
	require.NoError(t, err)

	err = observeStillBilling(ctx, database, clockwork.NewFakeClockAt(now))
	require.NoError(t, err)

	var openCount, itemCount int
	require.NoError(t, rawPool.QueryRow(ctx, `
		SELECT count(*) FROM `+schema+`.incidents
		WHERE merchant_id = $1 AND type = $2 AND subject = 'subscription' AND state = 'open'
	`, mid, incidents.DriftDuplicateBilling).Scan(&openCount))
	require.NoError(t, rawPool.QueryRow(ctx, `
		SELECT count(*) FROM `+schema+`.incident_items ii
		JOIN `+schema+`.incidents i ON i.id = ii.incident_id
		WHERE i.merchant_id = $1 AND i.type = $2 AND i.subject = 'subscription' AND ii.cleared_at IS NULL
	`, mid, incidents.DriftDuplicateBilling).Scan(&itemCount))
	require.Equal(t, 1, openCount)
	require.Equal(t, 1, itemCount)
}
