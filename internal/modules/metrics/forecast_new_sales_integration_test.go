//go:build integration

package metrics

import (
	"context"
	"fmt"
	"io"
	"io/fs"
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
	postgresmigrations "github.com/open-rails/openrails/internal/migrate/postgres"
	"github.com/open-rails/openrails/internal/sqlschema"
)

func setupForecastTestDB(t *testing.T, prefix string) (*db.DB, *pgxpool.Pool, string) {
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
	require.NoError(t, migrate.Apply(ctx, rawPool, migrate.Options{Schema: schema, RiverSchema: schema, Logger: logger}))
	t.Cleanup(func() {
		_, _ = rawPool.Exec(context.Background(), fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", pgx.Identifier{schema}.Sanitize()))
	})

	database, err := db.NewWithPGXPool(logger, rawPool, schema)
	require.NoError(t, err)
	require.NoError(t, database.BindInsertOnlyRiver(ctx, schema))
	database.SetMerchantConfig(stubForecastMerchantConfig{})
	return database, rawPool, schema
}

func TestExpectedNewSalesIntegration(t *testing.T) {
	database, _, schema := setupForecastTestDB(t, "metrics_new_sales")
	ctx := t.Context()
	const dollar = int64(1_000_000)

	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	today := time.Date(2026, 12, 8, 0, 0, 0, 0, time.UTC)

	var invSeq int64
	seedSale := func(t *testing.T, tx pgx.Tx, mid, pspID, custID, prodID, priceID uuid.UUID, subID *uuid.UUID, currency, kind string, amount int64, at time.Time) {
		t.Helper()
		invSeq++
		invID := uuid.New()
		payID := uuid.New()
		lineID := uuid.New()
		if kind == "renewal" {
			periodEnd := at.Add(30 * 24 * time.Hour)
			_, err := tx.Exec(ctx,
				`INSERT INTO `+schema+`.invoices
					(merchant_id, id, customer_id, psp_id, origin, status, currency, subtotal, total, payment_status, collection_method, collection_owner, subscription_id, subscription_bill_kind, period_starts_at, period_ends_at, due_at, dunning_declines, dunning_transient_declines, number, finalized_at, created_at, updated_at)
				 VALUES ($1, $2, $3, $4, 'subscription', 'open', $5, $6, $6, 'requires_payment_method', 'charge_automatically', 'engine', $7, 'renewal', $8, $9, $8, 0, 0, $10, $8, $8, $8)`,
				mid, invID, custID, pspID, currency, amount, *subID, at, periodEnd, invSeq)
			require.NoError(t, err)
		} else {
			_, err := tx.Exec(ctx,
				`INSERT INTO `+schema+`.invoices
					(merchant_id, id, customer_id, psp_id, origin, status, currency, subtotal, total, payment_status, collection_method, collection_owner, number, finalized_at, created_at, updated_at)
				 VALUES ($1, $2, $3, $4, 'checkout', 'open', $5, $6, $6, 'requires_payment_method', 'charge_automatically', 'engine', $7, $8, $8, $8)`,
				mid, invID, custID, pspID, currency, amount, invSeq, at)
			require.NoError(t, err)
		}
		_, err := tx.Exec(ctx,
			`INSERT INTO `+schema+`.invoice_lines
				(merchant_id, id, invoice_id, customer_id, "position", description, price_id, product_id, ownership, quantity, unit_amount, amount)
			 VALUES ($1, $2, $3, $4, 0, 'item', $5, $6, 'consumable', 1, $7, $7)`,
			mid, lineID, invID, custID, priceID, prodID, amount)
		require.NoError(t, err)
		_, err = tx.Exec(ctx,
			`INSERT INTO `+schema+`.payments
				(merchant_id, id, customer_id, psp_id, channel, rail, transaction_id, amount, currency, subscription_id, occurred_at, invoice_id, created_at)
			 VALUES ($1, $2, $3, $4, 'rail', 'nmi', $5, $6, $7, $8, $9, $10, $9)`,
			mid, payID, custID, pspID, "tx_"+payID.String(), amount, currency, subID, at, invID)
		require.NoError(t, err)
		_, err = tx.Exec(ctx,
			`UPDATE `+schema+`.invoices SET status = 'paid', payment_status = 'succeeded', payment_id = $3, completed_at = $4 WHERE merchant_id = $1 AND id = $2`,
			mid, invID, payID, at)
		require.NoError(t, err)
	}

	makeMerchant := func(t *testing.T, label string) (billing.MerchantID, uuid.UUID, uuid.UUID, uuid.UUID, uuid.UUID, uuid.UUID, uuid.UUID) {
		t.Helper()
		mid := billing.MerchantID(uuid.New())
		pspID := uuid.New()
		custID := uuid.New()
		prodA := uuid.New()
		priceA := uuid.New()
		prodB := uuid.New()
		priceB := uuid.New()
		_, err := database.DataPool().Exec(ctx, `INSERT INTO billing.merchants (id, slug, status) VALUES ($1, $2, 'active')`, mid.UUID(), label+"-"+uuid.NewString()[:8])
		require.NoError(t, err)
		mctx := merchant.WithID(ctx, mid)
		require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
			q := database.NewWithPgxTx(tx).Gen(ctx)
			_, err := q.RegisterPSP(ctx, gen.RegisterPSPParams{
				ID: pspID, MerchantID: mid.UUID(), Key: "nmi-live", Rail: "nmi", Environment: "live", AccountID: "gw-" + label,
			})
			require.NoError(t, err)
			_, err = tx.Exec(ctx, `INSERT INTO `+schema+`.psp_sync_state (merchant_id, psp_id, stale_since, read_at) VALUES ($1, $2, NULL, $3)`, mid.UUID(), pspID, now)
			require.NoError(t, err)
			_, err = tx.Exec(ctx, `INSERT INTO `+schema+`.customers (merchant_id, id) VALUES ($1, $2)`, mid.UUID(), custID)
			require.NoError(t, err)
			_, err = tx.Exec(ctx, `INSERT INTO `+schema+`.products (merchant_id, id, key, display_name, tier_group, tier_rank, archived) VALUES ($1, $2, 'pro', 'Pro', 'membership', 0, false)`, mid.UUID(), prodA)
			require.NoError(t, err)
			_, err = tx.Exec(ctx, `INSERT INTO `+schema+`.products (merchant_id, id, key, display_name, tier_rank, archived) VALUES ($1, $2, 'addon', 'Add-on', 0, false)`, mid.UUID(), prodB)
			require.NoError(t, err)
			_, err = tx.Exec(ctx,
				`INSERT INTO `+schema+`.prices (merchant_id, id, key, revision, edits, public_id, product_id, kind, archived, provider_owned, amount, currency, billing_interval_months, provider_access_default, created_at, updated_at)
				 VALUES ($1, $2, 'monthly', 1, 0, 'pro:monthly:v1', $3, 'fixed', false, false, 10000000, 'USD', 1, false, $4, $4)`,
				mid.UUID(), priceA, prodA, now)
			require.NoError(t, err)
			_, err = tx.Exec(ctx,
				`INSERT INTO `+schema+`.prices (merchant_id, id, key, revision, edits, public_id, product_id, kind, archived, provider_owned, amount, currency, billing_interval_months, provider_access_default, created_at, updated_at)
				 VALUES ($1, $2, 'monthly', 1, 0, 'addon:monthly:v1', $3, 'fixed', false, false, 20000000, 'EUR', 1, false, $4, $4)`,
				mid.UUID(), priceB, prodB, now)
			return err
		}))
		return mid, pspID, custID, prodA, priceA, prodB, priceB
	}

	svc := NewService(database)

	t.Run("empty history returns null", func(t *testing.T) {
		mid, _, _, _, _, _, _ := makeMerchant(t, "empty")
		plan, verr := ValidateAt(&Query{
			Measures: []string{"expected_new_sales", "expected_new_sales_daily_rate", "expected_new_sales_trend"},
			Range:    &QueryRange{Next: "30d"},
			Filters:  map[string][]string{"currency": {"USD"}},
		}, now)
		require.Nil(t, verr)
		res, err := svc.Execute(merchant.WithID(ctx, mid), plan)
		require.NoError(t, err)
		require.Len(t, res.Rows, 1)
		require.Nil(t, res.Rows[0][0])
		require.Nil(t, res.Rows[0][1])
		require.Nil(t, res.Rows[0][2])
	})

	t.Run("flat growing declining multi-currency and product filters", func(t *testing.T) {
		mid, pspID, custID, prodA, priceA, prodB, priceB := makeMerchant(t, "trends")
		mctx := merchant.WithID(ctx, mid)

		// Lookback for 2026-12-08 is [2026-09-08, 2026-12-08) = 91 days (Sep has 30, Oct 31, Nov 30).
		lookbackStart := time.Date(2026, 9, 8, 0, 0, 0, 0, time.UTC)
		renSubID := uuid.New()
		require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
			_, err := tx.Exec(ctx,
				`INSERT INTO `+schema+`.subscriptions (merchant_id, id, customer_id, product_id, price_id, status, sync_status, started_at, current_period_starts_at, current_period_ends_at, rail, collection_policy, card_subscription, psp_id)
				 VALUES ($1, $2, $3, $4, $5, 'active', 'verified', $6, $7, $8, 'nmi', 'engine', true, $9)`,
				mid.UUID(), renSubID, custID, prodA, priceA, lookbackStart.Add(-30*24*time.Hour), lookbackStart, now.Add(30*24*time.Hour), pspID)
			require.NoError(t, err)
			// Earlier sale before lookback so full 91-day window is active for USD & EUR.
			seedSale(t, tx, mid.UUID(), pspID, custID, prodA, priceA, nil, "USD", "initial", 100*dollar, lookbackStart.Add(-24*time.Hour))
			seedSale(t, tx, mid.UUID(), pspID, custID, prodB, priceB, nil, "EUR", "initial", 50*dollar, lookbackStart.Add(-24*time.Hour))
			for i := range 91 {
				day := lookbackStart.AddDate(0, 0, i).Add(6 * time.Hour)
				// USD (prodA): growing linearly from $100/day (+ $1/day -> $190 on day 90).
				seedSale(t, tx, mid.UUID(), pspID, custID, prodA, priceA, nil, "USD", "initial", (100+int64(i))*dollar, day)
				// Also add a large renewal payment each day that MUST be excluded from expected_new_sales!
				seedSale(t, tx, mid.UUID(), pspID, custID, prodA, priceA, &renSubID, "USD", "renewal", 5000*dollar, day.Add(time.Hour))
				// EUR (prodB): flat $50/day every day.
				seedSale(t, tx, mid.UUID(), pspID, custID, prodB, priceB, nil, "EUR", "initial", 50*dollar, day)
			}
			return nil
		}))

		// Multi-currency query (implicit currency group-by).
		plan, verr := ValidateAt(&Query{
			Measures: []string{"expected_new_sales", "expected_new_sales_daily_rate", "expected_new_sales_trend"},
			Range:    &QueryRange{Next: "30d"},
		}, now)
		require.Nil(t, verr)
		res, err := svc.Execute(mctx, plan)
		require.NoError(t, err)
		require.Len(t, res.Rows, 2)

		byCur := map[string]map[string]any{}
		for _, r := range res.Rows {
			cur := r[0].(string)
			m := map[string]any{}
			for i, col := range res.Columns {
				m[col.Name] = r[i]
			}
			byCur[cur] = m
		}

		// EUR flat $50/day -> 30d = $1,500, daily rate = $50, trend = 0%.
		require.Equal(t, MoneyCell{Amount: 1500 * dollar, Scale: 6}, byCur["EUR"]["expected_new_sales"])
		require.Equal(t, MoneyCell{Amount: 50 * dollar, Scale: 6}, byCur["EUR"]["expected_new_sales_daily_rate"])
		require.InDelta(t, 0.0, byCur["EUR"]["expected_new_sales_trend"].(float64), 1e-12)

		// USD growing $100..$190 -> next 30d are $191..$220 = 30*(191+220)/2 = $6,165; daily rate = $190; positive trend.
		require.Equal(t, MoneyCell{Amount: 6165 * dollar, Scale: 6}, byCur["USD"]["expected_new_sales"])
		require.Equal(t, MoneyCell{Amount: 190 * dollar, Scale: 6}, byCur["USD"]["expected_new_sales_daily_rate"])
		require.InDelta(t, 30.0/145.0, byCur["USD"]["expected_new_sales_trend"].(float64), 1e-9)

		// Product-group filter ("tier_group:membership") selects only prodA (USD).
		pgPlan, verr := ValidateAt(&Query{
			Measures: []string{"expected_new_sales"},
			Range:    &QueryRange{Next: "30d"},
			Filters:  map[string][]string{"currency": {"USD"}, "product_group": {"tier_group:membership"}},
		}, now)
		require.Nil(t, verr)
		pgRes, err := svc.Execute(mctx, pgPlan)
		require.NoError(t, err)
		require.Len(t, pgRes.Rows, 1)
		require.Equal(t, MoneyCell{Amount: 6165 * dollar, Scale: 6}, pgRes.Rows[0][0])

		// Product-id filter for prodB in USD has no USD sales -> null.
		prodBPlan, verr := ValidateAt(&Query{
			Measures: []string{"expected_new_sales"},
			Range:    &QueryRange{Next: "30d"},
			Filters:  map[string][]string{"currency": {"USD"}, "product_id": {"prod_" + prodB.String()}},
		}, now)
		require.Nil(t, verr)
		prodBRes, err := svc.Execute(mctx, prodBPlan)
		require.NoError(t, err)
		require.Len(t, prodBRes.Rows, 1)
		require.Nil(t, prodBRes.Rows[0][0])
	})

	t.Run("declining trend clamps projected days at zero", func(t *testing.T) {
		mid, pspID, custID, prodA, priceA, _, _ := makeMerchant(t, "decline")
		mctx := merchant.WithID(ctx, mid)
		lookbackStart := today.AddDate(0, -3, 0) // 2026-09-08 (91 days)
		require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
			seedSale(t, tx, mid.UUID(), pspID, custID, prodA, priceA, nil, "USD", "initial", 200*dollar, lookbackStart.Add(-24*time.Hour))
			// Start at $100 on day 0, decline by $1/day to $10 on day 90.
			// Future days 91..100 project $9, $8, ..., $0 -> sum = $45; days 101..120 clamp to $0.
			for i := range 91 {
				day := lookbackStart.AddDate(0, 0, i).Add(6 * time.Hour)
				seedSale(t, tx, mid.UUID(), pspID, custID, prodA, priceA, nil, "USD", "initial", (100-int64(i))*dollar, day)
			}
			return nil
		}))

		plan, verr := ValidateAt(&Query{
			Measures: []string{"expected_new_sales", "expected_new_sales_daily_rate", "expected_new_sales_trend"},
			Range:    &QueryRange{Next: "30d"},
			Filters:  map[string][]string{"currency": {"USD"}},
		}, now)
		require.Nil(t, verr)
		res, err := svc.Execute(mctx, plan)
		require.NoError(t, err)
		require.Len(t, res.Rows, 1)
		require.Equal(t, MoneyCell{Amount: 45 * dollar, Scale: 6}, res.Rows[0][0])
		require.Equal(t, MoneyCell{Amount: 10 * dollar, Scale: 6}, res.Rows[0][1])
		require.Less(t, res.Rows[0][2].(float64), 0.0)
	})
}

