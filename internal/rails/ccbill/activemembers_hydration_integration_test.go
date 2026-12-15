//go:build integration

package ccbill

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

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	ccbillint "github.com/open-rails/openrails/internal/integrations/ccbill"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/merchantdocs"
	"github.com/open-rails/openrails/internal/merchants"
	"github.com/open-rails/openrails/internal/migrate"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
)

func setupCCBillHydrationTestDB(t *testing.T, prefix string) (*db.DB, string) {
	t.Helper()
	dsn := strings.TrimSpace(os.Getenv("OPENRAILS_CRITICAL_DSN"))
	if dsn == "" {
		t.Skip("OPENRAILS_CRITICAL_DSN is not set")
	}
	ctx := t.Context()
	rawPool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(rawPool.Close)

	schema := prefix + "_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	require.NoError(t, migrate.Apply(ctx, rawPool, migrate.Options{Schema: schema, Logger: logger}))
	t.Cleanup(func() {
		_, _ = rawPool.Exec(context.Background(), fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", pgx.Identifier{schema}.Sanitize()))
	})

	database, err := db.NewWithPGXPool(logger, rawPool, schema)
	require.NoError(t, err)
	return database, schema
}

func TestApplyActiveMembers28ColHydratesPriceAndSchedule(t *testing.T) {
	database, _ := setupCCBillHydrationTestDB(t, "ccbill_am28")
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	mid := billing.MerchantID(uuid.New())

	fs := merchantdocs.NewFileSource()
	fs.Put(mid, merchantdocs.Set{
		HasMerchant: true,
		Merchant:    merchantdocs.Doc[merchantdocs.Merchant]{Value: merchantdocs.Merchant{DisplayName: "CCBill 28Col"}},
	})
	cache := merchantdocs.NewCache(logger, fs)
	t.Cleanup(cache.Close)
	merchSvc, err := merchants.NewService(logger, database.DataPool(), cache, &billing.Config{})
	require.NoError(t, err)
	database.SetMerchantConfig(merchSvc)

	pspID := uuid.New()
	prodID := uuid.New()
	priceID := uuid.New()
	custID := uuid.New()
	subID := uuid.New()

	mctx := merchant.WithID(t.Context(), mid)
	require.NoError(t, database.RunInMerchantConn(mctx, func(ctx context.Context) error {
		pool := database.DataPool()
		if _, err := pool.Exec(ctx, `INSERT INTO billing.merchants (id, slug, status) VALUES ($1, $2, 'active')`, mid.UUID(), "ccbill-28-"+uuid.NewString()[:8]); err != nil {
			return err
		}
		if _, err := pool.Exec(ctx, `INSERT INTO billing.psps (merchant_id, id, key, rail, environment, account_id) VALUES ($1, $2, 'ccbill-main', 'ccbill', 'live', '945280')`, mid.UUID(), pspID); err != nil {
			return err
		}
		if _, err := pool.Exec(ctx, `INSERT INTO billing.products (merchant_id, id, key, display_name, tier_rank, archived, entitlements) VALUES ($1, $2, 'pro-usd', 'Pro USD', 1, false, ARRAY['pro:usd'])`, mid.UUID(), prodID); err != nil {
			return err
		}
		if _, err := pool.Exec(ctx, `INSERT INTO billing.prices (merchant_id, id, product_id, key, public_id, kind, provider_owned, provider_psp_id, provider_snapshot, archived, revision, edits, amount, currency, billing_interval_hours, provider_access_default)
			VALUES ($1, $2, $3, 'usd-30d', 'price_am28_usd30', 'fixed', true, $4::uuid, jsonb_build_object('psp_id', $4::uuid::text), false, 1, 0, 23000000, 'USD', 720, true)`,
			mid.UUID(), priceID, prodID, pspID); err != nil {
			return err
		}
		if _, err := pool.Exec(ctx, `INSERT INTO billing.price_psp_bindings (merchant_id, price_id, psp_id, rail, configuration, flex_id, recurring_billing_option_id)
			VALUES ($1, $2, $3, 'ccbill', '{}'::jsonb, 'flex_usd', 'opt_usd')`,
			mid.UUID(), priceID, pspID); err != nil {
			return err
		}
		if _, err := pool.Exec(ctx, `INSERT INTO billing.customers (merchant_id, id) VALUES ($1, $2)`, mid.UUID(), custID); err != nil {
			return err
		}
		_, err := pool.Exec(ctx, `INSERT INTO billing.subscriptions (merchant_id, id, customer_id, product_id, price_id, psp_id, rail, collection_policy, card_subscription, rail_subscription_id, status, started_at, provider_read_at, provider_access_default_snapshot)
			VALUES ($1, $2, $3, $4, NULL, $5, 'ccbill', 'provider', false, '0770001', 'active', NULL, NULL, true)`,
			mid.UUID(), subID, custID, prodID, pspID)
		return err
	}))

	// Parse a real 28-column ACTIVEMEMBERS CSV row carrying recurring price, period, and card type.
	csvRow := `"ACTIVEMEMBERS","945280","0001","0770001","20250601100000","Jane","Doe","janedoe","pw","addr","Town","AZ","85001","US","jane@example.test","","Y","2.95","2","23.00","30","Y","2027-01-05","VISA","RECURRING","","2027-02-04",""` + "\n"
	dl := &ccbillint.DataLinkClient{Log: logger}
	records, err := dl.ProcessCSVData(t.Context(), csvRow)
	require.NoError(t, err)
	require.Len(t, records, 1)
	require.Equal(t, "23.00", records[0].RecurringAmount)
	require.Equal(t, 30, records[0].RecurringPeriodDays)
	require.Equal(t, "VISA", records[0].CardType)

	require.NoError(t, database.RunInMerchantConn(mctx, func(ctx context.Context) error {
		_, err := applyActiveMembers(ctx, database, mid.UUID(), pspID, records, nil, now)
		return err
	}))

	require.NoError(t, database.RunInMerchantConn(mctx, func(ctx context.Context) error {
		q := database.Gen(ctx)
		sub, err := q.GetSubscriptionByID(ctx, gen.GetSubscriptionByIDParams{MerchantID: mid.UUID(), ID: subID})
		require.NoError(t, err)
		require.NotNil(t, sub.PriceID, "28-column ACTIVEMEMBERS must bind matching price_id immediately")
		require.Equal(t, priceID, *sub.PriceID)

		wantEnd := ccbillint.DayEnd(time.Date(2027, 1, 5, 0, 0, 0, 0, time.UTC))
		wantStart := wantEnd.Add(-30 * 24 * time.Hour)
		require.NotNil(t, sub.CurrentPeriodEndsAt)
		require.True(t, sub.CurrentPeriodEndsAt.UTC().Equal(wantEnd), "got %s want %s", sub.CurrentPeriodEndsAt.UTC(), wantEnd)
		require.NotNil(t, sub.CurrentPeriodStartsAt)
		require.True(t, sub.CurrentPeriodStartsAt.UTC().Equal(wantStart), "got %s want %s", sub.CurrentPeriodStartsAt.UTC(), wantStart)

		ps, err := q.GetProviderSchedule(ctx, gen.GetProviderScheduleParams{
			MerchantID:         mid.UUID(),
			PspID:              pspID,
			Rail:               "ccbill",
			RailSubscriptionID: "0770001",
		})
		require.NoError(t, err)
		require.NotNil(t, ps.RawAmount)
		require.Equal(t, "23.00", *ps.RawAmount)
		require.NotNil(t, ps.Amount)
		require.Equal(t, int64(23000000), *ps.Amount)
		require.NotNil(t, ps.Currency)
		require.Equal(t, "USD", *ps.Currency)
		require.NotNil(t, ps.IntervalDays)
		require.Equal(t, int32(30), *ps.IntervalDays)
		return nil
	}))
}

func TestBoundCCBillSchedulePeriodZeroNowFabricationAndCascadingIntervals(t *testing.T) {
	database, _ := setupCCBillHydrationTestDB(t, "ccbill_bound")
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	mid := billing.MerchantID(uuid.New())

	fs := merchantdocs.NewFileSource()
	fs.Put(mid, merchantdocs.Set{
		HasMerchant: true,
		Merchant:    merchantdocs.Doc[merchantdocs.Merchant]{Value: merchantdocs.Merchant{DisplayName: "CCBill Bound"}},
	})
	cache := merchantdocs.NewCache(logger, fs)
	t.Cleanup(cache.Close)
	merchSvc, err := merchants.NewService(logger, database.DataPool(), cache, &billing.Config{})
	require.NoError(t, err)
	database.SetMerchantConfig(merchSvc)

	pspID := uuid.New()
	prodID := uuid.New()
	priceMonthlyID := uuid.New()
	custUnknown, custMonthly, custPSDays, custPSMonths := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	subUnknown, subMonthly, subPSDays, subPSMonths := uuid.New(), uuid.New(), uuid.New(), uuid.New()

	nextEnd := time.Date(2027, 1, 5, 23, 59, 59, 0, time.UTC)
	ancientStart := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)

	mctx := merchant.WithID(t.Context(), mid)
	require.NoError(t, database.RunInMerchantConn(mctx, func(ctx context.Context) error {
		pool := database.DataPool()
		if _, err := pool.Exec(ctx, `INSERT INTO billing.merchants (id, slug, status) VALUES ($1, $2, 'active')`, mid.UUID(), "ccbill-bnd-"+uuid.NewString()[:8]); err != nil {
			return err
		}
		if _, err := pool.Exec(ctx, `INSERT INTO billing.psps (merchant_id, id, key, rail, environment, account_id) VALUES ($1, $2, 'ccbill-main', 'ccbill', 'live', '945280')`, mid.UUID(), pspID); err != nil {
			return err
		}
		if _, err := pool.Exec(ctx, `INSERT INTO billing.products (merchant_id, id, key, display_name, tier_rank, archived, entitlements) VALUES ($1, $2, 'pro', 'Pro', 1, false, ARRAY['pro'])`, mid.UUID(), prodID); err != nil {
			return err
		}
		// Monthly price (billing_interval_months = 1, billing_interval_hours = NULL).
		if _, err := pool.Exec(ctx, `INSERT INTO billing.prices (merchant_id, id, product_id, key, public_id, kind, provider_owned, provider_psp_id, provider_snapshot, archived, revision, edits, amount, currency, billing_interval_months, provider_access_default)
			VALUES ($1, $2, $3, 'usd-1m', 'price_ccbill_1m', 'fixed', true, $4::uuid, jsonb_build_object('psp_id', $4::uuid::text), false, 1, 0, 23000000, 'USD', 1, true)`,
			mid.UUID(), priceMonthlyID, prodID, pspID); err != nil {
			return err
		}
		for _, cid := range []uuid.UUID{custUnknown, custMonthly, custPSDays, custPSMonths} {
			if _, err := pool.Exec(ctx, `INSERT INTO billing.customers (merchant_id, id) VALUES ($1, $2)`, mid.UUID(), cid); err != nil {
				return err
			}
		}

		// 1. Unknown cadence, no charges, no last_billed_at, ancient started_at (>366d):
		//    MUST leave current_period_starts_at = NULL (never fabricate now) while setting current_period_ends_at!
		if _, err := pool.Exec(ctx, `INSERT INTO billing.subscriptions (merchant_id, id, customer_id, product_id, price_id, psp_id, rail, collection_policy, card_subscription, rail_subscription_id, status, started_at, provider_access_default_snapshot)
			VALUES ($1, $2, $3, $4, NULL, $5, 'ccbill', 'provider', false, '990001', 'active', $6, true)`,
			mid.UUID(), subUnknown, custUnknown, prodID, pspID, ancientStart); err != nil {
			return err
		}
		if _, err := pool.Exec(ctx, `INSERT INTO billing.provider_schedules (merchant_id, psp_id, rail, rail_subscription_id, status, raw_status, next_billing_at, observed_at, observation_source)
			VALUES ($1, $2, 'ccbill', '990001', 'active', 'Y', $3, $4, 'roster')`,
			mid.UUID(), pspID, nextEnd, now); err != nil {
			return err
		}

		// 2. Price with billing_interval_months = 1 (and NULL hours) -> must compute nextEnd - 1 month!
		if _, err := pool.Exec(ctx, `INSERT INTO billing.subscriptions (merchant_id, id, customer_id, product_id, price_id, psp_id, rail, collection_policy, card_subscription, rail_subscription_id, status, started_at, provider_access_default_snapshot)
			VALUES ($1, $2, $3, $4, $5, $6, 'ccbill', 'provider', false, '990002', 'active', $7, true)`,
			mid.UUID(), subMonthly, custMonthly, prodID, priceMonthlyID, pspID, ancientStart); err != nil {
			return err
		}
		if _, err := pool.Exec(ctx, `INSERT INTO billing.provider_schedules (merchant_id, psp_id, rail, rail_subscription_id, status, raw_status, next_billing_at, observed_at, observation_source)
			VALUES ($1, $2, 'ccbill', '990002', 'active', 'Y', $3, $4, 'roster')`,
			mid.UUID(), pspID, nextEnd, now); err != nil {
			return err
		}

		// 3. Unpriced sub whose provider_schedules carries interval_days = 30 -> must fall through to ps.IntervalDays!
		if _, err := pool.Exec(ctx, `INSERT INTO billing.subscriptions (merchant_id, id, customer_id, product_id, price_id, psp_id, rail, collection_policy, card_subscription, rail_subscription_id, status, started_at, provider_access_default_snapshot)
			VALUES ($1, $2, $3, $4, NULL, $5, 'ccbill', 'provider', false, '990003', 'active', $6, true)`,
			mid.UUID(), subPSDays, custPSDays, prodID, pspID, ancientStart); err != nil {
			return err
		}
		if _, err := pool.Exec(ctx, `INSERT INTO billing.provider_schedules (merchant_id, psp_id, rail, rail_subscription_id, status, raw_status, interval_days, next_billing_at, observed_at, observation_source)
			VALUES ($1, $2, 'ccbill', '990003', 'active', 'Y', 30, $3, $4, 'roster')`,
			mid.UUID(), pspID, nextEnd, now); err != nil {
			return err
		}

		// 4. Unpriced sub whose provider_schedules carries interval_months = 1 -> must fall through to ps.IntervalMonths!
		if _, err := pool.Exec(ctx, `INSERT INTO billing.subscriptions (merchant_id, id, customer_id, product_id, price_id, psp_id, rail, collection_policy, card_subscription, rail_subscription_id, status, started_at, provider_access_default_snapshot)
			VALUES ($1, $2, $3, $4, NULL, $5, 'ccbill', 'provider', false, '990004', 'active', $6, true)`,
			mid.UUID(), subPSMonths, custPSMonths, prodID, pspID, ancientStart); err != nil {
			return err
		}
		_, err := pool.Exec(ctx, `INSERT INTO billing.provider_schedules (merchant_id, psp_id, rail, rail_subscription_id, status, raw_status, interval_months, next_billing_at, observed_at, observation_source)
			VALUES ($1, $2, 'ccbill', '990004', 'active', 'Y', 1, $3, $4, 'roster')`,
			mid.UUID(), pspID, nextEnd, now)
		return err
	}))

	lc := subscriptions.NewSubscriptionLifecycleService(database, nil, nil, nil, nil, clockwork.NewFakeClockAt(now))

	require.NoError(t, database.RunInMerchantConn(mctx, func(ctx context.Context) error {
		q := database.Gen(ctx)

		for _, tc := range []struct {
			subID uuid.UUID
			key   string
		}{
			{subUnknown, "990001"},
			{subMonthly, "990002"},
			{subPSDays, "990003"},
			{subPSMonths, "990004"},
		} {
			bounded, err := boundCCBillSchedulePeriod(ctx, database, lc, tc.subID, tc.key, nil, now)
			require.NoError(t, err)
			require.True(t, bounded, "expected %s to bound current_period_ends_at", tc.key)
		}

		// 1. Unknown cadence -> current_period_starts_at MUST stay NULL (never fabricated as now).
		gotUnknown, err := q.GetSubscriptionByID(ctx, gen.GetSubscriptionByIDParams{MerchantID: mid.UUID(), ID: subUnknown})
		require.NoError(t, err)
		require.Nil(t, gotUnknown.CurrentPeriodStartsAt, "unknown cadence must leave current_period_starts_at NULL, never stamp sync time now")
		require.NotNil(t, gotUnknown.CurrentPeriodEndsAt)
		require.True(t, gotUnknown.CurrentPeriodEndsAt.UTC().Equal(nextEnd))

		// 2. Monthly price -> Dec 5 23:59:59 UTC.
		wantMonthlyStart := time.Date(2026, 12, 5, 23, 59, 59, 0, time.UTC)
		gotMonthly, err := q.GetSubscriptionByID(ctx, gen.GetSubscriptionByIDParams{MerchantID: mid.UUID(), ID: subMonthly})
		require.NoError(t, err)
		require.NotNil(t, gotMonthly.CurrentPeriodStartsAt)
		require.True(t, gotMonthly.CurrentPeriodStartsAt.UTC().Equal(wantMonthlyStart), "got %s want %s", gotMonthly.CurrentPeriodStartsAt.UTC(), wantMonthlyStart)

		// 3. ps.IntervalDays = 30 -> nextEnd - 30d.
		wantDaysStart := nextEnd.Add(-30 * 24 * time.Hour)
		gotPSDays, err := q.GetSubscriptionByID(ctx, gen.GetSubscriptionByIDParams{MerchantID: mid.UUID(), ID: subPSDays})
		require.NoError(t, err)
		require.NotNil(t, gotPSDays.CurrentPeriodStartsAt)
		require.True(t, gotPSDays.CurrentPeriodStartsAt.UTC().Equal(wantDaysStart), "got %s want %s", gotPSDays.CurrentPeriodStartsAt.UTC(), wantDaysStart)

		// 4. ps.IntervalMonths = 1 -> Dec 5 23:59:59 UTC.
		gotPSMonths, err := q.GetSubscriptionByID(ctx, gen.GetSubscriptionByIDParams{MerchantID: mid.UUID(), ID: subPSMonths})
		require.NoError(t, err)
		require.NotNil(t, gotPSMonths.CurrentPeriodStartsAt)
		require.True(t, gotPSMonths.CurrentPeriodStartsAt.UTC().Equal(wantMonthlyStart), "got %s want %s", gotPSMonths.CurrentPeriodStartsAt.UTC(), wantMonthlyStart)
		return nil
	}))
}
