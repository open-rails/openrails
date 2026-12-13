//go:build integration

package reconcile

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/migrate"
	"github.com/open-rails/openrails/internal/modules/invoices/observed"
)

func openAppliersConcurrencyDB(t *testing.T, prefix string) (*db.DB, string) {
	t.Helper()
	dsn := strings.TrimSpace(os.Getenv("OPENRAILS_CRITICAL_DSN"))
	if dsn == "" {
		t.Skip("OPENRAILS_CRITICAL_DSN is not set")
	}
	ctx := t.Context()
	rawPool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(rawPool.Close)

	schema := prefix + "_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:18]
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	require.NoError(t, migrate.Apply(ctx, rawPool, migrate.Options{Schema: schema, Logger: logger}))
	t.Cleanup(func() {
		_, _ = rawPool.Exec(context.Background(), fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", pgx.Identifier{schema}.Sanitize()))
	})

	database, err := db.NewWithPGXPool(logger, rawPool, schema)
	require.NoError(t, err)
	return database, schema
}

func TestMaterializeSubscriptionConflictResolvesExistingAndRunsBackfill(t *testing.T) {
	database, schema := openAppliersConcurrencyDB(t, "mat_conf")
	ctx := t.Context()
	mid := billing.MerchantID(uuid.New())
	custID := uuid.New()
	prodID := uuid.New()
	priceID := uuid.New()
	pspID := uuid.New()
	now := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)
	startedAt := now.Add(-48 * time.Hour)
	periodEnd := now.Add(28 * 24 * time.Hour)

	_, err := database.DataPool().Exec(ctx, `INSERT INTO billing.merchants (id, slug, status) VALUES ($1, $2, 'active')`, mid.UUID(), "mat-conf-"+uuid.NewString()[:8])
	require.NoError(t, err)

	mctx := merchant.WithID(ctx, mid)
	require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		if _, err := q.RegisterPSP(ctx, gen.RegisterPSPParams{ID: pspID, MerchantID: mid.UUID(), Key: "nmi-conf", Rail: "nmi", Environment: "test", AccountID: "gw_conf"}); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO `+schema+`.customers (merchant_id, id) VALUES ($1, $2)`, mid.UUID(), custID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO `+schema+`.products (merchant_id, id, key, display_name, tier_rank, archived) VALUES ($1, $2, 'pro', 'Pro', 0, false)`, mid.UUID(), prodID); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO `+schema+`.prices (merchant_id, id, product_id, key, kind, currency, amount, billing_interval_hours, archived, revision, public_id, edits) VALUES ($1, $2, $3, 'pro-monthly', 'fixed', 'USD', 10000000, 720, false, 1, 'prc_conf_1', 0)`, mid.UUID(), priceID, prodID)
		return err
	}))

	writer := &PGLocalWriter{DB: database, Now: func() time.Time { return now }}
	baseAction := MaterializeSubscriptionAction{
		Provider:           ProviderNMI,
		Rail:               string(models.RailNMI),
		PspID:              pspID,
		RailSubscriptionID: "sub_conflict_1",
		CustomerID:         custID,
		PriceID:            priceID,
		ProductID:          prodID,
		Status:             models.StatusActive,
		StartedAt:          startedAt,
		StartStated:        true,
		PeriodStartsAt:     &startedAt,
		PeriodEndsAt:       &periodEnd,
	}

	// 1. Concurrent materialization of the same schedule must never fail with 23505;
	// exactly one caller gets Created=true, the other gets Created=false with the
	// same real SubscriptionID.
	const workers = 4
	results := make([]MaterializeResult, workers)
	errs := make([]error, workers)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range workers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			results[idx], errs[idx] = writer.MaterializeSubscription(mctx, baseAction)
		}(i)
	}
	close(start)
	wg.Wait()

	createdCount := 0
	var subID uuid.UUID
	for i := range workers {
		require.NoError(t, errs[i], "concurrent MaterializeSubscription must never error with 23505")
		require.NotEqual(t, uuid.Nil, results[i].SubscriptionID, "every caller must receive the real SubscriptionID")
		if subID == uuid.Nil {
			subID = results[i].SubscriptionID
		} else {
			require.Equal(t, subID, results[i].SubscriptionID)
		}
		if results[i].Created {
			createdCount++
		}
	}
	require.Equal(t, 1, createdCount, "exactly one concurrent caller must report Created=true")

	// 2. Subsequent MaterializeSubscription with Backfill on an already-materialized
	// subscription must still resolve SubscriptionID (Created=false) and run Backfill
	// idempotently.
	require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
		return observed.AcceptTerms(ctx, database.NewWithPgxTx(tx), "nmi_subscription:sub_conflict_1", observed.Terms{
			SubscriptionID: subID,
			PriceID:        priceID,
			Amount:         10_000_000,
			Currency:       "USD",
			FromDue:        startedAt,
			Hours:          720,
		}, now)
	}))
	withBackfill := baseAction
	withBackfill.Backfill = &BackfillPaymentAction{
		Rail:          string(models.RailNMI),
		PspID:         &pspID,
		CustomerID:    custID,
		PriceID:       priceID,
		TransactionID: "9000012345",
		AmountCents:   1000,
		Currency:      "USD",
		PurchasedAt:   startedAt,
		NextBillingAt: &periodEnd,
	}
	res2, err := writer.MaterializeSubscription(mctx, withBackfill)
	require.NoError(t, err)
	require.False(t, res2.Created)
	require.Equal(t, subID, res2.SubscriptionID)
	require.True(t, res2.PaymentBackfilled, "backfill must run even when subscription already existed")

	// Repeating the same call is idempotent (PaymentBackfilled=false).
	res3, err := writer.MaterializeSubscription(mctx, withBackfill)
	require.NoError(t, err)
	require.False(t, res3.Created)
	require.Equal(t, subID, res3.SubscriptionID)
	require.False(t, res3.PaymentBackfilled)

	// 3. Missing price returns Created=false and SubscriptionID=uuid.Nil cleanly.
	missingPrice := baseAction
	missingPrice.RailSubscriptionID = "sub_missing_price"
	missingPrice.PriceID = uuid.New()
	resMissing, err := writer.MaterializeSubscription(mctx, missingPrice)
	require.NoError(t, err)
	require.False(t, resMissing.Created)
	require.Equal(t, uuid.Nil, resMissing.SubscriptionID)
}

func TestMaterializeWatermarksMonotonic(t *testing.T) {
	database, _ := openAppliersConcurrencyDB(t, "wm_mono")
	ctx := t.Context()
	mid := billing.MerchantID(uuid.New())
	pspID := uuid.New()

	_, err := database.DataPool().Exec(ctx, `INSERT INTO billing.merchants (id, slug, status) VALUES ($1, $2, 'active')`, mid.UUID(), "wm-mono-"+uuid.NewString()[:8])
	require.NoError(t, err)
	mctx := merchant.WithID(ctx, mid)
	require.NoError(t, database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
		_, err := gen.New(tx).RegisterPSP(ctx, gen.RegisterPSPParams{
			ID: pspID, MerchantID: mid.UUID(), Key: "nmi-wm", Rail: "nmi", Environment: "live", AccountID: "gw_wm",
		})
		return err
	}))

	t1 := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	t2 := time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC)
	t3 := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)

	require.NoError(t, database.RunInMerchantConn(mctx, func(ctx context.Context) error {
		q := database.Gen(ctx)

		// UpsertPSPHistoryMark: monotonic backward (LEAST) for both history and history_rows.
		require.NoError(t, q.UpsertPSPHistoryMark(ctx, gen.UpsertPSPHistoryMarkParams{
			MerchantID: mid.UUID(), PspID: pspID, EventDomain: HistoryCursor, WatermarkAt: t2,
		}))
		got, err := q.GetPSPHistoryMark(ctx, gen.GetPSPHistoryMarkParams{MerchantID: mid.UUID(), PspID: pspID, EventDomain: HistoryCursor})
		require.NoError(t, err)
		require.True(t, got.Equal(t2))

		// Later timestamp must NOT move history_watermark_at forward.
		require.NoError(t, q.UpsertPSPHistoryMark(ctx, gen.UpsertPSPHistoryMarkParams{
			MerchantID: mid.UUID(), PspID: pspID, EventDomain: HistoryCursor, WatermarkAt: t3,
		}))
		got, err = q.GetPSPHistoryMark(ctx, gen.GetPSPHistoryMarkParams{MerchantID: mid.UUID(), PspID: pspID, EventDomain: HistoryCursor})
		require.NoError(t, err)
		require.True(t, got.Equal(t2), "history_watermark_at must stay at %s, got %s", t2, got)

		// Earlier timestamp moves history_watermark_at backward.
		require.NoError(t, q.UpsertPSPHistoryMark(ctx, gen.UpsertPSPHistoryMarkParams{
			MerchantID: mid.UUID(), PspID: pspID, EventDomain: HistoryCursor, WatermarkAt: t1,
		}))
		got, err = q.GetPSPHistoryMark(ctx, gen.GetPSPHistoryMarkParams{MerchantID: mid.UUID(), PspID: pspID, EventDomain: HistoryCursor})
		require.NoError(t, err)
		require.True(t, got.Equal(t1), "history_watermark_at must move backward to %s, got %s", t1, got)

		// Setting history_rows on an existing row where history_rows_watermark_at is NULL
		// must populate history_rows_watermark_at without clobbering history_watermark_at.
		require.NoError(t, q.UpsertPSPHistoryMark(ctx, gen.UpsertPSPHistoryMarkParams{
			MerchantID: mid.UUID(), PspID: pspID, EventDomain: HistoryRows, WatermarkAt: t2,
		}))
		gotRows, err := q.GetPSPHistoryMark(ctx, gen.GetPSPHistoryMarkParams{MerchantID: mid.UUID(), PspID: pspID, EventDomain: HistoryRows})
		require.NoError(t, err)
		require.True(t, gotRows.Equal(t2))
		got, err = q.GetPSPHistoryMark(ctx, gen.GetPSPHistoryMarkParams{MerchantID: mid.UUID(), PspID: pspID, EventDomain: HistoryCursor})
		require.NoError(t, err)
		require.True(t, got.Equal(t1))

		// history_rows_watermark_at is also monotonic backward.
		require.NoError(t, q.UpsertPSPHistoryMark(ctx, gen.UpsertPSPHistoryMarkParams{
			MerchantID: mid.UUID(), PspID: pspID, EventDomain: HistoryRows, WatermarkAt: t3,
		}))
		gotRows, err = q.GetPSPHistoryMark(ctx, gen.GetPSPHistoryMarkParams{MerchantID: mid.UUID(), PspID: pspID, EventDomain: HistoryRows})
		require.NoError(t, err)
		require.True(t, gotRows.Equal(t2))
		require.NoError(t, q.UpsertPSPHistoryMark(ctx, gen.UpsertPSPHistoryMarkParams{
			MerchantID: mid.UUID(), PspID: pspID, EventDomain: HistoryRows, WatermarkAt: t1,
		}))
		gotRows, err = q.GetPSPHistoryMark(ctx, gen.GetPSPHistoryMarkParams{MerchantID: mid.UUID(), PspID: pspID, EventDomain: HistoryRows})
		require.NoError(t, err)
		require.True(t, gotRows.Equal(t1))

		// UpsertPSPRosterMark: monotonic forward (GREATEST).
		require.NoError(t, q.UpsertPSPRosterMark(ctx, gen.UpsertPSPRosterMarkParams{MerchantID: mid.UUID(), PspID: pspID, WatermarkAt: t2}))
		require.NoError(t, q.UpsertPSPRosterMark(ctx, gen.UpsertPSPRosterMarkParams{MerchantID: mid.UUID(), PspID: pspID, WatermarkAt: t1}))
		gotRoster, err := q.GetPSPRosterMark(ctx, gen.GetPSPRosterMarkParams{MerchantID: mid.UUID(), PspID: pspID})
		require.NoError(t, err)
		require.True(t, gotRoster.Equal(t2), "roster_watermark_at must not regress to %s, got %s", t1, gotRoster)
		require.NoError(t, q.UpsertPSPRosterMark(ctx, gen.UpsertPSPRosterMarkParams{MerchantID: mid.UUID(), PspID: pspID, WatermarkAt: t3}))
		gotRoster, err = q.GetPSPRosterMark(ctx, gen.GetPSPRosterMarkParams{MerchantID: mid.UUID(), PspID: pspID})
		require.NoError(t, err)
		require.True(t, gotRoster.Equal(t3), "roster_watermark_at must advance to %s, got %s", t3, gotRoster)

		// UpsertPSPRefreshWatermark: monotonic forward (GREATEST).
		require.NoError(t, q.UpsertPSPRefreshWatermark(ctx, gen.UpsertPSPRefreshWatermarkParams{MerchantID: mid.UUID(), PspID: pspID, WatermarkAt: t2}))
		require.NoError(t, q.UpsertPSPRefreshWatermark(ctx, gen.UpsertPSPRefreshWatermarkParams{MerchantID: mid.UUID(), PspID: pspID, WatermarkAt: t1}))
		gotEvents, err := q.GetPSPRefreshWatermark(ctx, gen.GetPSPRefreshWatermarkParams{MerchantID: mid.UUID(), PspID: pspID})
		require.NoError(t, err)
		require.True(t, gotEvents.Equal(t2), "events_watermark_at must not regress to %s, got %s", t1, gotEvents)
		require.NoError(t, q.UpsertPSPRefreshWatermark(ctx, gen.UpsertPSPRefreshWatermarkParams{MerchantID: mid.UUID(), PspID: pspID, WatermarkAt: t3}))
		gotEvents, err = q.GetPSPRefreshWatermark(ctx, gen.GetPSPRefreshWatermarkParams{MerchantID: mid.UUID(), PspID: pspID})
		require.NoError(t, err)
		require.True(t, gotEvents.Equal(t3), "events_watermark_at must advance to %s, got %s", t3, gotEvents)
		return nil
	}))
}
