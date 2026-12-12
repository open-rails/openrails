//go:build integration

package manage

import (
	"context"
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
	catalogwire "github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/migrate"
	"github.com/open-rails/openrails/internal/modules/catalog"
)

func TestPriceSubscribersRollupIncludesArchivedAndNormalizesMRR(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("OPENRAILS_CRITICAL_DSN"))
	if dsn == "" {
		t.Skip("OPENRAILS_CRITICAL_DSN is not set")
	}
	ctx := t.Context()
	rawPool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(rawPool.Close)

	schema := "svc_pstats_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:18]
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	require.NoError(t, migrate.Apply(ctx, rawPool, migrate.Options{Schema: schema, Logger: logger}))
	t.Cleanup(func() {
		_, _ = rawPool.Exec(context.Background(), "DROP SCHEMA IF EXISTS "+pgx.Identifier{schema}.Sanitize()+" CASCADE")
	})

	dbConn, err := db.NewWithPGXPool(logger, rawPool, schema)
	require.NoError(t, err)

	merchantID := uuid.New()
	pspID := uuid.New()
	productID := uuid.New()
	archivedLegacyID := uuid.New()
	currentMonthlyID := uuid.New()
	annualID := uuid.New()
	oneTimeID := uuid.New()
	now := time.Now().UTC()

	pool := dbConn.DataPool()
	_, err = pool.Exec(ctx, `INSERT INTO billing.merchants (id, slug, status, environment, catalog_source) VALUES ($1, $2, 'active', 'test', 'dashboard')`, merchantID, "m-"+merchantID.String()[:8])
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `INSERT INTO billing.psps (merchant_id, id, key, rail, environment, account_id) VALUES ($1, $2, 'mobius', 'nmi', 'test', 'acct1')`, merchantID, pspID)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `INSERT INTO billing.products (merchant_id, id, key, display_name, tier_rank, archived, revision) VALUES ($1, $2, 'pro', 'Pro', 1, false, 1)`, merchantID, productID)
	require.NoError(t, err)

	// 1. Archived grandfathered $19/mo (720h) price.
	_, err = pool.Exec(ctx, `INSERT INTO billing.prices (id, merchant_id, product_id, archived, amount, currency, billing_interval_hours, key, provider_owned, provider_access_default, revision, public_id, kind, edits) VALUES ($1, $2, $3, true, 19000000, 'USD', 720, 'monthly', false, false, 0, 'pro:monthly:v1', 'fixed', 0)`, archivedLegacyID, merchantID, productID)
	require.NoError(t, err)
	// 2. Current live $23/mo (1 calendar month) price.
	_, err = pool.Exec(ctx, `INSERT INTO billing.prices (id, merchant_id, product_id, archived, amount, currency, billing_interval_months, key, provider_owned, provider_access_default, revision, public_id, kind, edits) VALUES ($1, $2, $3, false, 23000000, 'USD', 1, 'monthly', false, false, 1, 'pro:monthly:v2', 'fixed', 0)`, currentMonthlyID, merchantID, productID)
	require.NoError(t, err)
	// 3. Annual $120/yr (12 calendar months -> $10/mo per seat) price.
	_, err = pool.Exec(ctx, `INSERT INTO billing.prices (id, merchant_id, product_id, archived, amount, currency, billing_interval_months, key, provider_owned, provider_access_default, revision, public_id, kind, edits) VALUES ($1, $2, $3, false, 120000000, 'USD', 12, 'annual', false, false, 0, 'pro:annual:v1', 'fixed', 0)`, annualID, merchantID, productID)
	require.NoError(t, err)
	// 4. One-time $50 price (no recurring MRR).
	_, err = pool.Exec(ctx, `INSERT INTO billing.prices (id, merchant_id, product_id, archived, amount, currency, key, provider_owned, provider_access_default, revision, public_id, kind, edits) VALUES ($1, $2, $3, false, 50000000, 'USD', 'lifetime', false, false, 0, 'pro:lifetime:v1', 'fixed', 0)`, oneTimeID, merchantID, productID)
	require.NoError(t, err)

	insertSub := func(priceID uuid.UUID, status string, qty *int, deleted bool) {
		custID := uuid.New()
		_, err := pool.Exec(ctx, `INSERT INTO billing.customers (merchant_id, id) VALUES ($1, $2)`, merchantID, custID)
		require.NoError(t, err)
		var deletedAt, endedAt *time.Time
		var cancelType *string
		if deleted {
			deletedAt = &now
		}
		if status == "ended" {
			endedAt = &now
			ct := "user"
			cancelType = &ct
		}
		periodEnd := now.Add(24 * time.Hour)
		_, err = pool.Exec(ctx, `INSERT INTO billing.subscriptions (merchant_id, id, customer_id, product_id, price_id, psp_id, rail, collection_policy, card_subscription, status, quantity, current_period_ends_at, ended_at, cancel_type, deleted_at, provider_access_default_snapshot) VALUES ($1, $2, $3, $4, $5, $6, 'nmi', 'engine', true, $7, $8, $9, $10, $11, $12, false)`,
			merchantID, uuid.New(), custID, productID, priceID, pspID, status, qty, periodEnd, endedAt, cancelType, deletedAt)
		require.NoError(t, err)
	}

	// Archived $19/mo: 2 active + 1 past_due + 1 ended (ignored) + 1 deleted active (ignored) => 2 active, 1 past_due, $57 MRR.
	insertSub(archivedLegacyID, "active", nil, false)
	insertSub(archivedLegacyID, "active", nil, false)
	insertSub(archivedLegacyID, "past_due", nil, false)
	insertSub(archivedLegacyID, "ended", nil, false)
	insertSub(archivedLegacyID, "active", nil, true)

	// Current $23/mo: 1 active (qty=2) => 1 active, 0 past_due, $46 MRR.
	qty2 := 2
	insertSub(currentMonthlyID, "active", &qty2, false)

	// Annual $120/yr: 1 active + 1 past_due => 1 active, 1 past_due, $20 MRR.
	insertSub(annualID, "active", nil, false)
	insertSub(annualID, "past_due", nil, false)

	svc := New(logger, Deps{
		DB:             dbConn,
		ProductService: catalog.NewProductService(dbConn),
		PriceService:   catalog.NewPriceService(dbConn),
	})
	mctx := merchant.WithID(ctx, billing.MerchantID(merchantID))

	// ListPrices must include archived prices and hydrate subscriber counts & MRR for all of them.
	page, err := svc.ListPrices(mctx, billing.PriceListParams{})
	require.NoError(t, err)
	byID := make(map[billing.PriceID]billing.Price, len(page.Items))
	for _, p := range page.Items {
		byID[p.ID] = p
	}

	legacy := byID[billing.PriceID("pro:monthly:v1")]
	require.True(t, legacy.Archived)
	require.NotNil(t, legacy.Subscribers)
	require.Equal(t, int64(2), legacy.Subscribers.Active)
	require.Equal(t, int64(1), legacy.Subscribers.PastDue)
	require.NotNil(t, legacy.Subscribers.MRR)
	require.Equal(t, catalogwire.Decimal("57"), *legacy.Subscribers.MRR)

	current := byID[billing.PriceID("pro:monthly:v2")]
	require.NotNil(t, current.Subscribers)
	require.Equal(t, int64(1), current.Subscribers.Active)
	require.Equal(t, int64(0), current.Subscribers.PastDue)
	require.NotNil(t, current.Subscribers.MRR)
	require.Equal(t, catalogwire.Decimal("46"), *current.Subscribers.MRR)

	annual := byID[billing.PriceID("pro:annual:v1")]
	require.NotNil(t, annual.Subscribers)
	require.Equal(t, int64(1), annual.Subscribers.Active)
	require.Equal(t, int64(1), annual.Subscribers.PastDue)
	require.NotNil(t, annual.Subscribers.MRR)
	require.Equal(t, catalogwire.Decimal("20"), *annual.Subscribers.MRR)

	oneTime := byID[billing.PriceID("pro:lifetime:v1")]
	require.NotNil(t, oneTime.Subscribers)
	require.Equal(t, int64(0), oneTime.Subscribers.Active)
	require.Equal(t, int64(0), oneTime.Subscribers.PastDue)
	require.Nil(t, oneTime.Subscribers.MRR)

	// GetPrice on the archived legacy price must return the exact same summary.
	detail, err := svc.GetPrice(mctx, billing.PriceID("pro:monthly:v1"))
	require.NoError(t, err)
	require.NotNil(t, detail.Subscribers)
	require.Equal(t, int64(2), detail.Subscribers.Active)
	require.Equal(t, int64(1), detail.Subscribers.PastDue)
	require.NotNil(t, detail.Subscribers.MRR)
	require.Equal(t, catalogwire.Decimal("57"), *detail.Subscribers.MRR)

	// Distinct customer counting & live-PSP test exclusion:
	// 1) A single customer holding 2 active subscriptions on the same price counts
	//    as 1 distinct active subscriber while summing both subscriptions' MRR.
	// 2) Once a live PSP exists on the merchant, subscriptions on the test PSP are
	//    excluded from both subscriber counts and MRR.
	livePSPID := uuid.New()
	_, err = pool.Exec(ctx, `INSERT INTO billing.psps (merchant_id, id, key, rail, environment, account_id) VALUES ($1, $2, 'mobius-live', 'nmi', 'live', 'acct-live')`, merchantID, livePSPID)
	require.NoError(t, err)
	dupCustID := uuid.New()
	_, err = pool.Exec(ctx, `INSERT INTO billing.customers (merchant_id, id) VALUES ($1, $2)`, merchantID, dupCustID)
	require.NoError(t, err)
	periodEnd := now.Add(24 * time.Hour)
	for range 2 {
		_, err = pool.Exec(ctx, `INSERT INTO billing.subscriptions (merchant_id, id, customer_id, product_id, price_id, psp_id, rail, collection_policy, card_subscription, status, current_period_ends_at, provider_access_default_snapshot) VALUES ($1, $2, $3, $4, $5, $6, 'nmi', 'nmi_schedule', true, 'active', $7, false)`,
			merchantID, uuid.New(), dupCustID, productID, currentMonthlyID, livePSPID, periodEnd)
		require.NoError(t, err)
	}

	pageLive, err := svc.ListPrices(mctx, billing.PriceListParams{})
	require.NoError(t, err)
	byIDLive := make(map[billing.PriceID]billing.Price, len(pageLive.Items))
	for _, p := range pageLive.Items {
		byIDLive[p.ID] = p
	}
	// Legacy price only had test-PSP subs -> excluded once live PSP exists.
	require.Equal(t, int64(0), byIDLive[billing.PriceID("pro:monthly:v1")].Subscribers.Active)
	require.Equal(t, int64(0), byIDLive[billing.PriceID("pro:monthly:v1")].Subscribers.PastDue)
	require.Equal(t, catalogwire.Decimal("0"), *byIDLive[billing.PriceID("pro:monthly:v1")].Subscribers.MRR)
	// Current price has 1 distinct live customer with 2 active $23 subs -> Active=1, MRR=$46 (test-PSP sub excluded).
	require.Equal(t, int64(1), byIDLive[billing.PriceID("pro:monthly:v2")].Subscribers.Active)
	require.Equal(t, int64(0), byIDLive[billing.PriceID("pro:monthly:v2")].Subscribers.PastDue)
	require.Equal(t, catalogwire.Decimal("46"), *byIDLive[billing.PriceID("pro:monthly:v2")].Subscribers.MRR)
}
