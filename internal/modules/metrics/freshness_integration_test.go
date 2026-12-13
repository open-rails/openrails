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

		// Ancient 2020 ended subscription on nmi-main: unread, missing price_id & started_at, ended in 2020, still in psp_reads.
		_, err = tx.Exec(ctx, `INSERT INTO `+schema+`.subscriptions (
			merchant_id, id, customer_id, product_id, price_id, psp_id, rail, collection_policy, card_subscription,
			status, started_at, ended_at, canceled_at, end_reason, provider_read_at)
			VALUES ($1, $2, $3, $4, NULL, $5, 'nmi', 'nmi_schedule', true, 'ended', NULL, $6, $6, 'user', NULL)`,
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

		// With stripe-fresh synced and nmi-main undated, partial-PSP bounds keep
		// combined cash/payments populated (reporting nmi-main undated in Freshness),
		// while querying undated nmi-main alone stays held/null.
		cashRes, err := svc.Execute(mctx, planCash30d)
		require.NoError(t, err)
		require.Nil(t, cashRes.KnownThrough)
		require.Len(t, cashRes.Rows, 1)
		require.Equal(t, MoneyCell{Amount: 2000, Scale: 6}, cashRes.Rows[0][1])
		require.Equal(t, int64(1), cashRes.Rows[0][2])

		planNMICash30d, verr := ValidateAt(&Query{
			Measures: []string{"cash", "payments"},
			Filters:  map[string][]string{"psp": {billing.PSPID(pspNMI).String()}},
			Range:    &QueryRange{Last: "30d"},
		}, now)
		require.Nil(t, verr)
		nmiCashRes, err := svc.Execute(mctx, planNMICash30d)
		require.NoError(t, err)
		require.Nil(t, nmiCashRes.KnownThrough)
		require.NotEmpty(t, nmiCashRes.Rows)
		for _, row := range nmiCashRes.Rows {
			require.Nil(t, row[1], "undated PSP cash queried alone must stay held/null")
			require.Nil(t, row[2], "undated PSP payments queried alone must stay held/null")
		}

		kAll, err := svc.knownAt(mctx, planAllTime)
		require.NoError(t, err)
		require.Len(t, kAll.held, 1)
		// Owner decision (2026-12-07): overlapping incomplete 2020 row prevents
		// window_verified (never unlocks plan.To) and marks bookIncomplete, but
		// displays stale imported MRR capped at bookAsOf instead of blanking to null.
		require.True(t, kAll.bookIncomplete[billing.PSPID(pspNMI)], "2020..2026 window overlaps ancient 2020 unread row and must stay bookIncomplete")
		require.Contains(t, kAll.bookThrough, billing.PSPID(pspNMI))
		require.True(t, kAll.bookThrough[billing.PSPID(pspNMI)].Equal(bookAsOf), "incomplete window must stay capped at bookAsOf, never plan.To")
	})

	t.Run("multi-PSP cohort_retention stays nulled while stale PSP has unread incomplete 12m canceled row", func(t *testing.T) {
		require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `INSERT INTO `+schema+`.subscriptions (
				merchant_id, id, customer_id, product_id, price_id, psp_id, rail, collection_policy, card_subscription,
				status, started_at, ended_at, canceled_at, end_reason, provider_read_at)
				VALUES ($1, $2, $3, $4, NULL, $5, 'nmi', 'nmi_schedule', true, 'ended', NULL, $6, $6, 'user', NULL)`,
				mid.UUID(), subRecentCancel, custRecentCancel, prodID, pspNMI, now.AddDate(0, -3, 0))
			require.NoError(t, err)
			_, err = tx.Exec(ctx, `INSERT INTO `+schema+`.psp_reads (merchant_id, subscription_id, psp_id, reasons, due_at)
				VALUES ($1, $2, $3, ARRAY['import'], $4)`, mid.UUID(), subRecentCancel, pspNMI, now)
			return err
		}))

		k12, err := svc.knownAt(mctx, planCohort12m)
		require.NoError(t, err)
		require.Len(t, k12.held, 1)
		require.True(t, k12.bookIncomplete[billing.PSPID(pspNMI)], "incomplete canceled row in 12m must mark bookIncomplete")
		require.Nil(t, k12.knownThrough(planCohort12m), "incomplete canceled row in 12m must block cohort_retention knownThrough")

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

	t.Run("canceled row with ended_at IS NULL and old canceled_at caps MRR at bookAsOf and blocks cohort_retention", func(t *testing.T) {
		require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `INSERT INTO `+schema+`.subscriptions (
				merchant_id, id, customer_id, product_id, price_id, psp_id, rail, collection_policy, card_subscription,
				status, started_at, ended_at, canceled_at, end_reason, provider_read_at)
				VALUES ($1, $2, $3, $4, $5, $6, 'nmi', 'nmi_schedule', true, 'ended', $7, NULL, $8, 'user', NULL)`,
				mid.UUID(), subNullEndOldCancelAt, custNullEndOldCancelAt, prodID, priceID, pspNMI,
				time.Date(2019, 1, 1, 0, 0, 0, 0, time.UTC), time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC))
			return err
		}))

		k30, err := svc.knownAt(mctx, planMRR30d)
		require.NoError(t, err)
		require.Len(t, k30.held, 1)
		// Owner decision (2026-12-07): canceled row with ended_at IS NULL prevents
		// window_verified (never unlocks plan.To) and blocks cohort_retention, while
		// still displaying stale MRR through bookAsOf instead of blanking to null.
		require.True(t, k30.bookIncomplete[billing.PSPID(pspNMI)], "canceled row with ended_at IS NULL must mark bookIncomplete")
		require.Contains(t, k30.bookThrough, billing.PSPID(pspNMI))
		require.True(t, k30.bookThrough[billing.PSPID(pspNMI)].Equal(bookAsOf), "canceled row with ended_at IS NULL must cap MRR at bookAsOf, never plan.To")
		mrrRes, err := svc.Execute(mctx, planMRR30d)
		require.NoError(t, err)
		require.NotNil(t, mrrRes.KnownThrough)
		require.True(t, mrrRes.KnownThrough.Equal(bookAsOf))
		require.Len(t, mrrRes.Rows, 1)
		require.Equal(t, MoneyCell{Amount: 4000, Scale: 6}, mrrRes.Rows[0][1])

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
		require.True(t, k12.bookIncomplete[billing.PSPID(pspNMI)])
		require.Nil(t, k12.knownThrough(planCohort12m), "incomplete 12m window on disconnected PSP must NOT unlock cohort_retention")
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

	t.Run("unpriced second PSP does not blank stale MRR and members projects cleanly with knownThrough", func(t *testing.T) {
		pspCCBill := uuid.New()
		custCCBill := uuid.New()
		subCCBill := uuid.New()
		custCancelGap := uuid.New()
		subCancelGap := uuid.New()
		twoDaysAgo := time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC)
		oneDayAgo := time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC)

		require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
			// Reset nmi-main to undated not_configured and update latest book import to twoDaysAgo.
			_, err := tx.Exec(ctx, `UPDATE `+schema+`.psp_sync_state SET read_at = NULL, stale_since = $3, failure = 'not_configured', failing_since = $3, failed_at = $3
				WHERE merchant_id = $1 AND psp_id = $2`, mid.UUID(), pspNMI, twoDaysAgo)
			require.NoError(t, err)
			_, err = tx.Exec(ctx, `DELETE FROM `+schema+`.imports WHERE merchant_id = $1`, mid.UUID())
			require.NoError(t, err)
			_, err = tx.Exec(ctx, `INSERT INTO `+schema+`.imports (merchant_id, id, kind, status, as_of, imported, updated, skipped, blocked)
				VALUES ($1, $2, 'book', 'landed', $3, 3, 0, 0, 0)`, mid.UUID(), uuid.New(), twoDaysAgo)
			require.NoError(t, err)
			// Ensure product grants an entitlement so compileMembers counts access rows.
			_, err = tx.Exec(ctx, `UPDATE `+schema+`.products SET entitlements = ARRAY['premium'] WHERE merchant_id = $1 AND id = $2`, mid.UUID(), prodID)
			require.NoError(t, err)
			// Add unpriced CCBill PSP with unpriced unverified subscription and 0 MRR rows.
			_, err = tx.Exec(ctx, `INSERT INTO `+schema+`.psps (merchant_id, id, key, rail, environment, account_id)
				VALUES ($1, $2, 'ccbill-legacy', 'ccbill', 'test', '900001')`, mid.UUID(), pspCCBill)
			require.NoError(t, err)
			_, err = tx.Exec(ctx, `INSERT INTO `+schema+`.psp_sync_state (merchant_id, psp_id, stale_since, failing_since, failed_at, failure)
				VALUES ($1, $2, $3, $3, $3, 'not_configured')`, mid.UUID(), pspCCBill, twoDaysAgo)
			require.NoError(t, err)
			_, err = tx.Exec(ctx, `INSERT INTO `+schema+`.customers (merchant_id, id) VALUES ($1, $2), ($1, $3)`, mid.UUID(), custCCBill, custCancelGap)
			require.NoError(t, err)
			_, err = tx.Exec(ctx, `INSERT INTO `+schema+`.subscriptions (
				merchant_id, id, customer_id, product_id, price_id, psp_id, rail, collection_policy, card_subscription,
				status, started_at, provider_read_at)
				VALUES ($1, $2, $3, $4, NULL, $5, 'ccbill', 'provider', true, 'active', $6, NULL)`,
				mid.UUID(), subCCBill, custCCBill, prodID, pspCCBill, twoDaysAgo.AddDate(0, -1, 0))
			require.NoError(t, err)
			// Seamless access history + provisional grace anchored at twoDaysAgo (active) and one canceling at oneDayAgo.
			_, err = tx.Exec(ctx, `INSERT INTO `+schema+`.subscriptions (
				merchant_id, id, customer_id, product_id, price_id, psp_id, rail, collection_policy, card_subscription,
				status, started_at, ended_at, canceled_at, end_reason, provider_read_at)
				VALUES ($1, $2, $3, $4, $5, $6, 'nmi', 'nmi_schedule', true, 'ended', $7, $8, $9, 'user', NULL)`,
				mid.UUID(), subCancelGap, custCancelGap, prodID, priceID, pspNMI,
				twoDaysAgo.AddDate(0, -1, 0), oneDayAgo, twoDaysAgo.Add(-24*time.Hour))
			require.NoError(t, err)
			// Primary subscription items + book_history [twoDaysAgo-10d, twoDaysAgo);
			// grace windows are derived on read from subscriptions + book_history.
			_, err = tx.Exec(ctx, `INSERT INTO `+schema+`.subscription_items (
				merchant_id, id, subscription_id, customer_id, position, is_primary, product_id, price_id)
				VALUES ($1, $2, $3, $4, 0, true, $5, NULL),
				       ($1, $6, $7, $8, 0, true, $5, $9)`,
				mid.UUID(), uuid.New(), subCCBill, custCCBill, prodID,
				uuid.New(), subCancelGap, custCancelGap, priceID)
			require.NoError(t, err)
			_, err = tx.Exec(ctx, `INSERT INTO `+schema+`.product_access (
				merchant_id, customer_id, product_id, source_type, source_id, starts_at, ends_at, granted_ends_at)
				VALUES ($1, $2, $3, 'book_history', $4, $5, $6, $6),
				       ($1, $7, $3, 'book_history', $8, $5, $6, $6)`,
				mid.UUID(), custCCBill, prodID, subCCBill.String(), twoDaysAgo.AddDate(0, 0, -10), twoDaysAgo,
				custCancelGap, subCancelGap.String())
			return err
		}))

		// All-PSP MRR displays stale MRR through twoDaysAgo instead of blanking because of unpriced ccbill-legacy.
		mrrRes, err := svc.Execute(mctx, planMRR30d)
		require.NoError(t, err)
		require.NotNil(t, mrrRes.KnownThrough)
		require.True(t, mrrRes.KnownThrough.Equal(twoDaysAgo))
		require.Len(t, mrrRes.Rows, 1)
		require.Equal(t, MoneyCell{Amount: 4000, Scale: 6}, mrrRes.Rows[0][1])

		// Filtering to unpriced ccbill-legacy alone still returns nil (no fabricated zeros).
		planCCBillCancels, verr := ValidateAt(&Query{
			Measures: []string{"cancellations"},
			Filters:  map[string][]string{"psp": {billing.PSPID(pspCCBill).String()}},
			Range:    &QueryRange{Last: "30d"},
		}, now)
		require.Nil(t, verr)
		ccRes, err := svc.Execute(mctx, planCCBillCancels)
		require.NoError(t, err)
		require.Nil(t, ccRes.KnownThrough)
		for _, row := range ccRes.Rows {
			require.Nil(t, row[len(row)-1], "unpriced PSP queried alone must remain nil")
		}

		// Combined cash stays populated under partial-PSP bounds (stripe-fresh is synced);
		// querying undated nmi-main alone stays null.
		cashRes, err := svc.Execute(mctx, planCash30d)
		require.NoError(t, err)
		require.Nil(t, cashRes.KnownThrough)
		require.Len(t, cashRes.Rows, 1)
		require.Equal(t, MoneyCell{Amount: 2000, Scale: 6}, cashRes.Rows[0][1])
		planNMICash, verr := ValidateAt(&Query{
			Measures: []string{"cash", "payments"},
			Filters:  map[string][]string{"psp": {billing.PSPID(pspNMI).String()}},
			Range:    &QueryRange{Last: "30d"},
		}, now)
		require.Nil(t, verr)
		nmiCashRes, err := svc.Execute(mctx, planNMICash)
		require.NoError(t, err)
		require.Nil(t, nmiCashRes.KnownThrough)
		for _, row := range nmiCashRes.Rows {
			require.Nil(t, row[1])
		}

		// Members projects cleanly across [twoDaysAgo, now] without a cliff, drops custCancelGap at oneDayAgo,
		// and exposes KnownThrough = twoDaysAgo so charts paint the grey band.
		planMembers, verr := ValidateAt(&Query{
			Measures: []string{"members"},
			By:       []string{"time"},
			Grain:    "day",
			Range:    &QueryRange{From: "2026-12-02", To: "2026-12-06"},
		}, now)
		require.Nil(t, verr)
		memRes, err := svc.Execute(mctx, planMembers)
		require.NoError(t, err)
		require.NotNil(t, memRes.KnownThrough)
		require.True(t, memRes.KnownThrough.Equal(twoDaysAgo), "members must expose bookAsOf as known_through for grey band")
		countsByDay := map[string]int64{}
		for _, row := range memRes.Rows {
			countsByDay[row[0].(string)] = row[1].(int64)
		}
		// Day bucket evaluates at end-of-day (next midnight):
		// Dec 2 -> edge Dec 3 00:00 -> 4 members (custLive, custFresh, custCCBill, custCancelGap)
		// Dec 3 -> edge Dec 4 00:00 (twoDaysAgo) -> 4 members (seamless handoff, zero cliff!)
		// Dec 4 -> edge Dec 5 00:00 (oneDayAgo) -> 3 members (custCancelGap ended at Dec 5 00:00!)
		// Dec 5 -> edge Dec 6 00:00 -> 3 members (custCCBill still active in projected window!)
		require.Equal(t, int64(4), countsByDay["2026-12-02T00:00:00Z"])
		require.Equal(t, int64(4), countsByDay["2026-12-03T00:00:00Z"])
		require.Equal(t, int64(3), countsByDay["2026-12-04T00:00:00Z"])
		require.Equal(t, int64(3), countsByDay["2026-12-05T00:00:00Z"])
	})

	t.Run("per-PSP book_as_of comes from each PSP's own import_records and never inherits another PSP's newer book", func(t *testing.T) {
		pspA := uuid.New()
		pspB := uuid.New()
		custA := uuid.New()
		custB := uuid.New()
		subA := uuid.New()
		subB := uuid.New()
		itemA := uuid.New()
		itemB := uuid.New()
		dec1 := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
		dec5 := time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC)
		impID := uuid.New()

		require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
			// Replace merchant's single landed book import with as_of = dec5,
			// with import_records giving pspA applied_as_of = dec1 and pspB applied_as_of = dec5.
			_, err := tx.Exec(ctx, `DELETE FROM `+schema+`.imports WHERE merchant_id = $1`, mid.UUID())
			require.NoError(t, err)
			_, err = tx.Exec(ctx, `INSERT INTO `+schema+`.imports (merchant_id, id, kind, status, as_of, imported, updated, skipped, blocked)
				VALUES ($1, $2, 'book', 'landed', $3, 2, 0, 0, 0)`, mid.UUID(), impID, dec5)
			require.NoError(t, err)
			_, err = tx.Exec(ctx, `INSERT INTO `+schema+`.psps (merchant_id, id, key, rail, environment, account_id)
				VALUES ($1, $2, 'nmi-dec1', 'nmi', 'test', 'acct_dec1'),
				       ($1, $3, 'nmi-dec5', 'nmi', 'test', 'acct_dec5')`, mid.UUID(), pspA, pspB)
			require.NoError(t, err)
			_, err = tx.Exec(ctx, `INSERT INTO `+schema+`.psp_sync_state (merchant_id, psp_id, stale_since, failing_since, failed_at, failure)
				VALUES ($1, $2, $4, $4, $4, 'not_configured'),
				       ($1, $3, $5, $5, $5, 'not_configured')`, mid.UUID(), pspA, pspB, dec1, dec5)
			require.NoError(t, err)
			_, err = tx.Exec(ctx, `INSERT INTO `+schema+`.customers (merchant_id, id) VALUES ($1, $2), ($1, $3)`, mid.UUID(), custA, custB)
			require.NoError(t, err)
			_, err = tx.Exec(ctx, `INSERT INTO `+schema+`.subscriptions (
				merchant_id, id, customer_id, product_id, price_id, psp_id, rail, collection_policy, card_subscription,
				status, started_at)
				VALUES ($1, $2, $3, $4, $5, $6, 'nmi', 'nmi_schedule', true, 'active', $8),
				       ($1, $7, $9, $4, $5, $10, 'nmi', 'nmi_schedule', true, 'active', $8)`,
				mid.UUID(), subA, custA, prodID, priceID, pspA, subB, dec1.AddDate(0, -1, 0), custB, pspB)
			require.NoError(t, err)
			_, err = tx.Exec(ctx, `INSERT INTO `+schema+`.subscription_items (merchant_id, id, subscription_id, customer_id, product_id, price_id, quantity, is_primary)
				VALUES ($1, $2, $3, $4, $5, $6, NULL, true), ($1, $7, $8, $9, $5, $6, NULL, true)`,
				mid.UUID(), itemA, subA, custA, prodID, priceID, itemB, subB, custB)
			require.NoError(t, err)
			_, err = tx.Exec(ctx, `INSERT INTO `+schema+`.mrr_log (
				merchant_id, subscription_id, subscription_item_id, customer_id, product_id, price_id,
				change_id, currency, kind, cause, mrr_before, mrr, occurred_at, imported, returned)
				VALUES ($1, $2, $3, $4, $5, $6, $7, 'USD', 'level', 'subscribed', 0, 2000, $8, true, false),
				       ($1, $9, $10, $11, $5, $6, $12, 'USD', 'level', 'subscribed', 0, 2000, $8, true, false)`,
				mid.UUID(), subA, itemA, custA, prodID, priceID, uuid.New(), dec1.AddDate(0, -1, 0), subB, itemB, custB, uuid.New())
			require.NoError(t, err)
			_, err = tx.Exec(ctx, `INSERT INTO `+schema+`.import_records (
				merchant_id, id, import_id, kind, source_id, psp_id, customer_id, object_id, state, applied_as_of)
				VALUES ($1, $2, $3, 'subscription', 'src-a', $4, $5, $6, 'awaiting_read', $7),
				       ($1, $8, $3, 'subscription', 'src-b', $9, $10, $11, 'awaiting_read', $12)`,
				mid.UUID(), uuid.New(), impID, pspA, custA, subA, dec1,
				uuid.New(), pspB, custB, subB, dec5)
			return err
		}))

		k, err := svc.knownAt(mctx, planMRR30d)
		require.NoError(t, err)
		require.Contains(t, k.bookThrough, billing.PSPID(pspA))
		require.True(t, k.bookThrough[billing.PSPID(pspA)].Equal(dec1), "PSP A must keep its own Dec 1 book_as_of, never inherit PSP B's Dec 5")
		require.Contains(t, k.bookThrough, billing.PSPID(pspB))
		require.True(t, k.bookThrough[billing.PSPID(pspB)].Equal(dec5), "PSP B must get its own Dec 5 book_as_of")
	})
}

