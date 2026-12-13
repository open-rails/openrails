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
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/migrate"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
)

func TestAcceptReadScheduleHydratesMissingPeriodStart(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("OPENRAILS_CRITICAL_DSN"))
	if dsn == "" {
		t.Skip("OPENRAILS_CRITICAL_DSN is not set")
	}
	ctx := t.Context()
	rawPool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(rawPool.Close)

	schema := "rec_ars_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:18]
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	require.NoError(t, migrate.Apply(ctx, rawPool, migrate.Options{Schema: schema, Logger: logger}))
	t.Cleanup(func() {
		_, _ = rawPool.Exec(context.Background(), fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", pgx.Identifier{schema}.Sanitize()))
	})

	database, err := db.NewWithPGXPool(logger, rawPool, schema)
	require.NoError(t, err)

	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	mid := billing.MerchantID(uuid.New())
	pspID := uuid.New()
	prodID := uuid.New()
	priceID := uuid.New()
	custID := uuid.New()

	subFromInv := uuid.New()
	subFromPay := uuid.New()
	subPastDueCycle := uuid.New()
	subUnknown := uuid.New()

	periodEndActive := time.Date(2026, 12, 25, 0, 0, 0, 0, time.UTC)
	periodEndPastDue := time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC)
	startedAt := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	invStart := time.Date(2026, 11, 26, 4, 0, 0, 0, time.UTC)
	payAt := time.Date(2026, 11, 27, 8, 30, 0, 0, time.UTC)

	mctx := merchant.WithID(ctx, mid)
	require.NoError(t, database.RunInMerchantConn(mctx, func(ctx context.Context) error {
		pool := database.DataPool()
		if _, err := pool.Exec(ctx, `INSERT INTO billing.merchants (id, slug, status) VALUES ($1, $2, 'active')`, mid.UUID(), "ars-"+uuid.NewString()[:8]); err != nil {
			return err
		}
		if _, err := pool.Exec(ctx, `INSERT INTO billing.psps (merchant_id, id, key, rail, environment, account_id) VALUES ($1, $2, 'nmi-live', 'nmi', 'live', 'gw-ars')`, mid.UUID(), pspID); err != nil {
			return err
		}
		if _, err := pool.Exec(ctx, `INSERT INTO billing.products (merchant_id, id, key, display_name, tier_rank, archived) VALUES ($1, $2, 'pro', 'Pro', 0, false)`, mid.UUID(), prodID); err != nil {
			return err
		}
		if _, err := pool.Exec(ctx,
			`INSERT INTO billing.prices (merchant_id, id, product_id, key, public_id, kind, provider_owned, provider_psp_id, provider_snapshot, archived, revision, edits, amount, currency, billing_interval_hours, provider_access_default, created_at, updated_at)
			 VALUES ($1, $2, $3, 'monthly', 'pro_ars_30d', 'fixed', true, $4::uuid, jsonb_build_object('psp_id', ($4::uuid)::text), false, 1, 0, 23000000, 'USD', 720, true, $5, $5)`,
			mid.UUID(), priceID, prodID, pspID, now); err != nil {
			return err
		}
		if _, err := pool.Exec(ctx, `INSERT INTO billing.customers (merchant_id, id) VALUES ($1, $2)`, mid.UUID(), custID); err != nil {
			return err
		}

		// 1. Active NMI sub with matching paid invoice.
		if _, err := pool.Exec(ctx,
			`INSERT INTO billing.subscriptions (merchant_id, id, customer_id, product_id, price_id, psp_id, rail, collection_policy, card_subscription, rail_subscription_id, status, started_at, current_period_starts_at, current_period_ends_at, provider_access_default_snapshot)
			 VALUES ($1, $2, $3, $4, $5, $6, 'nmi', 'nmi_schedule', true, 's_ars_inv', 'active', $7, NULL, $8, true)`,
			mid.UUID(), subFromInv, custID, prodID, priceID, pspID, startedAt, periodEndActive); err != nil {
			return err
		}
		if _, err := pool.Exec(ctx,
			`INSERT INTO billing.invoices (merchant_id, id, customer_id, subscription_id, origin, status, payment_status, collection_method, collection_owner, number, currency, subtotal, total, period_starts_at, period_ends_at, due_at, finalized_at, completed_at, created_at, updated_at)
			 VALUES ($1, $2, $3, $4, 'subscription', 'paid', 'succeeded', 'charge_automatically', 'nmi_schedule', 1, 'USD', 23000000, 23000000, $5, $6, $5, $5, $5, $5, $5)`,
			mid.UUID(), uuid.New(), custID, subFromInv, invStart, periodEndActive); err != nil {
			return err
		}

		// 2. Active NMI sub with no paid invoice, but an approved payment within 1 cycle.
		if _, err := pool.Exec(ctx,
			`INSERT INTO billing.subscriptions (merchant_id, id, customer_id, product_id, price_id, psp_id, rail, collection_policy, card_subscription, rail_subscription_id, status, started_at, current_period_starts_at, current_period_ends_at, provider_access_default_snapshot)
			 VALUES ($1, $2, $3, $4, $5, $6, 'nmi', 'nmi_schedule', true, 's_ars_pay', 'active', $7, NULL, $8, true)`,
			mid.UUID(), subFromPay, custID, prodID, priceID, pspID, startedAt, periodEndActive); err != nil {
			return err
		}
		payInvID := uuid.New()
		if _, err := pool.Exec(ctx,
			`INSERT INTO billing.invoices (merchant_id, id, customer_id, origin, status, payment_status, collection_method, collection_owner, number, currency, subtotal, total, finalized_at, completed_at, created_at, updated_at)
			 VALUES ($1, $2, $3, 'checkout', 'paid', 'succeeded', 'charge_automatically', 'nmi_schedule', 2, 'USD', 23000000, 23000000, $4, $4, $4, $4)`,
			mid.UUID(), payInvID, custID, payAt); err != nil {
			return err
		}
		if _, err := pool.Exec(ctx,
			`INSERT INTO billing.payments (id, merchant_id, customer_id, subscription_id, invoice_id, psp_id, channel, rail, transaction_id, amount, currency, occurred_at, created_at)
			 VALUES ($1, $2, $3, $4, $5, $6, 'rail', 'nmi', 'txn_ars_pay_1', 23000000, 'USD', $7, $7)`,
			uuid.New(), mid.UUID(), custID, subFromPay, payInvID, pspID, payAt); err != nil {
			return err
		}

		// 3. Past_due NMI sub with no invoice/payment: must derive current_period_ends_at - 30d.
		if _, err := pool.Exec(ctx,
			`INSERT INTO billing.subscriptions (merchant_id, id, customer_id, product_id, price_id, psp_id, rail, collection_policy, card_subscription, rail_subscription_id, status, dunning_state, started_at, current_period_starts_at, current_period_ends_at, provider_access_default_snapshot)
			 VALUES ($1, $2, $3, $4, $5, $6, 'nmi', 'nmi_schedule', true, 's_ars_pd', 'past_due', 'retrying', $7, NULL, $8, true)`,
			mid.UUID(), subPastDueCycle, custID, prodID, priceID, pspID, startedAt, periodEndPastDue); err != nil {
			return err
		}

		// 4. Unpriced active NMI sub with no invoice, no payment, and no entry cadence:
		//    MUST leave current_period_starts_at = NULL (never invent now!).
		_, err := pool.Exec(ctx,
			`INSERT INTO billing.subscriptions (merchant_id, id, customer_id, product_id, price_id, psp_id, rail, collection_policy, card_subscription, rail_subscription_id, status, started_at, current_period_starts_at, current_period_ends_at, provider_access_default_snapshot)
			 VALUES ($1, $2, $3, $4, NULL, $5, 'nmi', 'nmi_schedule', true, 's_ars_unk', 'active', $6, NULL, $7, true)`,
			mid.UUID(), subUnknown, custID, prodID, pspID, startedAt, periodEndActive)
		return err
	}))

	writer := &PGLocalWriter{DB: database, Now: func() time.Time { return now }}
	repo := subscriptions.NewSubscriptionRepo(database)

	require.NoError(t, database.RunInMerchantConn(mctx, func(ctx context.Context) error {
		q := database.Gen(ctx)

		// 1. Invoice match.
		s1, err := repo.GetByID(ctx, subFromInv)
		require.NoError(t, err)
		require.NoError(t, writer.AcceptReadSchedule(ctx, s1, &RemoteSubscription{
			RailSubscriptionID: "s_ars_inv", Status: SubscriptionStatusActive,
			Amount: "23.00", IntervalDays: 30, NextBillingAt: &periodEndActive,
		}))
		got1, err := q.GetSubscriptionByID(ctx, gen.GetSubscriptionByIDParams{MerchantID: mid.UUID(), ID: subFromInv})
		require.NoError(t, err)
		require.NotNil(t, got1.CurrentPeriodStartsAt)
		require.True(t, got1.CurrentPeriodStartsAt.UTC().Equal(invStart), "got %s want %s", got1.CurrentPeriodStartsAt.UTC(), invStart)

		// 2. Payment match.
		s2, err := repo.GetByID(ctx, subFromPay)
		require.NoError(t, err)
		require.NoError(t, writer.AcceptReadSchedule(ctx, s2, &RemoteSubscription{
			RailSubscriptionID: "s_ars_pay", Status: SubscriptionStatusActive,
			Amount: "23.00", IntervalDays: 30, NextBillingAt: &periodEndActive,
		}))
		got2, err := q.GetSubscriptionByID(ctx, gen.GetSubscriptionByIDParams{MerchantID: mid.UUID(), ID: subFromPay})
		require.NoError(t, err)
		require.NotNil(t, got2.CurrentPeriodStartsAt)
		require.True(t, got2.CurrentPeriodStartsAt.UTC().Equal(payAt), "got %s want %s", got2.CurrentPeriodStartsAt.UTC(), payAt)

		// 3. Past_due cycle fallback.
		s3, err := repo.GetByID(ctx, subPastDueCycle)
		require.NoError(t, err)
		require.NoError(t, writer.AcceptReadSchedule(ctx, s3, &RemoteSubscription{
			RailSubscriptionID: "s_ars_pd", Status: SubscriptionStatusPastDue,
			Amount: "23.00", IntervalDays: 30, NextBillingAt: &periodEndPastDue,
		}))
		got3, err := q.GetSubscriptionByID(ctx, gen.GetSubscriptionByIDParams{MerchantID: mid.UUID(), ID: subPastDueCycle})
		require.NoError(t, err)
		require.NotNil(t, got3.CurrentPeriodStartsAt)
		wantPDStart := periodEndPastDue.Add(-30 * 24 * time.Hour)
		require.True(t, got3.CurrentPeriodStartsAt.UTC().Equal(wantPDStart), "got %s want %s", got3.CurrentPeriodStartsAt.UTC(), wantPDStart)

		// 4. Unknown cadence, no invoice, no payment -> stays NULL.
		s4, err := repo.GetByID(ctx, subUnknown)
		require.NoError(t, err)
		require.NoError(t, writer.AcceptReadSchedule(ctx, s4, &RemoteSubscription{
			RailSubscriptionID: "s_ars_unk", Status: SubscriptionStatusActive,
			NextBillingAt: &periodEndActive,
		}))
		got4, err := q.GetSubscriptionByID(ctx, gen.GetSubscriptionByIDParams{MerchantID: mid.UUID(), ID: subUnknown})
		require.NoError(t, err)
		require.Nil(t, got4.CurrentPeriodStartsAt, "unknown cadence must leave current_period_starts_at NULL, never stamp now")
		return nil
	}))
}
