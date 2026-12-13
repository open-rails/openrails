//go:build integration

package reconcile

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jonboulle/clockwork"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/rails"
)

func TestSettleHotWindowReconcilesParkedPausedNMISchedules(t *testing.T) {
	ctx, database, pool, schema, mid := setupMirrorTestDB(t)
	pspID := seedMirrorPSP(t, ctx, pool, schema, mid, "nmi-paused-hw", "nmi", "live", "gw-paused-hw")
	tbl := func(name string) string { return pgx.Identifier{schema, name}.Sanitize() }

	now := time.Date(2026, 12, 13, 1, 0, 0, 0, time.UTC)
	readAt := now.Add(-2 * time.Hour)
	started := now.Add(-120 * 24 * time.Hour)

	prodID := uuid.New()
	priceMonthly := uuid.New()
	priceYearly := uuid.New()

	_, err := pool.Exec(ctx,
		`INSERT INTO `+tbl("products")+` (merchant_id, id, key, display_name, tier_rank, archived, entitlements)
		 VALUES ($1, $2, 'pro', 'Pro', 1, false, ARRAY['pro:member'])`,
		mid.UUID(), prodID)
	require.NoError(t, err)
	_, err = pool.Exec(ctx,
		`INSERT INTO `+tbl("prices")+` (merchant_id, id, product_id, key, public_id, kind, amount, currency, billing_interval_hours, provider_owned, provider_psp_id, provider_snapshot, provider_access_default, archived, revision, edits)
		 VALUES ($1, $2, $4, 'monthly', 'price_m', 'fixed', 20000000, 'USD', 720, true, $5, jsonb_build_object('psp_id', ($5::uuid)::text), true, false, 1, 0),
		        ($1, $3, $4, 'yearly', 'price_y', 'fixed', 200000000, 'USD', 8760, true, $5, jsonb_build_object('psp_id', ($5::uuid)::text), true, false, 1, 0)`,
		mid.UUID(), priceMonthly, priceYearly, prodID, pspID)
	require.NoError(t, err)

	seedPaused := func(ref string, priceID uuid.UUID, intervalDays int, attempts int, lastErr *string) uuid.UUID {
		t.Helper()
		custID := uuid.New()
		subID := uuid.New()
		_, err := pool.Exec(ctx, `INSERT INTO `+tbl("customers")+` (merchant_id, id) VALUES ($1, $2)`, mid.UUID(), custID)
		require.NoError(t, err)
		_, err = pool.Exec(ctx,
			`INSERT INTO `+tbl("subscriptions")+` (merchant_id, id, customer_id, product_id, price_id, psp_id, rail, collection_policy, card_subscription, rail_subscription_id, status, started_at, provider_read_at, provider_access_default_snapshot)
			 VALUES ($1, $2, $3, $4, $5, $6, 'nmi', 'nmi_schedule', true, $7, 'active', $8, $9, true)`,
			mid.UUID(), subID, custID, prodID, priceID, pspID, ref, started, readAt)
		require.NoError(t, err)
		_, err = pool.Exec(ctx,
			`INSERT INTO `+tbl("provider_schedules")+` (merchant_id, psp_id, rail, rail_subscription_id, status, raw_status, interval_days, observed_at, observation_source)
			 VALUES ($1, $2, 'nmi', $3, 'paused', 'paused', $4, $5, 'roster')`,
			mid.UUID(), pspID, ref, intervalDays, readAt)
		require.NoError(t, err)
		if attempts > 0 {
			_, err = pool.Exec(ctx,
				`INSERT INTO `+tbl("psp_reads")+` (merchant_id, subscription_id, psp_id, reasons, due_at, attempts, last_read_at, last_error)
				 VALUES ($1, $2, $3, ARRAY['unverified'], $4, $5, $6, $7)`,
				mid.UUID(), subID, pspID, now.Add(time.Hour), attempts, readAt, lastErr)
			require.NoError(t, err)
		}
		return subID
	}

	errMsg := "gateway read failed"
	subPausedParked := seedPaused("sched_paused_parked", priceMonthly, 30, 1, nil)
	subPausedFresh := seedPaused("sched_paused_fresh", priceMonthly, 30, 0, nil)
	subPausedErrored := seedPaused("sched_paused_errored", priceMonthly, 30, 2, &errMsg)
	subPausedYearly := seedPaused("sched_paused_yearly", priceYearly, 365, 1, nil)

	// Mark Phase 2a hot window crossed (now - 35d): covers monthly (30d) but not yearly (365d).
	mctx := merchant.WithID(ctx, mid)
	require.NoError(t, database.RunInMerchantConn(mctx, func(ctx context.Context) error {
		return database.Gen(ctx).UpsertPSPHistoryMark(ctx, gen.UpsertPSPHistoryMarkParams{
			MerchantID: mid.UUID(), PspID: pspID, EventDomain: HistoryCursor, WatermarkAt: now.Add(-HotHistoryWindow),
		})
	}))

	v := &Verifier{
		DB:    database,
		Clock: clockwork.NewFakeClockAt(now),
		Log:   slog.New(slog.NewTextHandler(io.Discard, nil)),
		Builder: MerchantFetcherBuilder{
			Rails: rails.DefaultStatic(),
		},
	}
	v.init()

	settledCount, hadDeferred, err := v.settleHotWindowSubscriptions(mctx, mid, pspID, now)
	require.NoError(t, err)
	require.Equal(t, 2, settledCount, "both parked and unparked monthly paused schedules must settle at hot window")
	require.True(t, hadDeferred)

	subStatus := func(id uuid.UUID) string {
		var s string
		require.NoError(t, pool.QueryRow(ctx, `SELECT status FROM `+tbl("subscriptions")+` WHERE merchant_id = $1 AND id = $2`, mid.UUID(), id).Scan(&s))
		return s
	}
	readCount := func(id uuid.UUID) int {
		var n int
		require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM `+tbl("psp_reads")+` WHERE merchant_id = $1 AND subscription_id = $2`, mid.UUID(), id).Scan(&n))
		return n
	}

	require.Equal(t, "ended", subStatus(subPausedParked))
	require.Equal(t, "ended", subStatus(subPausedFresh))
	require.Zero(t, readCount(subPausedParked), "settled paused schedule must delete its psp_reads row")
	require.Zero(t, readCount(subPausedFresh))

	// Errored row must stay excluded and untouched.
	require.Equal(t, "active", subStatus(subPausedErrored))
	require.Equal(t, 1, readCount(subPausedErrored))

	// Yearly paused schedule cannot settle yet at -35d, and must not re-bump attempts.
	require.Equal(t, "active", subStatus(subPausedYearly))
	var yearlyAttempts int
	require.NoError(t, pool.QueryRow(ctx, `SELECT attempts FROM `+tbl("psp_reads")+` WHERE merchant_id = $1 AND subscription_id = $2`, mid.UUID(), subPausedYearly).Scan(&yearlyAttempts))
	require.Equal(t, 1, yearlyAttempts, "already-parked uncovered yearly row must not re-bump attempts")

	// Running again at -35d with no new coverage must not report hadDeferred (avoids CatchUp spam).
	settledAgain, hadDeferredAgain, err := v.settleHotWindowSubscriptions(mctx, mid, pspID, now)
	require.NoError(t, err)
	require.Zero(t, settledAgain)
	require.False(t, hadDeferredAgain)

	// Once Phase 2b history crosses -370d, the parked yearly paused schedule settles and clears psp_reads.
	require.NoError(t, database.RunInMerchantConn(mctx, func(ctx context.Context) error {
		return database.Gen(ctx).UpsertPSPHistoryMark(ctx, gen.UpsertPSPHistoryMarkParams{
			MerchantID: mid.UUID(), PspID: pspID, EventDomain: HistoryCursor, WatermarkAt: now.Add(-370 * 24 * time.Hour),
		})
	}))
	settledYearly, hadDeferredYearly, err := v.settleHotWindowSubscriptions(mctx, mid, pspID, now)
	require.NoError(t, err)
	require.Equal(t, 1, settledYearly)
	require.True(t, hadDeferredYearly)
	require.Equal(t, "ended", subStatus(subPausedYearly))
	require.Zero(t, readCount(subPausedYearly))
}
