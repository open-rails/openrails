//go:build integration

package migrate

import (
	"context"
	"io"
	"io/fs"
	"log/slog"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	postgresmigrations "github.com/open-rails/openrails/internal/migrate/postgres"
)

func TestMigration0002CCBillAccountConsolidation(t *testing.T) {
	adminDSN := strings.TrimSpace(os.Getenv("OPENRAILS_E2E_DSN"))
	if adminDSN == "" {
		adminDSN = strings.TrimSpace(os.Getenv("OPENRAILS_CRITICAL_DSN"))
	}
	if adminDSN == "" {
		t.Skip("OPENRAILS_E2E_DSN and OPENRAILS_CRITICAL_DSN are not set")
	}

	newDB := func(t *testing.T, prefix string) *pgxpool.Pool {
		t.Helper()
		ctx := t.Context()
		adminConn, err := pgx.Connect(ctx, adminDSN)
		require.NoError(t, err)
		t.Cleanup(func() { _ = adminConn.Close(context.Background()) })

		dbName := prefix + "_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
		quotedDB := pgx.Identifier{dbName}.Sanitize()
		_, err = adminConn.Exec(ctx, "CREATE DATABASE "+quotedDB)
		require.NoError(t, err)
		t.Cleanup(func() {
			_, err := adminConn.Exec(context.Background(), "DROP DATABASE IF EXISTS "+quotedDB+" WITH (FORCE)")
			require.NoError(t, err)
		})

		targetURL, err := url.Parse(adminDSN)
		require.NoError(t, err)
		targetURL.Path = "/" + dbName

		pool, err := pgxpool.New(ctx, targetURL.String())
		require.NoError(t, err)
		t.Cleanup(pool.Close)
		return pool
	}

	raw0001, err := fs.ReadFile(postgresmigrations.FS, "0001_schema.up.sql")
	require.NoError(t, err)
	raw0002, err := fs.ReadFile(postgresmigrations.FS, "0002_ccbill_account_consolidation.up.sql")
	require.NoError(t, err)

	t.Run("merges_multi_subaccount_psps_and_backfills_rail_state", func(t *testing.T) {
		ctx := t.Context()
		pool := newDB(t, "openrails_mig0002_merge")

		_, err := pool.Exec(ctx, string(raw0001))
		require.NoError(t, err)

		merchantID := uuid.New()
		_, err = pool.Exec(ctx,
			"INSERT INTO billing.merchants (id, slug, status) VALUES ($1, $2, 'active')",
			merchantID, "m0002-"+merchantID.String()[:8],
		)
		require.NoError(t, err)

		customerID := uuid.New()
		_, err = pool.Exec(ctx,
			"INSERT INTO billing.customers (merchant_id, id) VALUES ($1, $2)",
			merchantID, customerID,
		)
		require.NoError(t, err)

		productID := uuid.New()
		_, err = pool.Exec(ctx,
			"INSERT INTO billing.products (id, merchant_id, key, display_name, tier_rank, archived, revision) VALUES ($1, $2, 'pro', 'Pro', 1, false, 1)",
			productID, merchantID,
		)
		require.NoError(t, err)

		psp0 := uuid.New()
		psp1 := uuid.New()
		t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		t1 := t0.Add(time.Hour)
		_, err = pool.Exec(ctx,
			`INSERT INTO billing.psps (id, merchant_id, key, rail, environment, account_id, created_at)
			 VALUES ($1, $3, 'ccbill-main', 'ccbill', 'live', '945280-0000', $4),
			        ($2, $3, 'ccbill-alt', 'ccbill', 'live', '945280-0001', $5)`,
			psp0, psp1, merchantID, t0, t1,
		)
		require.NoError(t, err)

		// Provider-owned price on loser PSP (with provider_snapshot.psp_id) and binding.
		priceID := uuid.New()
		_, err = pool.Exec(ctx,
			`INSERT INTO billing.prices (id, merchant_id, product_id, kind, amount, currency, archived, key, revision, public_id, provider_owned, provider_psp_id, provider_snapshot, edits)
			 VALUES ($1, $2, $3, 'fixed', 9990000, 'USD', false, 'monthly', 1, 'pro:monthly:v1', true, $4, jsonb_build_object('psp_id', $5::text), 0)`,
			priceID, merchantID, productID, psp1, psp1.String(),
		)
		require.NoError(t, err)

		_, err = pool.Exec(ctx,
			`INSERT INTO billing.price_psp_bindings (merchant_id, price_id, psp_id, rail, flex_id, configuration)
			 VALUES ($1, $2, $3, 'ccbill', 'flex-1', '{}'::jsonb)`,
			merchantID, priceID, psp1,
		)
		require.NoError(t, err)

		// Subscriptions on both subaccounts.
		sub0 := uuid.New()
		sub1 := uuid.New()
		_, err = pool.Exec(ctx,
			`INSERT INTO billing.subscriptions (id, merchant_id, customer_id, product_id, status, rail, collection_policy, card_subscription, rail_subscription_id, psp_id)
			 VALUES ($1, $3, $4, $5, 'active', 'ccbill', 'provider', false, 'sub-0000', $6),
			        ($2, $3, $4, $5, 'active', 'ccbill', 'provider', false, 'sub-0001', $7)`,
			sub0, sub1, merchantID, customerID, productID, psp0, psp1,
		)
		require.NoError(t, err)

		// Operational tables: webhook_events, watermarks, sync_state, mrr_rollup_hourly.
		_, err = pool.Exec(ctx,
			`INSERT INTO billing.webhook_events (merchant_id, psp_id, op, event_id)
			 VALUES ($1, $2, 'webhook.ccbill.NewSaleSuccess', 'evt-shared'),
			        ($1, $3, 'webhook.ccbill.NewSaleSuccess', 'evt-shared'),
			        ($1, $3, 'webhook.ccbill.RenewalSuccess', 'evt-loser-only')`,
			merchantID, psp0, psp1,
		)
		require.NoError(t, err)

		_, err = pool.Exec(ctx,
			`INSERT INTO billing.psp_refresh_watermarks (merchant_id, psp_id, event_domain, watermark_at)
			 VALUES ($1, $2, 'events', $4),
			        ($1, $3, 'events', $5)`,
			merchantID, psp0, psp1, t1, t0,
		)
		require.NoError(t, err)

		_, err = pool.Exec(ctx,
			`INSERT INTO billing.mrr_rollup_hourly (merchant_id, currency, product_id, psp_id, bucket_at, mrr_delta, new_mrr)
			 VALUES ($1, 'USD', $2, $3, $5, 1000, 1000),
			        ($1, 'USD', $2, $4, $5, 2500, 2500)`,
			merchantID, productID, psp0, psp1, t0,
		)
		require.NoError(t, err)

		// Apply 0002 in place.
		_, err = pool.Exec(ctx, string(raw0002))
		require.NoError(t, err)

		// Exactly one CCBill PSP remains with stripped account_id.
		var pspCount int
		var survivingID uuid.UUID
		var survivingAccount string
		require.NoError(t, pool.QueryRow(ctx,
			"SELECT count(*), min(id::text)::uuid, min(account_id) FROM billing.psps WHERE merchant_id = $1 AND rail = 'ccbill'",
			merchantID,
		).Scan(&pspCount, &survivingID, &survivingAccount))
		require.Equal(t, 1, pspCount)
		require.Equal(t, psp0, survivingID)
		require.Equal(t, "945280", survivingAccount)

		// Both subscriptions point at psp0 and carry their original subaccounts in rail_state.
		var sub0PSP, sub1PSP uuid.UUID
		var sub0Subacc, sub1Subacc string
		require.NoError(t, pool.QueryRow(ctx,
			"SELECT psp_id, rail_state ->> 'client_subacc' FROM billing.subscriptions WHERE merchant_id = $1 AND id = $2",
			merchantID, sub0,
		).Scan(&sub0PSP, &sub0Subacc))
		require.Equal(t, psp0, sub0PSP)
		require.Equal(t, "0000", sub0Subacc)

		require.NoError(t, pool.QueryRow(ctx,
			"SELECT psp_id, rail_state ->> 'client_subacc' FROM billing.subscriptions WHERE merchant_id = $1 AND id = $2",
			merchantID, sub1,
		).Scan(&sub1PSP, &sub1Subacc))
		require.Equal(t, psp0, sub1PSP)
		require.Equal(t, "0001", sub1Subacc)

		// Price and binding reparented, binding stamped with client_subacc, immutability trigger re-enabled.
		var pricePSP uuid.UUID
		var snapshotPSP string
		require.NoError(t, pool.QueryRow(ctx,
			"SELECT provider_psp_id, provider_snapshot ->> 'psp_id' FROM billing.prices WHERE merchant_id = $1 AND id = $2",
			merchantID, priceID,
		).Scan(&pricePSP, &snapshotPSP))
		require.Equal(t, psp0, pricePSP)
		require.Equal(t, psp0.String(), snapshotPSP)

		var bindingPSP uuid.UUID
		var bindingSubacc string
		require.NoError(t, pool.QueryRow(ctx,
			"SELECT psp_id, configuration ->> 'client_subacc' FROM billing.price_psp_bindings WHERE merchant_id = $1 AND price_id = $2",
			merchantID, priceID,
		).Scan(&bindingPSP, &bindingSubacc))
		require.Equal(t, psp0, bindingPSP)
		require.Equal(t, "0001", bindingSubacc)

		// Immutability trigger on prices must be active again.
		_, err = pool.Exec(ctx, "UPDATE billing.prices SET amount = 1 WHERE merchant_id = $1 AND id = $2", merchantID, priceID)
		require.Error(t, err)

		// Watermark keeps earliest timestamp across merged PSPs.
		var wm time.Time
		require.NoError(t, pool.QueryRow(ctx,
			"SELECT watermark_at FROM billing.psp_refresh_watermarks WHERE merchant_id = $1 AND psp_id = $2 AND event_domain = 'events'",
			merchantID, psp0,
		).Scan(&wm))
		require.True(t, wm.Equal(t0))

		// MRR rollup summed into winner.
		var mrrDelta int64
		require.NoError(t, pool.QueryRow(ctx,
			"SELECT mrr_delta FROM billing.mrr_rollup_hourly WHERE merchant_id = $1 AND psp_id = $2 AND product_id = $3",
			merchantID, psp0, productID,
		).Scan(&mrrDelta))
		require.Equal(t, int64(3500), mrrDelta)

		// Check constraint refuses hyphenated CCBill account_id going forward.
		_, err = pool.Exec(ctx,
			"INSERT INTO billing.psps (merchant_id, key, rail, environment, account_id) VALUES ($1, 'bad', 'ccbill', 'live', '999999-0000')",
			merchantID,
		)
		require.Error(t, err)
	})

	t.Run("refuses_cross_merchant_collision", func(t *testing.T) {
		ctx := t.Context()
		pool := newDB(t, "openrails_mig0002_collide")

		_, err := pool.Exec(ctx, string(raw0001))
		require.NoError(t, err)

		m1, m2 := uuid.New(), uuid.New()
		_, err = pool.Exec(ctx,
			"INSERT INTO billing.merchants (id, slug, status) VALUES ($1, 'm1', 'active'), ($2, 'm2', 'active')",
			m1, m2,
		)
		require.NoError(t, err)
		_, err = pool.Exec(ctx,
			`INSERT INTO billing.psps (merchant_id, key, rail, environment, account_id)
			 VALUES ($1, 'cc1', 'ccbill', 'live', '945280-0000'),
			        ($2, 'cc2', 'ccbill', 'live', '945280-0001')`,
			m1, m2,
		)
		require.NoError(t, err)

		_, err = pool.Exec(ctx, string(raw0002))
		require.Error(t, err)
		require.Contains(t, err.Error(), "945280")
	})

	t.Run("applies_cleanly_on_fresh_database", func(t *testing.T) {
		ctx := t.Context()
		pool := newDB(t, "openrails_mig0002_fresh")
		logger := slog.New(slog.NewTextHandler(io.Discard, nil))
		require.NoError(t, Apply(ctx, pool, Options{Logger: logger}))
	})
}
