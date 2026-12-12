//go:build integration

package converge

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

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/migrate"
)

func TestConDuplicateSubscriptionsActiveWinnerAndMultiItemPG(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("OPENRAILS_CRITICAL_DSN"))
	if dsn == "" {
		t.Skip("OPENRAILS_CRITICAL_DSN is not set")
	}
	ctx := t.Context()
	rawPool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(rawPool.Close)

	schema := "auditb_condup_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	require.NoError(t, migrate.Apply(ctx, rawPool, migrate.Options{Schema: schema, RiverSchema: schema, Logger: logger}))
	t.Cleanup(func() {
		_, _ = rawPool.Exec(context.Background(), fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", pgx.Identifier{schema}.Sanitize()))
	})

	database, err := db.NewWithPGXPool(logger, rawPool, schema)
	require.NoError(t, err)

	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	mid := uuid.New()
	pspID := uuid.New()
	custID := uuid.New()
	prodPrimary := uuid.New()
	prodAddon := uuid.New()
	pricePrimary := uuid.New()
	priceAddon := uuid.New()

	_, err = rawPool.Exec(ctx, `INSERT INTO `+schema+`.merchants (id, slug, status) VALUES ($1, $2, 'active')`, mid, "m-"+uuid.NewString()[:8])
	require.NoError(t, err)
	_, err = rawPool.Exec(ctx, `INSERT INTO `+schema+`.psps (merchant_id, id, key, rail, environment, account_id) VALUES ($1, $2, 'nmi-1', 'nmi', 'test', 'gw-1')`, mid, pspID)
	require.NoError(t, err)
	_, err = rawPool.Exec(ctx, `INSERT INTO `+schema+`.customers (merchant_id, id) VALUES ($1, $2)`, mid, custID)
	require.NoError(t, err)
	_, err = rawPool.Exec(ctx, `INSERT INTO `+schema+`.products (merchant_id, id, key, display_name, tier_rank, archived) VALUES ($1, $2, 'base', 'Base', 0, false), ($1, $3, 'addon', 'Addon', 0, false)`, mid, prodPrimary, prodAddon)
	require.NoError(t, err)
	_, err = rawPool.Exec(ctx, `
		INSERT INTO `+schema+`.prices (merchant_id, id, key, revision, edits, public_id, product_id, kind, archived, provider_owned, amount, currency, billing_interval_hours, access_duration_hours, provider_access_default, created_at, updated_at)
		VALUES
		  ($1, $2, 'm1', 1, 0, 'base_m', $3, 'fixed', false, false, 10000000, 'USD', 720, 720, false, $5, $5),
		  ($1, $4, 'm2', 1, 0, 'addon_m', $6, 'fixed', false, false, 5000000, 'USD', 720, 720, false, $5, $5)
	`, mid, pricePrimary, prodPrimary, priceAddon, now, prodAddon)
	require.NoError(t, err)

	// B8: older past_due subscription vs newer active subscription for the same product.
	olderPastDueID := uuid.New()
	newerActiveID := uuid.New()
	_, err = rawPool.Exec(ctx, `
		INSERT INTO `+schema+`.subscriptions (merchant_id, id, customer_id, product_id, price_id, psp_id, rail, collection_policy, card_subscription, rail_subscription_id, status, started_at, current_period_starts_at, current_period_ends_at, provider_read_at)
		VALUES
		  ($1, $2, $3, $4, $5, $6, 'nmi', 'nmi_schedule', true, 'sched-old-pd', 'past_due', $7, $7, $8, $9),
		  ($1, $10, $3, $4, $5, $6, 'nmi', 'nmi_schedule', true, 'sched-new-act', 'active', $11, $11, $12, $9)
	`, mid, olderPastDueID, custID, prodPrimary, pricePrimary, pspID,
		now.Add(-45*24*time.Hour), now.Add(-15*24*time.Hour), now,
		newerActiveID, now.Add(-10*24*time.Hour), now.Add(20*24*time.Hour))
	require.NoError(t, err)

	q := database.Gen(ctx)
	rows, err := q.ConDuplicateSubscriptions(ctx, gen.ConDuplicateSubscriptionsParams{
		MerchantID: mid,
		CustomerID: &custID,
		RowLimit:   50,
	})
	require.NoError(t, err)
	require.Len(t, rows, 2)
	require.Equal(t, newerActiveID, rows[0].ID, "B8: healthy active subscription must sort ahead of older past_due subscription")
	require.Equal(t, olderPastDueID, rows[1].ID)

	findings, err := duplicateSubscriptionFindings(ctx, q, mid, rows, now)
	require.NoError(t, err)
	require.Len(t, findings, 1)
	kept := findings[0].Evidence["kept"].(map[string]any)
	dup := findings[0].Evidence["duplicate"].(map[string]any)
	require.Contains(t, kept["subscription_id"], newerActiveID.String(), "active sub must be kept")
	require.Contains(t, dup["subscription_id"], olderPastDueID.String(), "past_due sub must be the duplicate loser")

	// B3: multi-item subscription covering prodAddon as a live subscription_item
	// alongside another live subscription whose primary product is prodAddon.
	cust2 := uuid.New()
	_, err = rawPool.Exec(ctx, `INSERT INTO `+schema+`.customers (merchant_id, id) VALUES ($1, $2)`, mid, cust2)
	require.NoError(t, err)
	multiSubID := uuid.New()
	soloAddonSubID := uuid.New()
	_, err = rawPool.Exec(ctx, `
		INSERT INTO `+schema+`.subscriptions (merchant_id, id, customer_id, product_id, price_id, psp_id, rail, collection_policy, card_subscription, rail_subscription_id, status, started_at, current_period_starts_at, current_period_ends_at, provider_read_at)
		VALUES
		  ($1, $2, $3, $4, $5, $6, 'nmi', 'engine', true, NULL, 'active', $7, $7, $8, $9),
		  ($1, $10, $3, $11, $12, $6, 'nmi', 'nmi_schedule', true, 'sched-addon', 'active', $13, $13, $8, $9)
	`, mid, multiSubID, cust2, prodPrimary, pricePrimary, pspID, now.Add(-20*24*time.Hour), now.Add(10*24*time.Hour), now,
		soloAddonSubID, prodAddon, priceAddon, now.Add(-5*24*time.Hour))
	require.NoError(t, err)
	// Add prodAddon as a non-primary live subscription_item on multiSubID (primary item is auto-created by trigger or inserted).
	_, err = rawPool.Exec(ctx, `
		INSERT INTO `+schema+`.subscription_items (merchant_id, id, subscription_id, customer_id, position, is_primary, product_id, price_id, subscription_live_engine, created_at, updated_at)
		VALUES ($1, $2, $3, $4, 1, false, $5, $6, true, $7, $7)
	`, mid, uuid.New(), multiSubID, cust2, prodAddon, priceAddon, now)
	require.NoError(t, err)

	rows2, err := q.ConDuplicateSubscriptions(ctx, gen.ConDuplicateSubscriptionsParams{
		MerchantID: mid,
		CustomerID: &cust2,
		RowLimit:   50,
	})
	require.NoError(t, err)
	require.Len(t, rows2, 2, "B3: ConDuplicateSubscriptions must detect duplicate overlapping via billing.subscription_items")
	findings2, err := duplicateSubscriptionFindings(ctx, q, mid, rows2, now)
	require.NoError(t, err)
	require.Len(t, findings2, 1)
}
