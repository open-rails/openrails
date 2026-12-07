//go:build integration

package metrics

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
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/migrate"
)

func TestFreshnessBookThroughAndWindowScopedCatchUp(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("OPENRAILS_CRITICAL_DSN"))
	if dsn == "" {
		t.Skip("OPENRAILS_CRITICAL_DSN is not set")
	}
	ctx := t.Context()
	rawPool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(rawPool.Close)

	schema := "metrics_fresh_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:20]
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	require.NoError(t, migrate.Apply(ctx, rawPool, migrate.Options{Schema: schema, Logger: logger}))
	t.Cleanup(func() {
		_, _ = rawPool.Exec(context.Background(), fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", pgx.Identifier{schema}.Sanitize()))
	})

	database, err := db.NewWithPGXPool(logger, rawPool, schema)
	require.NoError(t, err)

	mid := billing.MerchantID(uuid.New())
	pspNMI := uuid.New()
	pspFresh := uuid.New()
	prodID := uuid.New()
	priceID := uuid.New()
	custLive := uuid.New()
	custFresh := uuid.New()
	custOldCancel := uuid.New()
	custRecentCancel := uuid.New()
	custNullEndOldCancelAt := uuid.New()
	subLive := uuid.New()
	subFresh := uuid.New()
	subOldCancel := uuid.New()
	subRecentCancel := uuid.New()
	subNullEndOldCancelAt := uuid.New()
	itemLive := uuid.New()
	itemFresh := uuid.New()

	now := time.Date(2026, 12, 6, 15, 0, 0, 0, time.UTC)
	bookAsOf := now.Add(-24 * time.Hour)

	_, err = database.DataPool().Exec(ctx, `INSERT INTO billing.merchants (id, slug, status) VALUES ($1, $2, 'active')`, mid.UUID(), "mfresh-"+uuid.NewString()[:8])
	require.NoError(t, err)

	mctx := merchant.WithID(ctx, mid)
	err = database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO `+schema+`.psps (merchant_id, id, key, rail, environment, account_id)
			VALUES ($1, $2, 'nmi-main', 'nmi', 'test', 'acct_nmi'),
			       ($1, $3, 'stripe-fresh', 'stripe', 'test', 'acct_stripe')`, mid.UUID(), pspNMI, pspFresh)
		require.NoError(t, err)
		_, err = tx.Exec(ctx, `INSERT INTO `+schema+`.customers (merchant_id, id)
			VALUES ($1, $2), ($1, $3), ($1, $4), ($1, $5), ($1, $6)`,
			mid.UUID(), custLive, custFresh, custOldCancel, custRecentCancel, custNullEndOldCancelAt)
		require.NoError(t, err)
		_, err = tx.Exec(ctx, `INSERT INTO `+schema+`.products (merchant_id, id, key, display_name, tier_rank, archived)
			VALUES ($1, $2, 'pro', 'Pro', 0, false)`, mid.UUID(), prodID)
		require.NoError(t, err)
		_, err = tx.Exec(ctx, `INSERT INTO `+schema+`.prices (merchant_id, id, product_id, key, public_id, kind, amount, currency, billing_interval_hours, archived, revision, edits)
			VALUES ($1, $2, $3, 'pro-usd', 'price_pro_usd', 'fixed', 2000, 'USD', 720, false, 1, 0)`, mid.UUID(), priceID, prodID)
		require.NoError(t, err)
		_, err = tx.Exec(ctx, `INSERT INTO `+schema+`.imports (merchant_id, id, kind, status, as_of, imported, updated, skipped, blocked)
			VALUES ($1, $2, 'book', 'landed', $3, 2, 0, 0, 0)`, mid.UUID(), uuid.New(), bookAsOf)
		require.NoError(t, err)

		// Live subscription on nmi-main: provider-read after stale_since, paid through next month, with imported MRR level.
		_, err = tx.Exec(ctx, `INSERT INTO `+schema+`.subscriptions (
			merchant_id, id, customer_id, product_id, price_id, psp_id, rail, collection_policy, card_subscription,
			status, started_at, current_period_starts_at, current_period_ends_at, provider_read_at)
			VALUES ($1, $2, $3, $4, $5, $6, 'nmi', 'nmi_schedule', true, 'active', $7, $8, $9, $10)`,
			mid.UUID(), subLive, custLive, prodID, priceID, pspNMI,
			now.AddDate(0, -6, 0), now.AddDate(0, 0, -5), now.AddDate(0, 0, 25), now.Add(-time.Hour))
		require.NoError(t, err)
		_, err = tx.Exec(ctx, `INSERT INTO `+schema+`.subscription_items (merchant_id, id, subscription_id, customer_id, product_id, price_id, quantity, is_primary)
			VALUES ($1, $2, $3, $4, $5, $6, NULL, true)`, mid.UUID(), itemLive, subLive, custLive, prodID, priceID)
		require.NoError(t, err)
		_, err = tx.Exec(ctx, `INSERT INTO `+schema+`.mrr_log (
			merchant_id, subscription_id, subscription_item_id, customer_id, product_id, price_id,
			change_id, currency, kind, cause, mrr_before, mrr, occurred_at, imported, returned)
			VALUES ($1, $2, $3, $4, $5, $6, $7, 'USD', 'level', 'subscribed', 0, 2000, $8, true, false)`,
			mid.UUID(), subLive, itemLive, custLive, prodID, priceID, uuid.New(), now.AddDate(0, -6, 0))
		require.NoError(t, err)

		// Live subscription on stripe-fresh (current PSP) plus a recent payment on nmi-main.
		_, err = tx.Exec(ctx, `INSERT INTO `+schema+`.subscriptions (
			merchant_id, id, customer_id, product_id, price_id, psp_id, rail, collection_policy, card_subscription,
			status, started_at, current_period_starts_at, current_period_ends_at, provider_read_at)
			VALUES ($1, $2, $3, $4, $5, $6, 'stripe', 'provider', true, 'active', $7, $8, $9, $10)`,
			mid.UUID(), subFresh, custFresh, prodID, priceID, pspFresh,
			now.AddDate(0, -4, 0), now.AddDate(0, 0, -5), now.AddDate(0, 0, 25), now.Add(-time.Hour))
		require.NoError(t, err)
		_, err = tx.Exec(ctx, `INSERT INTO `+schema+`.subscription_items (merchant_id, id, subscription_id, customer_id, product_id, price_id, quantity, is_primary)
			VALUES ($1, $2, $3, $4, $5, $6, 1, true)`, mid.UUID(), itemFresh, subFresh, custFresh, prodID, priceID)
		require.NoError(t, err)
		_, err = tx.Exec(ctx, `INSERT INTO `+schema+`.mrr_log (
			merchant_id, subscription_id, subscription_item_id, customer_id, product_id, price_id,
			change_id, currency, kind, cause, mrr_before, mrr, occurred_at, imported, returned)
			VALUES ($1, $2, $3, $4, $5, $6, $7, 'USD', 'level', 'subscribed', 0, 2000, $8, false, false)`,
			mid.UUID(), subFresh, itemFresh, custFresh, prodID, priceID, uuid.New(), now.AddDate(0, -4, 0))
		require.NoError(t, err)

		invID := uuid.New()
		_, err = tx.Exec(ctx, `INSERT INTO `+schema+`.invoices (
			merchant_id, id, customer_id, psp_id, origin, status, currency, subtotal, total, number,
			payment_status, collection_method, collection_owner, finalized_at, completed_at)
			VALUES ($1, $2, $3, $4, 'merchant', 'paid', 'USD', 2000, 2000, 1001, 'succeeded', 'charge_automatically', 'provider', $5, $5)`,
			mid.UUID(), invID, custLive, pspNMI, now.Add(-48*time.Hour))
		require.NoError(t, err)
		_, err = tx.Exec(ctx, `INSERT INTO `+schema+`.payments (
			merchant_id, id, customer_id, psp_id, invoice_id, channel, rail, transaction_id, amount, currency, occurred_at)
			VALUES ($1, $2, $3, $4, $5, 'rail', 'nmi', 'txn_nmi_1', 2000, 'USD', $6)`,
			mid.UUID(), uuid.New(), custLive, pspNMI, invID, now.Add(-48*time.Hour))
		require.NoError(t, err)

		// Ancient 2020 canceled subscription on nmi-main: unread, missing price_id & started_at, ended in 2020, still in psp_reads.
		_, err = tx.Exec(ctx, `INSERT INTO `+schema+`.subscriptions (
			merchant_id, id, customer_id, product_id, price_id, psp_id, rail, collection_policy, card_subscription,
			status, started_at, ended_at, canceled_at, cancel_type, provider_read_at)
			VALUES ($1, $2, $3, $4, NULL, $5, 'nmi', 'nmi_schedule', true, 'canceled', NULL, $6, $6, 'user', NULL)`,
			mid.UUID(), subOldCancel, custOldCancel, prodID, pspNMI, time.Date(2020, 5, 1, 0, 0, 0, 0, time.UTC))
		require.NoError(t, err)
		_, err = tx.Exec(ctx, `INSERT INTO `+schema+`.psp_reads (merchant_id, subscription_id, psp_id, reasons, due_at)
			VALUES ($1, $2, $3, ARRAY['import'], $4)`, mid.UUID(), subOldCancel, pspNMI, now)
		require.NoError(t, err)

		// nmi-main is stale while preparatory import reads drain (cause = catching_up, KnownThrough = nil).
		// stripe-fresh is current (stale_since IS NULL).
		_, err = tx.Exec(ctx, `INSERT INTO `+schema+`.psp_sync_state (merchant_id, psp_id, stale_since, read_at)
			VALUES ($1, $2, $4, NULL),
			       ($1, $3, NULL, $5)`, mid.UUID(), pspNMI, pspFresh, bookAsOf, now)
		require.NoError(t, err)
		return nil
	})
	require.NoError(t, err)

	svc := NewService(database)

	planMRR30d, verr := ValidateAt(&Query{Measures: []string{"mrr"}, Range: &QueryRange{Last: "30d"}}, now)
	require.Nil(t, verr)
	planCash30d, verr := ValidateAt(&Query{Measures: []string{"cash", "payments"}, Range: &QueryRange{Last: "30d"}}, now)
	require.Nil(t, verr)
	planAllTime, verr := ValidateAt(&Query{Measures: []string{"mrr"}, Range: &QueryRange{From: "2020-01-01", To: "2026-12-06"}}, now)
	require.Nil(t, verr)
	planCohort12m, verr := ValidateAt(&Query{Measures: []string{"cohort_retention"}, By: []string{"cohort", "months_since_start", "basis"}, Range: &QueryRange{Last: "12m"}}, now)
	require.Nil(t, verr)

	t.Run("catching-up import drain with only ancient 2020 canceled rows unlocks 30d MRR while keeping cash/payments held", func(t *testing.T) {
		k30, err := svc.knownAt(mctx, planMRR30d)
		require.NoError(t, err)
		require.Len(t, k30.held, 1, "catching-up PSP must stay in k.held so non-MRR payment/cash measures remain held")
		require.Equal(t, billing.PSPID(pspNMI), k30.held[0].PSPID)
		require.Contains(t, k30.bookThrough, billing.PSPID(pspNMI), "verified 30d window unlocks bookThrough for fromBookMRR")
		require.False(t, k30.bookThrough[billing.PSPID(pspNMI)].Before(planMRR30d.To), "verified catching-up 30d window unlocks through plan.To")

		mrrRes, err := svc.Execute(mctx, planMRR30d)
		require.NoError(t, err)
		require.Nil(t, mrrRes.KnownThrough, "30d MRR unlocked through plan.AsOf has no stale cutoff")
		require.Len(t, mrrRes.Rows, 1)
		require.Equal(t, MoneyCell{Amount: 4000, Scale: 6}, mrrRes.Rows[0][1])

		cashRes, err := svc.Execute(mctx, planCash30d)
		require.NoError(t, err)
		require.Nil(t, cashRes.KnownThrough)
		require.NotEmpty(t, cashRes.Rows)
		for _, row := range cashRes.Rows {
			require.Nil(t, row[1], "cash must stay held/null until CatchUp and psp_history finish")
			require.Nil(t, row[2], "payments must stay held/null until CatchUp and psp_history finish")
		}

		kAll, err := svc.knownAt(mctx, planAllTime)
		require.NoError(t, err)
		require.Len(t, kAll.held, 1)
		require.Empty(t, kAll.bookThrough, "2020..2026 window overlaps ancient 2020 unread row and must block bookThrough")
	})

	t.Run("multi-PSP cohort_retention stays nulled while stale PSP has unread incomplete 12m canceled row", func(t *testing.T) {
		require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `INSERT INTO `+schema+`.subscriptions (
				merchant_id, id, customer_id, product_id, price_id, psp_id, rail, collection_policy, card_subscription,
				status, started_at, ended_at, canceled_at, cancel_type, provider_read_at)
				VALUES ($1, $2, $3, $4, NULL, $5, 'nmi', 'nmi_schedule', true, 'canceled', NULL, $6, $6, 'user', NULL)`,
				mid.UUID(), subRecentCancel, custRecentCancel, prodID, pspNMI, now.AddDate(0, -3, 0))
			require.NoError(t, err)
			_, err = tx.Exec(ctx, `INSERT INTO `+schema+`.psp_reads (merchant_id, subscription_id, psp_id, reasons, due_at)
				VALUES ($1, $2, $3, ARRAY['import'], $4)`, mid.UUID(), subRecentCancel, pspNMI, now)
			return err
		}))

		k12, err := svc.knownAt(mctx, planCohort12m)
		require.NoError(t, err)
		require.Len(t, k12.held, 1)
		require.Empty(t, k12.bookThrough, "incomplete canceled row in 12m must block bookThrough")

		// Even though stripe-fresh is current with cohort rows, nmi-main is undated/held -> cohort_retention must be nulled.
		res, err := svc.Execute(mctx, planCohort12m)
		require.NoError(t, err)
		require.Nil(t, res.KnownThrough)
		require.NotEmpty(t, res.Rows)
		for _, row := range res.Rows {
			require.Nil(t, row[len(row)-1], "cohort_retention cell must be nulled to prevent survivorship bias")
		}

		// Recent 30d window STILL does not overlap the 3-month-ago canceled row.
		k30, err := svc.knownAt(mctx, planMRR30d)
		require.NoError(t, err)
		require.Contains(t, k30.bookThrough, billing.PSPID(pspNMI))
		require.False(t, k30.bookThrough[billing.PSPID(pspNMI)].Before(planMRR30d.To))
	})

	t.Run("canceled row with ended_at IS NULL and old canceled_at blocks bookThrough consistently", func(t *testing.T) {
		require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `INSERT INTO `+schema+`.subscriptions (
				merchant_id, id, customer_id, product_id, price_id, psp_id, rail, collection_policy, card_subscription,
				status, started_at, ended_at, canceled_at, cancel_type, provider_read_at)
				VALUES ($1, $2, $3, $4, $5, $6, 'nmi', 'nmi_schedule', true, 'canceled', $7, NULL, $8, 'user', NULL)`,
				mid.UUID(), subNullEndOldCancelAt, custNullEndOldCancelAt, prodID, priceID, pspNMI,
				time.Date(2019, 1, 1, 0, 0, 0, 0, time.UTC), time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC))
			return err
		}))

		k30, err := svc.knownAt(mctx, planMRR30d)
		require.NoError(t, err)
		require.Len(t, k30.held, 1)
		require.Empty(t, k30.bookThrough, "canceled row with ended_at IS NULL must block bookThrough even with old canceled_at")

		// Clean up row for subsequent subtests.
		require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `DELETE FROM `+schema+`.subscriptions WHERE merchant_id = $1 AND id = $2`, mid.UUID(), subNullEndOldCancelAt)
			return err
		}))
	})

	t.Run("disconnected PSP without credentials keeps bookThrough capped at bookAsOf when 30d subs are complete", func(t *testing.T) {
		require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `UPDATE `+schema+`.psp_sync_state SET failure = 'not_configured', failing_since = $3, failed_at = $3
				WHERE merchant_id = $1 AND psp_id = $2`, mid.UUID(), pspNMI, bookAsOf)
			return err
		}))

		k30, err := svc.knownAt(mctx, planMRR30d)
		require.NoError(t, err)
		require.Len(t, k30.held, 1, "disconnected PSP must remain held")
		require.Contains(t, k30.bookThrough, billing.PSPID(pspNMI))
		require.True(t, k30.bookThrough[billing.PSPID(pspNMI)].Equal(bookAsOf), "disconnected PSP must cap at bookAsOf, never plan.AsOf")

		k12, err := svc.knownAt(mctx, planCohort12m)
		require.NoError(t, err)
		require.Len(t, k12.held, 1)
		require.Empty(t, k12.bookThrough, "incomplete 12m window on disconnected PSP must NOT get bookThrough")
	})

	t.Run("past_due, overdue renewal, or empty psp_reads prevents window_verified from advancing past bookAsOf", func(t *testing.T) {
		require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `UPDATE `+schema+`.psp_sync_state SET failure = NULL, failing_since = NULL, failed_at = NULL
				WHERE merchant_id = $1 AND psp_id = $2`, mid.UUID(), pspNMI)
			require.NoError(t, err)
			_, err = tx.Exec(ctx, `UPDATE `+schema+`.subscriptions SET status = 'past_due'
				WHERE merchant_id = $1 AND id = $2`, mid.UUID(), subLive)
			return err
		}))

		kPastDue, err := svc.knownAt(mctx, planMRR30d)
		require.NoError(t, err)
		require.Contains(t, kPastDue.bookThrough, billing.PSPID(pspNMI))
		require.True(t, kPastDue.bookThrough[billing.PSPID(pspNMI)].Equal(bookAsOf), "past_due sub must prevent window_verified from advancing past bookAsOf")

		// Restore active but make renewal overdue.
		require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `UPDATE `+schema+`.subscriptions SET status = 'active', current_period_ends_at = $3
				WHERE merchant_id = $1 AND id = $2`, mid.UUID(), subLive, now.Add(-time.Hour))
			return err
		}))
		kOverdue, err := svc.knownAt(mctx, planMRR30d)
		require.NoError(t, err)
		require.True(t, kOverdue.bookThrough[billing.PSPID(pspNMI)].Equal(bookAsOf), "overdue renewal must prevent window_verified from advancing past bookAsOf")

		// Restore future period end, remove all psp_reads (simulating outage/restore with no import drain).
		require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `UPDATE `+schema+`.subscriptions SET current_period_ends_at = $3
				WHERE merchant_id = $1 AND id = $2`, mid.UUID(), subLive, now.AddDate(0, 0, 25))
			require.NoError(t, err)
			_, err = tx.Exec(ctx, `DELETE FROM `+schema+`.psp_reads WHERE merchant_id = $1 AND psp_id = $2`, mid.UUID(), pspNMI)
			return err
		}))
		kNoDrain, err := svc.knownAt(mctx, planMRR30d)
		require.NoError(t, err)
		require.True(t, kNoDrain.bookThrough[billing.PSPID(pspNMI)].Equal(bookAsOf), "non-draining catch-up must not advance past bookAsOf")
	})

	t.Run("dated stale PSP with knownThrough <= plan.From emits zero out-of-range cohorts", func(t *testing.T) {
		// Query last 3m ([2026-09-06, 2026-12-06)) while nmi-main's KnownThrough is 2026-07-15 (before plan.From!).
		oldRead := time.Date(2026, 7, 15, 0, 0, 0, 0, time.UTC)
		require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `UPDATE `+schema+`.psp_sync_state SET read_at = $3, stale_since = $3, failure = 'not_configured', failing_since = $3, failed_at = $3
				WHERE merchant_id = $1 AND psp_id = $2`, mid.UUID(), pspNMI, oldRead)
			return err
		}))

		planCohort3m, verr := ValidateAt(&Query{Measures: []string{"cohort_retention"}, By: []string{"cohort", "months_since_start", "basis"}, Range: &QueryRange{Last: "3m"}}, now)
		require.Nil(t, verr)

		res, err := svc.Execute(mctx, planCohort3m)
		require.NoError(t, err)
		require.NotNil(t, res.KnownThrough)
		require.True(t, res.KnownThrough.Equal(oldRead))
		for _, row := range res.Rows {
			cohortLabel := row[0].(string)
			require.GreaterOrEqual(t, cohortLabel, "2026-09", "must never emit out-of-range cohorts before plan.From")
			require.Nil(t, row[len(row)-1], "in-range cohort cells must be nulled when knownThrough <= plan.From")
		}
	})
}