// TestMigration0017BackfillsApprovedRenewalAttempts verifies that upgrading an
// existing pre-#2074 database (settled renewal payments without approved
// payment_attempts alongside declined rebill attempts) restores the true
// expected_rebill_rate and expected_renewal_revenue and is idempotent.
func TestMigration0017BackfillsApprovedRenewalAttempts(t *testing.T) {
	database, rawPool, schema := setupForecastTestDB(t, "metrics_mig0017")
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Hour)
	mid := billing.MerchantID(uuid.New())
	pspID := uuid.New()
	prodID := uuid.New()
	priceID := uuid.New()
	custGood := uuid.New()
	custRec := uuid.New()
	custLost := uuid.New()
	subGood := uuid.New()
	subRec := uuid.New()
	subLost := uuid.New()
	itemGood := uuid.New()

	nextDue := now.Add(10 * 24 * time.Hour)
	started := now.Add(-120 * 24 * time.Hour)
	c1 := now.Add(-15 * 24 * time.Hour)
	c2 := now.Add(-45 * 24 * time.Hour)
	c3 := now.Add(-30 * 24 * time.Hour)
	cLost := now.Add(-40 * 24 * time.Hour)

	_, err := database.DataPool().Exec(ctx, `INSERT INTO billing.merchants (id, slug, status) VALUES ($1, $2, 'active')`, mid.UUID(), "mig17-"+uuid.NewString()[:8])
	require.NoError(t, err)

	mctx := merchant.WithID(ctx, mid)
	require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
		q := database.NewWithPgxTx(tx).Gen(ctx)
		_, err := q.RegisterPSP(ctx, gen.RegisterPSPParams{
			ID: pspID, MerchantID: mid.UUID(), Key: "nmi-live", Rail: "nmi", Environment: "live", AccountID: "gw-mig17",
		})
		require.NoError(t, err)
		_, err = tx.Exec(ctx, `INSERT INTO `+schema+`.psp_sync_state (merchant_id, psp_id, stale_since, read_at) VALUES ($1, $2, NULL, $3)`, mid.UUID(), pspID, now)
		require.NoError(t, err)
		_, err = tx.Exec(ctx, `INSERT INTO `+schema+`.products (merchant_id, id, key, display_name, tier_rank, archived) VALUES ($1, $2, 'pro', 'Pro', 0, false)`, mid.UUID(), prodID)
		require.NoError(t, err)
		_, err = tx.Exec(ctx,
			`INSERT INTO `+schema+`.prices (merchant_id, id, key, revision, edits, public_id, product_id, kind, archived, provider_owned, provider_psp_id, provider_snapshot, amount, currency, billing_interval_hours, provider_access_default, created_at, updated_at)
			 VALUES ($1, $2, 'monthly', 1, 0, 'pro:monthly:v1', $3, 'fixed', false, true, $5::uuid, jsonb_build_object('psp_id', ($5::uuid)::text), 10000000, 'USD', 720, true, $4, $4)`,
			mid.UUID(), priceID, prodID, now, pspID)
		require.NoError(t, err)
		for _, c := range []uuid.UUID{custGood, custRec, custLost} {
			_, err = tx.Exec(ctx, `INSERT INTO `+schema+`.customers (merchant_id, id) VALUES ($1, $2)`, mid.UUID(), c)
			require.NoError(t, err)
		}
		for _, s := range []struct {
			id, cust uuid.UUID
			ref      string
		}{
			{subGood, custGood, "s_m17_good"},
			{subRec, custRec, "s_m17_rec"},
			{subLost, custLost, "s_m17_lost"},
		} {
			_, err = tx.Exec(ctx,
				`INSERT INTO `+schema+`.subscriptions (merchant_id, id, customer_id, product_id, price_id, status, sync_status, started_at, current_period_starts_at, current_period_ends_at, provider_read_at, rail, collection_policy, card_subscription, rail_subscription_id, psp_id)
				 VALUES ($1, $2, $3, $4, $5, 'active', 'verified', $6, $7, $8, $9, 'nmi', 'nmi_schedule', true, $10, $11)`,
				mid.UUID(), s.id, s.cust, prodID, priceID, started, c1, nextDue, now, s.ref, pspID)
			require.NoError(t, err)
		}
		_, err = tx.Exec(ctx,
			`INSERT INTO `+schema+`.subscription_items (merchant_id, id, subscription_id, customer_id, product_id, price_id, quantity, is_primary)
			 VALUES ($1, $2, $3, $4, $5, $6, NULL, true)`,
			mid.UUID(), itemGood, subGood, custGood, prodID, priceID)
		require.NoError(t, err)
		_, err = tx.Exec(ctx,
			`INSERT INTO `+schema+`.mrr_log (
				merchant_id, subscription_id, subscription_item_id, customer_id, product_id, price_id,
				change_id, currency, kind, cause, mrr_before, mrr, occurred_at, imported, returned)
			 VALUES ($1, $2, $3, $4, $5, $6, $7, 'USD', 'level', 'subscribed', 0, 10000000, $8, true, false)`,
			mid.UUID(), subGood, itemGood, custGood, prodID, priceID, uuid.New(), started)
		require.NoError(t, err)

		var invNum int64
		insertPaidInvoice := func(custID, subID uuid.UUID, billKind, sourceKind, txnID string, at time.Time) {
			invNum++
			invID := uuid.New()
			payID := uuid.New()
			periodEnd := at.Add(30 * 24 * time.Hour)
			var dd, dtd *int
			if billKind == "renewal" {
				z := 0
				dd, dtd = &z, &z
			}
			_, err := tx.Exec(ctx,
				`INSERT INTO `+schema+`.invoices
					(merchant_id, id, customer_id, psp_id, origin, status, currency, subtotal, total, payment_status, collection_method, collection_owner, subscription_id, subscription_bill_kind, source_kind, source_key, period_starts_at, period_ends_at, due_at, dunning_declines, dunning_transient_declines, number, finalized_at, created_at, updated_at)
				 VALUES ($1, $2, $3, $4, 'subscription', 'open', 'USD', 10000000, 10000000, 'requires_payment_method', 'charge_automatically', 'nmi_schedule', $5, $6, $7, $8, $9, $10, $9, $11, $12, $13, $9, $9, $9)`,
				mid.UUID(), invID, custID, pspID, subID, billKind, sourceKind, txnID, at, periodEnd, dd, dtd, invNum)
			require.NoError(t, err)
			_, err = tx.Exec(ctx,
				`INSERT INTO `+schema+`.payments
					(merchant_id, id, customer_id, psp_id, channel, rail, transaction_id, amount, currency, subscription_id, occurred_at, invoice_id, created_at)
				 VALUES ($1, $2, $3, $4, 'rail', 'nmi', $5, 10000000, 'USD', $6, $7, $8, $7)`,
				mid.UUID(), payID, custID, pspID, txnID, subID, at, invID)
			require.NoError(t, err)
			_, err = tx.Exec(ctx,
				`UPDATE `+schema+`.invoices SET status = 'paid', payment_status = 'succeeded', payment_id = $3, completed_at = $4 WHERE merchant_id = $1 AND id = $2`,
				mid.UUID(), invID, payID, at)
			require.NoError(t, err)
		}

		// Pre-#2074 state: 2 clean historical renewals on subGood, 1 initial signup (must NOT become a rebill!),
		// 1 declined cycle on subRec that later succeeded 2 days later (must merge onto the declined cycle as recovered!),
		// and 1 lost declined cycle on subLost.
		insertPaidInvoice(custGood, subGood, "initial", "provider_pre_schedule", "tx_init_good", started)
		insertPaidInvoice(custGood, subGood, "renewal", "provider_pre_schedule", "tx_ren_1", c1)
		insertPaidInvoice(custGood, subGood, "renewal", "provider_pre_schedule", "tx_ren_2", c2)
		insertPaidInvoice(custRec, subRec, "renewal", "provider_pre_schedule", "tx_rec_ok", c3.Add(48*time.Hour))

		// Declined attempts already present (what pre-#2074 pulls wrote):
		for _, d := range []struct {
			cust, sub uuid.UUID
			txn       string
			due, at   time.Time
		}{
			{custRec, subRec, "tx_rec_dec", c3, c3.Add(time.Hour)},
			{custLost, subLost, "tx_lost_dec", cLost, cLost.Add(time.Hour)},
		} {
			_, err := tx.Exec(ctx,
				`INSERT INTO `+schema+`.payment_attempts
					(merchant_id, customer_id, psp_id, rail, kind, owner, card_entry, source, observed_via, transaction_id, amount, currency, attempted_at, subscription_id, step, renewal_due_at, outcome, decline_cause, reason, action)
				 VALUES ($1, $2, $3, 'nmi', 'rebill', 'nmi_schedule', 'saved', 'provider_schedule', 'pull', $4, 10000000, 'USD', $5, $6, '', $7, 'declined', 'issuer', 'insufficient_funds', 'retry')`,
				mid.UUID(), d.cust, pspID, d.txn, d.at, d.sub, d.due)
			require.NoError(t, err)
		}
		return nil
	}))

	svc := NewService(database)
	queryForecast := func() (float64, int64) {
		t.Helper()
		plan, verr := ValidateAt(&Query{
			Measures: []string{"expected_rebill_rate", "expected_renewal_revenue"},
			Range:    &QueryRange{Next: "30d"},
			Filters:  map[string][]string{"currency": {"USD"}},
		}, now)
		require.Nil(t, verr)
		res, err := svc.Execute(mctx, plan)
		require.NoError(t, err)
		require.Len(t, res.Rows, 1)
		return res.Rows[0][0].(float64), res.Rows[0][1].(MoneyCell).Amount
	}

	// Before migration 0017: 0 approved / 2 lost -> 0.0 rebill rate, $0 expected renewal revenue!
	rateBefore, revBefore := queryForecast()
	require.InDelta(t, 0.0, rateBefore, 1e-12)
	require.Equal(t, int64(0), revBefore)

	// Run migration 0017 SQL (relocated to test schema), twice to prove idempotency.
	rawSQL, err := fs.ReadFile(postgresmigrations.FS, "0017_backfill_approved_renewal_attempts.up.sql")
	require.NoError(t, err)
	relocated, err := sqlschema.Rewrite(string(rawSQL), schema)
	require.NoError(t, err)
	_, err = rawPool.Exec(ctx, relocated)
	require.NoError(t, err)
	_, err = rawPool.Exec(ctx, relocated)
	require.NoError(t, err)

	// Verify exact attempt counts: 2 declined + 3 backfilled approved = 5 total (initial signup excluded).
	var totalAttempts, approvedAttempts int
	require.NoError(t, rawPool.QueryRow(ctx, `SELECT count(*), count(*) FILTER (WHERE outcome = 'approved') FROM `+schema+`.payment_attempts WHERE merchant_id = $1`, mid.UUID()).Scan(&totalAttempts, &approvedAttempts))
	require.Equal(t, 5, totalAttempts)
	require.Equal(t, 3, approvedAttempts)

	// After migration 0017: 2 approved (subGood c1, c2) + 1 recovered (subRec c3) = 3 paid / 4 closed = 0.75!
	rateAfter, revAfter := queryForecast()
	require.InDelta(t, 0.75, rateAfter, 1e-12)
	require.Equal(t, int64(7_500_000), revAfter)
}
