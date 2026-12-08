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
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/migrate"
	"github.com/open-rails/openrails/internal/modules/invoices/observed"
	"github.com/open-rails/openrails/internal/modules/payments"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
	"github.com/open-rails/openrails/internal/reconcile"
)

type stubForecastMerchantConfig struct{}

func (stubForecastMerchantConfig) MerchantSettings(context.Context, billing.MerchantID) (string, billing.MerchantSettings, error) {
	return "forecast-imported", billing.MerchantSettings{}, nil
}
func (stubForecastMerchantConfig) MerchantMessages(context.Context, billing.MerchantID) (billing.MessageSettings, error) {
	return billing.MessageSettings{}, nil
}
func (stubForecastMerchantConfig) StoredCurrencies(context.Context, billing.MerchantID) ([]billing.PricingUnit, error) {
	return nil, nil
}
func (stubForecastMerchantConfig) MerchantNotifications(context.Context, billing.MerchantID) (*billing.NotificationsConfig, error) {
	return nil, nil
}
func (stubForecastMerchantConfig) MerchantEventNotices(context.Context, billing.MerchantID) (*billing.EventNoticesConfig, error) {
	return nil, nil
}
func (stubForecastMerchantConfig) LoadMerchantConfig(context.Context, billing.MerchantID) error {
	return nil
}