func TestFreshnessNonLivePSPDoesNotGateLiveMoney(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("OPENRAILS_CRITICAL_DSN"))
	if dsn == "" {
		t.Skip("OPENRAILS_CRITICAL_DSN is not set")
	}
	ctx := t.Context()
	rawPool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(rawPool.Close)

	schema := "metrics_live_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:20]
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	require.NoError(t, migrate.Apply(ctx, rawPool, migrate.Options{Schema: schema, Logger: logger}))
	t.Cleanup(func() {
		_, _ = rawPool.Exec(context.Background(), fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", pgx.Identifier{schema}.Sanitize()))
	})

	database, err := db.NewWithPGXPool(logger, rawPool, schema)
	require.NoError(t, err)

	mid := billing.MerchantID(uuid.New())
	pspLive := uuid.New()
	pspTest := uuid.New()
	prodID := uuid.New()
	priceID := uuid.New()
	custLive := uuid.New()
	custTest := uuid.New()
	subLive := uuid.New()
	subTest := uuid.New()
	itemLive := uuid.New()
	invID := uuid.New()

	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	bookAsOf := time.Date(2026, 12, 5, 20, 34, 33, 0, time.UTC)

	_, err = database.DataPool().Exec(ctx, `INSERT INTO billing.merchants (id, slug, status) VALUES ($1, $2, 'active')`, mid.UUID(), "mlive-"+uuid.NewString()[:8])
	require.NoError(t, err)

	mctx := merchant.WithID(ctx, mid)
	require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO `+schema+`.psps (merchant_id, id, key, rail, environment, account_id)
			VALUES ($1, $2, 'mobius', 'nmi', 'live', 'acct_live'),
			       ($1, $3, 'ccbill', 'ccbill', 'test', '900002')`, mid.UUID(), pspLive, pspTest)
		require.NoError(t, err)
		_, err = tx.Exec(ctx, `INSERT INTO `+schema+`.psp_sync_state (merchant_id, psp_id, stale_since, read_at, caught_up_at, catch_up, failing_since, failed_at, failure)
			VALUES ($1, $2, NULL, $4, $4, '{}'::jsonb, NULL, NULL, NULL),
			       ($1, $3, $5, NULL, NULL, NULL, $5, $5, 'not_configured')`, mid.UUID(), pspLive, pspTest, now, bookAsOf)
		require.NoError(t, err)
		_, err = tx.Exec(ctx, `INSERT INTO `+schema+`.customers (merchant_id, id) VALUES ($1, $2), ($1, $3)`, mid.UUID(), custLive, custTest)
		require.NoError(t, err)
		_, err = tx.Exec(ctx, `INSERT INTO `+schema+`.products (merchant_id, id, key, display_name, entitlements, tier_rank, archived)
			VALUES ($1, $2, 'pro', 'Pro', ARRAY['premium'], 0, false)`, mid.UUID(), prodID)
		require.NoError(t, err)
		_, err = tx.Exec(ctx, `INSERT INTO `+schema+`.prices (merchant_id, id, product_id, key, public_id, kind, amount, currency, billing_interval_hours, archived, revision, edits)
			VALUES ($1, $2, $3, 'pro-usd', 'price_pro_usd', 'fixed', 2000, 'USD', 720, false, 1, 0)`, mid.UUID(), priceID, prodID)
		require.NoError(t, err)
		_, err = tx.Exec(ctx, `INSERT INTO `+schema+`.imports (merchant_id, id, kind, status, as_of, imported, updated, skipped, blocked)
			VALUES ($1, $2, 'book', 'landed', $3, 1, 0, 0, 0)`, mid.UUID(), uuid.New(), bookAsOf)
		require.NoError(t, err)

		// Current live NMI subscription with MRR and settled payment after bookAsOf.
		_, err = tx.Exec(ctx, `INSERT INTO `+schema+`.subscriptions (
			merchant_id, id, customer_id, product_id, price_id, psp_id, rail, collection_policy, card_subscription,
			status, started_at, current_period_starts_at, current_period_ends_at, provider_read_at)
			VALUES ($1, $2, $3, $4, $5, $6, 'nmi', 'nmi_schedule', true, 'active', $7, $8, $9, $10)`,
			mid.UUID(), subLive, custLive, prodID, priceID, pspLive,
			now.AddDate(0, -3, 0), now.AddDate(0, 0, -2), now.AddDate(0, 0, 28), now)
		require.NoError(t, err)
		_, err = tx.Exec(ctx, `INSERT INTO `+schema+`.subscription_items (merchant_id, id, subscription_id, customer_id, product_id, price_id, quantity, is_primary)
			VALUES ($1, $2, $3, $4, $5, $6, NULL, true)`, mid.UUID(), itemLive, subLive, custLive, prodID, priceID)
		require.NoError(t, err)
		_, err = tx.Exec(ctx, `INSERT INTO `+schema+`.mrr_log (
			merchant_id, subscription_id, subscription_item_id, customer_id, product_id, price_id,
			change_id, currency, kind, cause, mrr_before, mrr, occurred_at, imported, returned)
			VALUES ($1, $2, $3, $4, $5, $6, $7, 'USD', 'level', 'subscribed', 0, 2000, $8, false, false)`,
			mid.UUID(), subLive, itemLive, custLive, prodID, priceID, uuid.New(), now.AddDate(0, -3, 0))
		require.NoError(t, err)
		_, err = tx.Exec(ctx, `INSERT INTO `+schema+`.invoices (
			merchant_id, id, customer_id, psp_id, origin, status, currency, subtotal, total, number,
			payment_status, collection_method, collection_owner, finalized_at, completed_at)
			VALUES ($1, $2, $3, $4, 'merchant', 'paid', 'USD', 2000, 2000, 1001, 'succeeded', 'charge_automatically', 'provider', $5, $5)`,
			mid.UUID(), invID, custLive, pspLive, now.Add(-24*time.Hour))
		require.NoError(t, err)
		_, err = tx.Exec(ctx, `INSERT INTO `+schema+`.payments (
			merchant_id, id, customer_id, psp_id, invoice_id, channel, rail, transaction_id, amount, currency, occurred_at)
			VALUES ($1, $2, $3, $4, $5, 'rail', 'nmi', 'txn_live_1', 2000, 'USD', $6)`,
			mid.UUID(), uuid.New(), custLive, pspLive, invID, now.Add(-24*time.Hour))
		require.NoError(t, err)

		// Unconfigured stale non-live CCBill subscription with price_id = NULL and product access.
		_, err = tx.Exec(ctx, `INSERT INTO `+schema+`.subscriptions (
			merchant_id, id, customer_id, product_id, price_id, psp_id, rail, collection_policy, card_subscription,
			status, started_at, provider_read_at)
			VALUES ($1, $2, $3, $4, NULL, $5, 'ccbill', 'provider', true, 'active', $6, NULL)`,
			mid.UUID(), subTest, custTest, prodID, pspTest, bookAsOf.AddDate(0, -1, 0))
		require.NoError(t, err)
		_, err = tx.Exec(ctx, `INSERT INTO `+schema+`.subscription_items (merchant_id, id, subscription_id, customer_id, product_id, price_id, quantity, is_primary)
			VALUES ($1, $2, $3, $4, $5, NULL, NULL, true)`, mid.UUID(), uuid.New(), subTest, custTest, prodID)
		require.NoError(t, err)
		_, err = tx.Exec(ctx, `INSERT INTO `+schema+`.product_access (
			merchant_id, customer_id, product_id, source_type, source_id, starts_at, ends_at, granted_ends_at)
			VALUES ($1, $2, $3, 'book_history', $4, $5, $6, $6)`,
			mid.UUID(), custTest, prodID, subTest.String(), now.AddDate(0, -3, 0), bookAsOf)
		return err
	}))

	svc := NewService(database)

	mrrSeriesPlan, verr := ValidateAt(&Query{
		Measures: []string{"mrr"},
		By:       []string{"time", "currency"},
		Grain:    "day",
		Range:    &QueryRange{Last: "7d"},
	}, now)
	require.Nil(t, verr)

	k, err := svc.knownAt(mctx, mrrSeriesPlan)
	require.NoError(t, err)
	require.True(t, k.testExcluded[billing.PSPID(pspTest)], "non-live PSP must be marked testExcluded when a live PSP exists")
	require.False(t, k.testExcluded[billing.PSPID(pspLive)])

	mrrSeriesRes, err := svc.Execute(mctx, mrrSeriesPlan)
	require.NoError(t, err)
	require.Nil(t, mrrSeriesRes.KnownThrough, "live MRR series must be current, not dragged back to bookAsOf by stale non-live PSP")
	require.NotEmpty(t, mrrSeriesRes.Rows)
	for _, row := range mrrSeriesRes.Rows {
		require.Equal(t, MoneyCell{Amount: 2000, Scale: 6}, row[2], "every daily MRR bucket through now must remain populated")
	}

	mrrFigPlan, verr := ValidateAt(&Query{Measures: []string{"mrr"}, Range: &QueryRange{Last: "30d"}}, now)
	require.Nil(t, verr)
	mrrFigRes, err := svc.Execute(mctx, mrrFigPlan)
	require.NoError(t, err)
	require.Nil(t, mrrFigRes.KnownThrough)
	require.Len(t, mrrFigRes.Rows, 1)
	require.Equal(t, MoneyCell{Amount: 2000, Scale: 6}, mrrFigRes.Rows[0][1])

	cashPlan, verr := ValidateAt(&Query{Measures: []string{"cash", "payments"}, Range: &QueryRange{Last: "7d"}}, now)
	require.Nil(t, verr)
	cashRes, err := svc.Execute(mctx, cashPlan)
	require.NoError(t, err)
	require.Nil(t, cashRes.KnownThrough, "live cash/payments must not be held by stale non-live PSP")
	require.Len(t, cashRes.Rows, 1)
	require.Equal(t, MoneyCell{Amount: 2000, Scale: 6}, cashRes.Rows[0][1])
	require.Equal(t, int64(1), cashRes.Rows[0][2])

	membersPlan, verr := ValidateAt(&Query{
		Measures: []string{"members"},
		By:       []string{"time"},
		Grain:    "day",
		Range:    &QueryRange{Last: "7d"},
	}, now)
	require.Nil(t, verr)
	membersRes, err := svc.Execute(mctx, membersPlan)
	require.NoError(t, err)
	require.NotNil(t, membersRes.KnownThrough, "members counts product_access from non-live PSP and exposes bookAsOf for projected band")
	require.True(t, membersRes.KnownThrough.Equal(bookAsOf))
}

type testMerchantConfig struct{}

func (testMerchantConfig) MerchantSettings(context.Context, billing.MerchantID) (string, billing.MerchantSettings, error) {
	return "test", billing.MerchantSettings{}, nil
}

func (testMerchantConfig) MerchantMessages(context.Context, billing.MerchantID) (billing.MessageSettings, error) {
	return billing.MessageSettings{}, nil
}

func (testMerchantConfig) StoredCurrencies(context.Context, billing.MerchantID) ([]billing.PricingUnit, error) {
	return nil, nil
}

func (testMerchantConfig) MerchantNotifications(context.Context, billing.MerchantID) (*billing.NotificationsConfig, error) {
	return nil, nil
}

func (testMerchantConfig) MerchantEventNotices(context.Context, billing.MerchantID) (*billing.EventNoticesConfig, error) {
	return nil, nil
}

func (testMerchantConfig) LoadMerchantConfig(context.Context, billing.MerchantID) error {
	return nil
}

func TestFreshnessUnpricedLivePSPDoesNotBlankAtRiskOrCohort(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("OPENRAILS_CRITICAL_DSN"))
	if dsn == "" {
		t.Skip("OPENRAILS_CRITICAL_DSN is not set")
	}
	ctx := t.Context()
	rawPool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(rawPool.Close)

	schema := "metrics_unpriced_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	require.NoError(t, migrate.Apply(ctx, rawPool, migrate.Options{Schema: schema, Logger: logger}))
	t.Cleanup(func() {
		_, _ = rawPool.Exec(context.Background(), fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", pgx.Identifier{schema}.Sanitize()))
	})

	database, err := db.NewWithPGXPool(logger, rawPool, schema)
	require.NoError(t, err)
	database.SetMerchantConfig(testMerchantConfig{})

	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	bookAsOf := time.Date(2026, 12, 5, 20, 34, 33, 0, time.UTC)
	riskRecordedAt := time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)

	svc := NewService(database)

	t.Run("live current NMI plus live unconfigured unpriced CCBill renders at-risk MRR and cohort retention", func(t *testing.T) {
		mid := billing.MerchantID(uuid.New())
		pspNMI := uuid.New()
		pspCCBill := uuid.New()
		prodID := uuid.New()
		priceHealthy := uuid.New()
		pricePastDue := uuid.New()
		custHealthy := uuid.New()
		custPastDue := uuid.New()
		custCCBill := uuid.New()
		subHealthy := uuid.New()
		subPastDue := uuid.New()
		subCCBill := uuid.New()
		itemHealthy := uuid.New()
		itemPastDue := uuid.New()

		_, err := database.DataPool().Exec(ctx, `INSERT INTO billing.merchants (id, slug, status) VALUES ($1, $2, 'active')`, mid.UUID(), "munp-"+uuid.NewString()[:8])
		require.NoError(t, err)

		mctx := merchant.WithID(ctx, mid)
		require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
			// Both PSPs are live (so CCBill is NOT testExcluded).
			_, err := tx.Exec(ctx, `INSERT INTO `+schema+`.psps (merchant_id, id, key, rail, environment, account_id)
				VALUES ($1, $2, 'mobius', 'nmi', 'live', 'acct_mobius'),
				       ($1, $3, 'ccbill', 'ccbill', 'live', '900003')`, mid.UUID(), pspNMI, pspCCBill)
			require.NoError(t, err)
			_, err = tx.Exec(ctx, `INSERT INTO `+schema+`.psp_sync_state (merchant_id, psp_id, stale_since, read_at, caught_up_at, catch_up, failing_since, failed_at, failure)
				VALUES ($1, $2, NULL, $4, $4, '{}'::jsonb, NULL, NULL, NULL),
				       ($1, $3, $5, NULL, NULL, NULL, $5, $5, 'not_configured')`, mid.UUID(), pspNMI, pspCCBill, now, bookAsOf)
			require.NoError(t, err)
			_, err = tx.Exec(ctx, `INSERT INTO `+schema+`.customers (merchant_id, id) VALUES ($1, $2), ($1, $3), ($1, $4)`,
				mid.UUID(), custHealthy, custPastDue, custCCBill)
			require.NoError(t, err)
			_, err = tx.Exec(ctx, `INSERT INTO `+schema+`.products (merchant_id, id, key, display_name, entitlements, tier_rank, archived)
				VALUES ($1, $2, 'pro', 'Pro', ARRAY['premium'], 0, false)`, mid.UUID(), prodID)
			require.NoError(t, err)
			_, err = tx.Exec(ctx, `INSERT INTO `+schema+`.prices (merchant_id, id, product_id, key, public_id, kind, amount, currency, billing_interval_hours, archived, revision, edits)
				VALUES ($1, $2, $4, 'pro-20', 'price_pro_20', 'fixed', 2000, 'USD', 720, false, 1, 0),
				       ($1, $3, $4, 'pro-30', 'price_pro_30', 'fixed', 3000, 'USD', 720, false, 1, 0)`,
				mid.UUID(), priceHealthy, pricePastDue, prodID)
			require.NoError(t, err)
			_, err = tx.Exec(ctx, `INSERT INTO `+schema+`.imports (merchant_id, id, kind, status, as_of, imported, updated, skipped, blocked)
				VALUES ($1, $2, 'book', 'landed', $3, 3, 0, 0, 0)`, mid.UUID(), uuid.New(), bookAsOf)
			require.NoError(t, err)

			cohortStart := time.Date(2026, 9, 8, 12, 0, 0, 0, time.UTC)

			// Healthy active live NMI subscription.
			_, err = tx.Exec(ctx, `INSERT INTO `+schema+`.subscriptions (
				merchant_id, id, customer_id, product_id, price_id, psp_id, rail, collection_policy, card_subscription,
				status, started_at, current_period_starts_at, current_period_ends_at, provider_read_at)
				VALUES ($1, $2, $3, $4, $5, $6, 'nmi', 'nmi_schedule', true, 'active', $7, $8, $9, $10)`,
				mid.UUID(), subHealthy, custHealthy, prodID, priceHealthy, pspNMI,
				cohortStart, now.AddDate(0, 0, -2), now.AddDate(0, 0, 28), now)
			require.NoError(t, err)
			_, err = tx.Exec(ctx, `INSERT INTO `+schema+`.subscription_items (merchant_id, id, subscription_id, customer_id, product_id, price_id, quantity, is_primary)
				VALUES ($1, $2, $3, $4, $5, $6, NULL, true)`, mid.UUID(), itemHealthy, subHealthy, custHealthy, prodID, priceHealthy)
			require.NoError(t, err)
			_, err = tx.Exec(ctx, `INSERT INTO `+schema+`.mrr_log (
				merchant_id, subscription_id, subscription_item_id, customer_id, product_id, price_id,
				change_id, currency, kind, cause, mrr_before, mrr, occurred_at, imported, returned)
				VALUES ($1, $2, $3, $4, $5, $6, $7, 'USD', 'level', 'subscribed', 0, 2000, $8, false, false)`,
				mid.UUID(), subHealthy, itemHealthy, custHealthy, prodID, priceHealthy, uuid.New(), cohortStart)
			require.NoError(t, err)

			// Past-due live NMI subscription whose risk row landed after bookAsOf (as during post-book catch-up/live dunning).
			_, err = tx.Exec(ctx, `INSERT INTO `+schema+`.subscriptions (
				merchant_id, id, customer_id, product_id, price_id, psp_id, rail, collection_policy, card_subscription,
				status, started_at, current_period_starts_at, current_period_ends_at, provider_read_at)
				VALUES ($1, $2, $3, $4, $5, $6, 'nmi', 'nmi_schedule', true, 'past_due', $7, $8, $9, $10)`,
				mid.UUID(), subPastDue, custPastDue, prodID, pricePastDue, pspNMI,
				cohortStart, now.AddDate(0, -1, 0), now.AddDate(0, 0, -1), now)
			require.NoError(t, err)
			_, err = tx.Exec(ctx, `INSERT INTO `+schema+`.subscription_items (merchant_id, id, subscription_id, customer_id, product_id, price_id, quantity, is_primary)
				VALUES ($1, $2, $3, $4, $5, $6, NULL, true)`, mid.UUID(), itemPastDue, subPastDue, custPastDue, prodID, pricePastDue)
			require.NoError(t, err)
			_, err = tx.Exec(ctx, `INSERT INTO `+schema+`.mrr_log (
				merchant_id, subscription_id, subscription_item_id, customer_id, product_id, price_id,
				change_id, currency, kind, cause, mrr_before, mrr, occurred_at, imported, returned)
				VALUES ($1, $2, $3, $4, $5, $6, $7, 'USD', 'level', 'subscribed', 0, 3000, $8, false, false)`,
				mid.UUID(), subPastDue, itemPastDue, custPastDue, prodID, pricePastDue, uuid.New(), cohortStart)
			require.NoError(t, err)
			_, err = tx.Exec(ctx, `INSERT INTO `+schema+`.mrr_log (
				merchant_id, subscription_id, customer_id, change_id, kind, risk_reason, occurred_at)
				VALUES ($1, $2, $3, $4, 'risk', 'past_due', $5)`,
				mid.UUID(), subPastDue, custPastDue, uuid.New(), riskRecordedAt)
			require.NoError(t, err)

			// Unconfigured live CCBill subscription with price_id = NULL and zero MRR rows.
			_, err = tx.Exec(ctx, `INSERT INTO `+schema+`.subscriptions (
				merchant_id, id, customer_id, product_id, price_id, psp_id, rail, collection_policy, card_subscription,
				status, started_at, provider_read_at)
				VALUES ($1, $2, $3, $4, NULL, $5, 'ccbill', 'provider', true, 'active', $6, NULL)`,
				mid.UUID(), subCCBill, custCCBill, prodID, pspCCBill, bookAsOf.AddDate(0, -1, 0))
			return err
		}))

		// Verify freshness state: CCBill is live (not testExcluded), unpriced, and bookIncomplete.
		riskPlan, verr := ValidateAt(&Query{
			Measures: []string{"mrr_at_risk"},
			Filters:  map[string][]string{"risk_reason": {"past_due", "needs_payment_method", "card_expiring", "delinquent"}},
			Range:    &QueryRange{Last: "30d"},
		}, now)
		require.Nil(t, verr)

		k, err := svc.knownAt(mctx, riskPlan)
		require.NoError(t, err)
		require.False(t, k.testExcluded[billing.PSPID(pspCCBill)], "live CCBill must not be testExcluded")
		require.Contains(t, k.bookUnpriced, billing.PSPID(pspCCBill))
		require.True(t, k.bookUnpriced[billing.PSPID(pspCCBill)].Equal(bookAsOf))
		require.True(t, k.bookIncomplete[billing.PSPID(pspCCBill)])

		// At-risk MRR returns mobius's live $30/mo at-risk MRR (not nil, not rewound to $0 at bookAsOf).
		riskRes, err := svc.Execute(mctx, riskPlan)
		require.NoError(t, err)
		require.Nil(t, riskRes.KnownThrough)
		require.Len(t, riskRes.Rows, 1)
		require.Equal(t, MoneyCell{Amount: 3000, Scale: 6}, riskRes.Rows[0][1])

		riskMovePlan, verr := ValidateAt(&Query{
			Measures: []string{"net_new_mrr_at_risk"},
			Range:    &QueryRange{Last: "30d"},
		}, now)
		require.Nil(t, verr)
		riskMoveRes, err := svc.Execute(mctx, riskMovePlan)
		require.NoError(t, err)
		require.Nil(t, riskMoveRes.KnownThrough)
		require.Len(t, riskMoveRes.Rows, 1)
		require.Equal(t, MoneyCell{Amount: 3000, Scale: 6}, riskMoveRes.Rows[0][1])

		// Retention by cohort skips unpriced CCBill when another priced PSP has MRR,
		// so mobius's completed historical cohorts render without dragging KnownThrough back to bookAsOf.
		cohortPlan, verr := ValidateAt(&Query{
			Measures: []string{"cohort_retention"},
			By:       []string{"cohort", "months_since_start", "basis"},
			Range:    &QueryRange{Last: "12m"},
		}, now)
		require.Nil(t, verr)
		cohortRes, err := svc.Execute(mctx, cohortPlan)
		require.NoError(t, err)
		require.Nil(t, cohortRes.KnownThrough)
		require.NotEmpty(t, cohortRes.Rows)
		sawSepSubscribers := false
		sawSepMRR := false
		for _, row := range cohortRes.Rows {
			require.NotNil(t, row[4], "cohort_retention cell must not be nulled by unpriced CCBill")
			if row[0] == "2026-09" && row[1] == "2" {
				if row[2] == "subscribers" {
					sawSepSubscribers = true
					require.Equal(t, 1.0, row[4])
				}
				if row[2] == "mrr" {
					sawSepMRR = true
					require.Equal(t, 1.0, row[4])
				}
			}
		}
		require.True(t, sawSepSubscribers, "must include completed Sep 2026 +2 subscribers retention")
		require.True(t, sawSepMRR, "must include completed Sep 2026 +2 MRR retention")
	})

	t.Run("unpriced unconfigured live CCBill alone still returns nil for mrr_at_risk and cohort_retention", func(t *testing.T) {
		mid := billing.MerchantID(uuid.New())
		pspCCBill := uuid.New()
		prodID := uuid.New()
		custCCBill := uuid.New()
		subCCBill := uuid.New()

		_, err := database.DataPool().Exec(ctx, `INSERT INTO billing.merchants (id, slug, status) VALUES ($1, $2, 'active')`, mid.UUID(), "munp-only-"+uuid.NewString()[:8])
		require.NoError(t, err)

		mctx := merchant.WithID(ctx, mid)
		require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `INSERT INTO `+schema+`.psps (merchant_id, id, key, rail, environment, account_id)
				VALUES ($1, $2, 'ccbill', 'ccbill', 'live', '900004')`, mid.UUID(), pspCCBill)
			require.NoError(t, err)
			_, err = tx.Exec(ctx, `INSERT INTO `+schema+`.psp_sync_state (merchant_id, psp_id, stale_since, read_at, failing_since, failed_at, failure)
				VALUES ($1, $2, $3, NULL, $3, $3, 'not_configured')`, mid.UUID(), pspCCBill, bookAsOf)
			require.NoError(t, err)
			_, err = tx.Exec(ctx, `INSERT INTO `+schema+`.customers (merchant_id, id) VALUES ($1, $2)`, mid.UUID(), custCCBill)
			require.NoError(t, err)
			_, err = tx.Exec(ctx, `INSERT INTO `+schema+`.products (merchant_id, id, key, display_name, entitlements, tier_rank, archived)
				VALUES ($1, $2, 'pro', 'Pro', ARRAY['premium'], 0, false)`, mid.UUID(), prodID)
			require.NoError(t, err)
			_, err = tx.Exec(ctx, `INSERT INTO `+schema+`.imports (merchant_id, id, kind, status, as_of, imported, updated, skipped, blocked)
				VALUES ($1, $2, 'book', 'landed', $3, 1, 0, 0, 0)`, mid.UUID(), uuid.New(), bookAsOf)
			require.NoError(t, err)
			_, err = tx.Exec(ctx, `INSERT INTO `+schema+`.subscriptions (
				merchant_id, id, customer_id, product_id, price_id, psp_id, rail, collection_policy, card_subscription,
				status, started_at, provider_read_at)
				VALUES ($1, $2, $3, $4, NULL, $5, 'ccbill', 'provider', true, 'active', $6, NULL)`,
				mid.UUID(), subCCBill, custCCBill, prodID, pspCCBill, bookAsOf.AddDate(0, -1, 0))
			return err
		}))

		riskPlan, verr := ValidateAt(&Query{Measures: []string{"mrr_at_risk"}, Range: &QueryRange{Last: "30d"}}, now)
		require.Nil(t, verr)
		riskRes, err := svc.Execute(mctx, riskPlan)
		require.NoError(t, err)
		require.Nil(t, riskRes.KnownThrough)
		for _, row := range riskRes.Rows {
			require.Nil(t, row[len(row)-1], "mrr_at_risk must stay nil when only an unpriced PSP exists")
		}

		cohortPlan, verr := ValidateAt(&Query{
			Measures: []string{"cohort_retention"},
			By:       []string{"cohort", "months_since_start", "basis"},
			Range:    &QueryRange{Last: "12m"},
		}, now)
		require.Nil(t, verr)
		cohortRes, err := svc.Execute(mctx, cohortPlan)
		require.NoError(t, err)
		require.Nil(t, cohortRes.KnownThrough)
		for _, row := range cohortRes.Rows {
			require.Nil(t, row[len(row)-1], "cohort_retention must stay nil when only an unpriced PSP exists")
		}
	})
}
