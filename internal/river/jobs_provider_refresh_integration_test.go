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
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/migrate"
	"github.com/open-rails/openrails/internal/reconcile"
)

func TestAdvanceObservationWatermarkRespectsPaginationTruncation(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("OPENRAILS_CRITICAL_DSN"))
	if dsn == "" {
		t.Skip("OPENRAILS_CRITICAL_DSN is not set")
	}
	ctx := t.Context()
	rawPool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(rawPool.Close)

	schema := "river_wm_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	require.NoError(t, migrate.Apply(ctx, rawPool, migrate.Options{Schema: schema, Logger: logger}))
	t.Cleanup(func() {
		_, _ = rawPool.Exec(context.Background(), fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", pgx.Identifier{schema}.Sanitize()))
	})

	database, err := db.NewWithPGXPool(logger, rawPool, schema)
	require.NoError(t, err)

	now := time.Date(2026, time.December, 6, 12, 0, 0, 0, time.UTC)
	since := now.Add(-6 * time.Hour)
	until := now
	mid := uuid.New()
	solPSPID := uuid.New()
	ccbillPSPID := uuid.New()

	_, err = database.DataPool().Exec(ctx,
		`INSERT INTO billing.merchants (id, slug, status) VALUES ($1, $2, 'active')`,
		mid, "wm-"+mid.String()[:8])
	require.NoError(t, err)
	_, err = database.DataPool().Exec(ctx,
		`INSERT INTO billing.psps (id, merchant_id, key, rail, environment, account_id)
		 VALUES ($1, $2, 'solana', 'solana', 'devnet', 'So11111111111111111111111111111111111111112'),
		        ($3, $2, 'ccbill', 'ccbill', 'sandbox', '999999')`,
		solPSPID, mid, ccbillPSPID)
	require.NoError(t, err)

	w := &ProviderRefreshWorker{DB: database, Log: logger}

	readWatermark := func(pspID uuid.UUID) (time.Time, bool) {
		t.Helper()
		var wm time.Time
		err := database.DataPool().QueryRow(ctx,
			`SELECT events_watermark_at FROM billing.psp_sync_state WHERE merchant_id = $1 AND psp_id = $2 AND events_watermark_at IS NOT NULL`,
			mid, pspID).Scan(&wm)
		if err == pgx.ErrNoRows {
			return time.Time{}, false
		}
		require.NoError(t, err)
		return wm, true
	}

	t.Run("truncated Solana window does not advance watermark", func(t *testing.T) {
		var out providerRefreshProviderResult
		rep := &reconcile.ProviderReport{
			Provider: reconcile.ProviderSolana,
			Coverage: reconcile.SnapshotCoverage{
				TransactionsPaginatedComplete: false,
				TransactionWindowSince:        &since,
				TransactionWindowUntil:        &until,
			},
		}

		advanced := w.advanceObservationWatermark(ctx, mid, reconcile.ProviderSolana, solPSPID, since, until, rep, &out)
		require.False(t, advanced)
		require.Equal(t, 1, out.ProviderErrors)
		require.Equal(t, 0, out.WatermarkErrors)
		_, ok := readWatermark(solPSPID)
		require.False(t, ok, "truncated Solana window must NOT advance psp_sync_state.events_watermark_at")
	})

	t.Run("complete Solana window advances watermark", func(t *testing.T) {
		var out providerRefreshProviderResult
		rep := &reconcile.ProviderReport{
			Provider: reconcile.ProviderSolana,
			Coverage: reconcile.SnapshotCoverage{
				TransactionsPaginatedComplete: true,
				TransactionWindowSince:        &since,
				TransactionWindowUntil:        &until,
			},
		}

		advanced := w.advanceObservationWatermark(ctx, mid, reconcile.ProviderSolana, solPSPID, since, until, rep, &out)
		require.True(t, advanced)
		require.Equal(t, 0, out.ProviderErrors)
		require.Equal(t, 0, out.WatermarkErrors)
		wm, ok := readWatermark(solPSPID)
		require.True(t, ok)
		require.True(t, wm.Equal(until))
	})

	t.Run("rail without declared window coverage preserves watermark advancement", func(t *testing.T) {
		var out providerRefreshProviderResult
		rep := &reconcile.ProviderReport{
			Provider: reconcile.ProviderCCBill,
			Coverage: reconcile.SnapshotCoverage{},
		}

		advanced := w.advanceObservationWatermark(ctx, mid, reconcile.ProviderCCBill, ccbillPSPID, since, until, rep, &out)
		require.True(t, advanced)
		require.Equal(t, 0, out.ProviderErrors)
		require.Equal(t, 0, out.WatermarkErrors)
		wm, ok := readWatermark(ccbillPSPID)
		require.True(t, ok)
		require.True(t, wm.Equal(until))
	})
}