// TestImportedNMIExpectedRenewalRevenueNotZero verifies the full imported NMI
// history -> payment_attempts -> expected_rebill_rate -> expected_renewal_revenue
// pipeline: historical approved renewals recorded alongside declines keep
// expected_rebill_rate accurate instead of collapsing to 0% / $0.
func TestImportedNMIExpectedRenewalRevenueNotZero(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("OPENRAILS_CRITICAL_DSN"))
	if dsn == "" {
		t.Skip("OPENRAILS_CRITICAL_DSN is not set")
	}
	ctx := t.Context()
	rawPool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(rawPool.Close)

	schema := "metrics_imp_fc_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:18]
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	require.NoError(t, migrate.Apply(ctx, rawPool, migrate.Options{Schema: schema, RiverSchema: schema, Logger: logger}))
	t.Cleanup(func() {
		_, _ = rawPool.Exec(context.Background(), fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", pgx.Identifier{schema}.Sanitize()))
	})

	database, err := db.NewWithPGXPool(logger, rawPool, schema)
	require.NoError(t, err)
	require.NoError(t, database.BindInsertOnlyRiver(ctx, schema))
	database.SetMerchantConfig(stubForecastMerchantConfig{})

	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	mid := billing.MerchantID(uuid.New())
	pspID := uuid.New()
	prodID := uuid.New()
	priceID := uuid.New()

	custGood := uuid.New()
	custLost := uuid.New()
	subGood := uuid.New()
	subLost := uuid.New()
	itemGood := uuid.New()

	nextDue := now.Add(15 * 24 * time.Hour)
	cycle1 := nextDue.Add(-720 * time.Hour)     // now - 15d (inside trailing 3m)
	cycle2 := nextDue.Add(-2 * 720 * time.Hour) // now - 45d (inside trailing 3m)
	cycle3 := nextDue.Add(-3 * 720 * time.Hour) // now - 75d (inside trailing 3m, Phase 2b)
	started := now.Add(-180 * 24 * time.Hour)

	_, err = database.DataPool().Exec(ctx, `INSERT INTO billing.merchants (id, slug, status) VALUES ($1, $2, 'active')`, mid.UUID(), "impfc-"+uuid.NewString()[:8])
	require.NoError(t, err)

	mctx := merchant.WithID(ctx, mid)
	err = database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
		txdb := database.NewWithPgxTx(tx)
		q := txdb.Gen(ctx)
		_, err := q.RegisterPSP(ctx, gen.RegisterPSPParams{
			ID: pspID, MerchantID: mid.UUID(), Key: "nmi-live", Rail: "nmi", Environment: "live", AccountID: "gw-impfc",
		})
		require.NoError(t, err)
		_, err = tx.Exec(ctx, `INSERT INTO `+schema+`.products (merchant_id, id, key, display_name, tier_rank, archived) VALUES ($1, $2, 'pro', 'Pro', 0, false)`, mid.UUID(), prodID)
		require.NoError(t, err)
		_, err = tx.Exec(ctx,
			`INSERT INTO `+schema+`.prices (merchant_id, id, key, revision, edits, public_id, product_id, kind, archived, provider_owned, provider_psp_id, provider_snapshot, amount, currency, billing_interval_hours, provider_access_default, created_at, updated_at)
			 VALUES ($1, $2, 'monthly', 1, 0, 'pro_monthly_v1', $3, 'fixed', false, true, $5::uuid, jsonb_build_object('psp_id', ($5::uuid)::text), 10000000, 'USD', 720, true, $4, $4)`,
			mid.UUID(), priceID, prodID, now, pspID)
		require.NoError(t, err)
		for _, c := range []uuid.UUID{custGood, custLost} {
			_, err = tx.Exec(ctx, `INSERT INTO `+schema+`.customers (merchant_id, id) VALUES ($1, $2)`, mid.UUID(), c)
			require.NoError(t, err)
		}
		for _, s := range []struct {
			id, cust uuid.UUID
			ref      string
		}{
			{subGood, custGood, "s_imp_good"},
			{subLost, custLost, "s_imp_lost"},
		} {
			_, err = tx.Exec(ctx,
				`INSERT INTO `+schema+`.subscriptions (merchant_id, id, customer_id, product_id, price_id, status, sync_status, started_at, provider_read_at, rail, collection_policy, card_subscription, rail_subscription_id, psp_id)
				 VALUES ($1, $2, $3, $4, $5, 'active', 'unverified', $6, $7, 'nmi', 'nmi_schedule', true, $8, $9)`,
				mid.UUID(), s.id, s.cust, prodID, priceID, started, now, s.ref, pspID)
			require.NoError(t, err)
			require.NoError(t, observed.AcceptTerms(ctx, txdb, "nmi_subscription:"+s.ref, observed.Terms{
				SubscriptionID: s.id, PriceID: priceID, Amount: 10_000_000, Currency: "USD",
				FromDue: nextDue, Hours: 720,
			}, now))
		}
		_, err = tx.Exec(ctx, `INSERT INTO `+schema+`.psp_sync_state (merchant_id, psp_id, stale_since, read_at) VALUES ($1, $2, NULL, $3)`, mid.UUID(), pspID, now)
		return err
	})
	require.NoError(t, err)

	// Phase 2a: subGood renews twice cleanly; subLost declines at cycle2 (closed lost > 15d before now).
	runBatch := func(subID uuid.UUID, txns []reconcile.RemoteTransaction) {
		t.Helper()
		err := database.RunInMerchantConn(mctx, func(ctx context.Context) error {
			sub, err := subscriptions.NewSubscriptionRepo(database).GetByID(ctx, subID)
			require.NoError(t, err)
			_, err = reconcile.BackfillSubscriptionPayments(ctx, database, sub, txns, now, reconcile.HistoryLookback)
			require.NoError(t, err)
			return reconcile.RecordScheduleAttempts(payments.ObservedVia(ctx, "pull"), database.Gen(ctx), sub, txns)
		})
		require.NoError(t, err)
	}
	runBatch(subGood, []reconcile.RemoteTransaction{
		{TransactionID: "good_c1", SubscriptionID: "s_imp_good", Type: reconcile.TransactionTypeSale, Success: true, AmountCents: 1000, Currency: "USD", OccurredAt: cycle1},
		{TransactionID: "good_c2", SubscriptionID: "s_imp_good", Type: reconcile.TransactionTypeSale, Success: true, AmountCents: 1000, Currency: "USD", OccurredAt: cycle2},
	})
	runBatch(subLost, []reconcile.RemoteTransaction{
		{TransactionID: "lost_c2", SubscriptionID: "s_imp_lost", Type: reconcile.TransactionTypeSale, Success: false, AmountCents: 1000, Currency: "USD", OccurredAt: cycle2.Add(time.Hour), DeclineCode: "200", DeclineReason: "Declined"},
	})

	// Phase 2a settles subGood to active/verified with next renewal in 15 days;
	// Phase 2b then pulls cycle3 (75d ago, still inside the 3-month trailing window).
	require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx,
			`UPDATE `+schema+`.subscriptions SET sync_status = 'verified', current_period_starts_at = $3, current_period_ends_at = $4
			 WHERE merchant_id = $1 AND id = $2`,
			mid.UUID(), subGood, cycle1, nextDue)
		require.NoError(t, err)
		_, err = tx.Exec(ctx,
			`INSERT INTO `+schema+`.subscription_items (merchant_id, id, subscription_id, customer_id, product_id, price_id, quantity, is_primary)
			 VALUES ($1, $2, $3, $4, $5, $6, 1, true)`,
			mid.UUID(), itemGood, subGood, custGood, prodID, priceID)
		require.NoError(t, err)
		_, err = tx.Exec(ctx,
			`INSERT INTO `+schema+`.mrr_log (
				merchant_id, subscription_id, subscription_item_id, customer_id, product_id, price_id,
				change_id, currency, kind, cause, mrr_before, mrr, occurred_at, imported, returned)
			 VALUES ($1, $2, $3, $4, $5, $6, $7, 'USD', 'level', 'subscribed', 0, 10000000, $8, true, false)`,
			mid.UUID(), subGood, itemGood, custGood, prodID, priceID, uuid.New(), started)
		return err
	}))
	runBatch(subGood, []reconcile.RemoteTransaction{
		{TransactionID: "good_c3", SubscriptionID: "s_imp_good", Type: reconcile.TransactionTypeSale, Success: true, AmountCents: 1000, Currency: "USD", OccurredAt: cycle3},
	})

	svc := NewService(database)
	plan, verr := ValidateAt(&Query{
		Measures: []string{"renewals_due", "expected_rebill_rate", "expected_renewal_revenue"},
		Range:    &QueryRange{Next: "30d"},
		Filters:  map[string][]string{"currency": {"USD"}},
	}, now)
	require.Nil(t, verr)

	res, err := svc.Execute(mctx, plan)
	require.NoError(t, err)
	require.Len(t, res.Rows, 1)

	cells := map[string]any{}
	for i, col := range res.Columns {
		cells[col.Name] = res.Rows[0][i]
	}
	renewalsDue, ok := cells["renewals_due"].(MoneyCell)
	require.True(t, ok, "renewals_due must be MoneyCell, got %T (%v)", cells["renewals_due"], cells["renewals_due"])
	require.Equal(t, MoneyCell{Amount: 10_000_000, Scale: 6}, renewalsDue)
	// 3 approved historical renewals / (3 approved + 1 lost) = 0.75 (not 0.0!).
	rebillRate, ok := cells["expected_rebill_rate"].(float64)
	require.True(t, ok, "expected_rebill_rate must be a float64, got %T (%v)", cells["expected_rebill_rate"], cells["expected_rebill_rate"])
	require.InDelta(t, 0.75, rebillRate, 1e-12)

	expectedRev, ok := cells["expected_renewal_revenue"].(MoneyCell)
	require.True(t, ok, "expected_renewal_revenue must be MoneyCell, got %T (%v)", cells["expected_renewal_revenue"], cells["expected_renewal_revenue"])
	require.Equal(t, int64(7_500_000), expectedRev.Amount, "expected_renewal_revenue must be $7.50 ($10 * 0.75), never $0")
}
