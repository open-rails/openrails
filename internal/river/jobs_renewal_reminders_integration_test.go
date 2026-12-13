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

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/migrate"
)

func TestRenewalRemindersWorkerPreFiltersMonthlyAndAlreadyReminded(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("OPENRAILS_CRITICAL_DSN"))
	if dsn == "" {
		dsn = strings.TrimSpace(os.Getenv("OPENRAILS_E2E_DSN"))
	}
	if dsn == "" {
		t.Skip("OPENRAILS_CRITICAL_DSN / OPENRAILS_E2E_DSN is not set")
	}
	ctx := t.Context()
	rawPool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(rawPool.Close)

	suffix := strings.ReplaceAll(uuid.NewString(), "-", "")[:14]
	schema := "rem_filter_" + suffix
	riverSchema := schema + "_river"
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	require.NoError(t, migrate.Apply(ctx, rawPool, migrate.Options{Schema: schema, RiverSchema: riverSchema, Logger: logger}))
	t.Cleanup(func() {
		_, _ = rawPool.Exec(context.Background(), fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", pgx.Identifier{riverSchema}.Sanitize()))
		_, _ = rawPool.Exec(context.Background(), fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", pgx.Identifier{schema}.Sanitize()))
	})

	database, err := db.NewWithPGXPool(logger, rawPool, schema)
	require.NoError(t, err)
	require.NoError(t, database.BindInsertOnlyRiver(ctx, riverSchema))

	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	clock := clockwork.NewFakeClockAt(now)
	mid := billing.MerchantID(uuid.New())
	pspID := uuid.New()
	tbl := func(name string) string { return pgx.Identifier{schema, name}.Sanitize() }

	_, err = rawPool.Exec(ctx, `INSERT INTO `+tbl("merchants")+` (id, slug, status, writes, destructive_armed) VALUES ($1, $2, 'active', 'full', true)`,
		mid.UUID(), "rem-"+suffix)
	require.NoError(t, err)
	require.NoError(t, database.DataPool().MerchantTx(ctx, mid, func(ctx context.Context, tx pgx.Tx) error {
		return gen.New(tx).EnsureEventLogStream(ctx, mid.UUID())
	}))
	_, err = rawPool.Exec(ctx, `INSERT INTO `+tbl("psps")+` (merchant_id, id, key, rail, environment, account_id) VALUES ($1, $2, 'stripe-1', 'stripe', 'test', 'acct_rem1')`,
		mid.UUID(), pspID)
	require.NoError(t, err)

	monthlyProdID := uuid.New()
	annualProdID := uuid.New()
	unknownProdID := uuid.New()
	for _, p := range []struct {
		id  uuid.UUID
		key string
	}{
		{monthlyProdID, "monthly"},
		{annualProdID, "annual"},
		{unknownProdID, "unknown"},
	} {
		_, err = rawPool.Exec(ctx, `INSERT INTO `+tbl("products")+` (merchant_id, id, key, display_name, tier_rank, archived) VALUES ($1, $2, $3, $3, 1, false)`,
			mid.UUID(), p.id, p.key)
		require.NoError(t, err)
	}

	monthlyPriceID := uuid.New()
	annualPriceID := uuid.New()
	_, err = rawPool.Exec(ctx, `INSERT INTO `+tbl("prices")+`
		(merchant_id, id, product_id, key, public_id, kind, amount, currency, billing_interval_months, archived, revision, edits)
		VALUES
		($1, $2, $3, 'm1', 'price_rem_m1', 'fixed', 10000000, 'USD', 1, false, 1, 0),
		($1, $4, $5, 'a12', 'price_rem_a12', 'fixed', 99000000, 'USD', 12, false, 1, 0)`,
		mid.UUID(), monthlyPriceID, monthlyProdID, annualPriceID, annualProdID)
	require.NoError(t, err)

	newCustomer := func() uuid.UUID {
		t.Helper()
		cid := uuid.New()
		_, cerr := rawPool.Exec(ctx, `INSERT INTO `+tbl("customers")+` (merchant_id, id) VALUES ($1, $2)`, mid.UUID(), cid)
		require.NoError(t, cerr)
		return cid
	}

	// 1. Seed 25 monthly subscriptions renewing in 5 days (must never open MerchantTx when generalLead == 0).
	for range 25 {
		cid := newCustomer()
		_, err = rawPool.Exec(ctx, `INSERT INTO `+tbl("subscriptions")+`
			(merchant_id, id, customer_id, product_id, price_id, psp_id, rail, status, collection_policy, card_subscription, started_at, current_period_starts_at, current_period_ends_at)
			VALUES ($1, $2, $3, $4, $5, $6, 'stripe', 'active', 'engine', true, $7, $7, $8)`,
			mid.UUID(), uuid.New(), cid, monthlyProdID, monthlyPriceID, pspID, now.Add(-25*24*time.Hour), now.Add(5*24*time.Hour))
		require.NoError(t, err)
	}

	// 2. Eligible annual subscription renewing in 15 days.
	annualSubID := uuid.New()
	_, err = rawPool.Exec(ctx, `INSERT INTO `+tbl("subscriptions")+`
		(merchant_id, id, customer_id, product_id, price_id, psp_id, rail, status, collection_policy, card_subscription, started_at, current_period_starts_at, current_period_ends_at)
		VALUES ($1, $2, $3, $4, $5, $6, 'stripe', 'active', 'engine', true, $7, $7, $8)`,
		mid.UUID(), annualSubID, newCustomer(), annualProdID, annualPriceID, pspID, now.Add(-350*24*time.Hour), now.Add(15*24*time.Hour))
	require.NoError(t, err)

	// 3. Monthly subscription with a pending change to annual effective at renewal (must be included!).
	//    Its current period started 35 days before renewal so it is outside the 30d lead window guard.
	pendingToAnnualID := uuid.New()
	renewalAt := now.Add(15 * 24 * time.Hour)
	_, err = rawPool.Exec(ctx, `INSERT INTO `+tbl("subscriptions")+`
		(merchant_id, id, customer_id, product_id, price_id, psp_id, rail, status, collection_policy, card_subscription,
		 started_at, current_period_starts_at, current_period_ends_at,
		 pending_from_price_id, pending_price_id, pending_effective_at, pending_at)
		VALUES ($1, $2, $3, $4, $5, $6, 'stripe', 'active', 'engine', true, $7, $7, $8, $5, $9, $8, $10)`,
		mid.UUID(), pendingToAnnualID, newCustomer(), monthlyProdID, monthlyPriceID, pspID,
		renewalAt.Add(-35*24*time.Hour), renewalAt, annualPriceID, now.Add(-2*24*time.Hour))
	require.NoError(t, err)

	// 4. Annual subscription with a pending change to monthly effective at renewal (must be excluded when generalLead == 0!).
	pendingToMonthlyID := uuid.New()
	_, err = rawPool.Exec(ctx, `INSERT INTO `+tbl("subscriptions")+`
		(merchant_id, id, customer_id, product_id, price_id, psp_id, rail, status, collection_policy, card_subscription,
		 started_at, current_period_starts_at, current_period_ends_at,
		 pending_from_price_id, pending_price_id, pending_effective_at, pending_at)
		VALUES ($1, $2, $3, $4, $5, $6, 'stripe', 'active', 'engine', true, $7, $7, $8, $5, $9, $8, $10)`,
		mid.UUID(), pendingToMonthlyID, newCustomer(), annualProdID, annualPriceID, pspID,
		now.Add(-350*24*time.Hour), renewalAt, monthlyPriceID, now.Add(-2*24*time.Hour))
	require.NoError(t, err)

	// 5. Imported provider subscription with NULL price_id and 365-day observed period (unknown-cadence annual fallback -> included!).
	unknownAnnualID := uuid.New()
	_, err = rawPool.Exec(ctx, `INSERT INTO `+tbl("subscriptions")+`
		(merchant_id, id, customer_id, product_id, price_id, psp_id, rail, status, collection_policy, card_subscription,
		 rail_subscription_id, provider_read_at, started_at, current_period_starts_at, current_period_ends_at)
		VALUES ($1, $2, $3, $4, NULL, $5, 'stripe', 'active', 'provider', false, 'sub_unk_annual', $6, $7, $7, $8)`,
		mid.UUID(), unknownAnnualID, newCustomer(), unknownProdID, pspID, now.Add(-time.Hour), renewalAt.Add(-365*24*time.Hour), renewalAt)
	require.NoError(t, err)

	// 6. Imported provider subscription with NULL price_id and 30-day observed period (unknown-cadence short -> excluded!).
	unknownMonthlyID := uuid.New()
	_, err = rawPool.Exec(ctx, `INSERT INTO `+tbl("subscriptions")+`
		(merchant_id, id, customer_id, product_id, price_id, psp_id, rail, status, collection_policy, card_subscription,
		 rail_subscription_id, provider_read_at, started_at, current_period_starts_at, current_period_ends_at)
		VALUES ($1, $2, $3, $4, NULL, $5, 'stripe', 'active', 'provider', false, 'sub_unk_monthly', $6, $7, $7, $8)`,
		mid.UUID(), unknownMonthlyID, newCustomer(), unknownProdID, pspID, now.Add(-time.Hour), renewalAt.Add(-30*24*time.Hour), renewalAt)
	require.NoError(t, err)

	var opened []uuid.UUID
	w := RenewalRemindersWorker{
		DB:    database,
		Clock: clock,
		Log:   logger,
		onCandidateTx: func(subID uuid.UUID) {
			opened = append(opened, subID)
		},
	}

	// Pass 1: ONLY the 3 eligible annual subs open MerchantTx; 0 wasted txs on the 25 monthly subs,
	// the annual->monthly pending sub, or the 30-day unknown-cadence sub.
	require.NoError(t, w.Pass(ctx))
	require.ElementsMatch(t, []uuid.UUID{annualSubID, pendingToAnnualID, unknownAnnualID}, opened,
		"only eligible annual candidates must open per-subscription transactions")

	var reminderFacts int
	require.NoError(t, rawPool.QueryRow(ctx,
		`SELECT count(*) FROM `+tbl("eventlog_events")+` WHERE merchant_id = $1 AND event_type = 'subscription_renewal_upcoming'`,
		mid.UUID()).Scan(&reminderFacts))
	require.Equal(t, 3, reminderFacts)

	// Pass 2: immediately re-running in the same window opens ZERO per-subscription transactions
	// because batch ListExistingNotificationFacts excludes all already-reminded periods.
	opened = nil
	require.NoError(t, w.Pass(ctx))
	require.Empty(t, opened, "already-reminded annual subscriptions must open zero MerchantTx callbacks")
}
