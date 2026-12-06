package riverjobs

import (
	"context"
	"log/slog"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/reconcile"
)

type watermarkStubTx struct {
	pgx.Tx
	upsertCalls atomic.Int32
}

func (t *watermarkStubTx) Begin(context.Context) (pgx.Tx, error) { return t, nil }
func (t *watermarkStubTx) Commit(context.Context) error          { return nil }
func (t *watermarkStubTx) Rollback(context.Context) error        { return nil }

func (t *watermarkStubTx) Exec(_ context.Context, sql string, _ ...any) (pgconn.CommandTag, error) {
	if strings.Contains(sql, "UpsertPSPRefreshWatermark") || strings.Contains(sql, "psp_refresh_watermarks") {
		t.upsertCalls.Add(1)
	}
	return pgconn.NewCommandTag("INSERT 0 1"), nil
}

func TestAdvanceObservationWatermarkRespectsPaginationTruncation(t *testing.T) {
	now := time.Date(2026, time.December, 6, 12, 0, 0, 0, time.UTC)
	since := now.Add(-6 * time.Hour)
	until := now
	mid := uuid.New()
	pspID := uuid.New()

	t.Run("truncated Solana window does not advance watermark", func(t *testing.T) {
		stub := &watermarkStubTx{}
		w := &ProviderRefreshWorker{DB: db.NewWithPgxTx(slog.Default(), stub), Log: slog.Default()}
		var out providerRefreshProviderResult
		rep := &reconcile.ProviderReport{
			Provider: reconcile.ProviderSolana,
			Coverage: reconcile.SnapshotCoverage{
				TransactionsPaginatedComplete: false,
				TransactionWindowSince:        &since,
				TransactionWindowUntil:        &until,
			},
		}

		advanced := w.advanceObservationWatermark(t.Context(), mid, reconcile.ProviderSolana, pspID, since, until, rep, &out)
		require.False(t, advanced)
		require.Equal(t, int32(0), stub.upsertCalls.Load(), "truncated Solana window must NOT advance psp_refresh_watermarks")
		require.Equal(t, 1, out.ProviderErrors)
		require.Equal(t, 0, out.WatermarkErrors)
	})

	t.Run("complete Solana window advances watermark", func(t *testing.T) {
		stub := &watermarkStubTx{}
		w := &ProviderRefreshWorker{DB: db.NewWithPgxTx(slog.Default(), stub), Log: slog.Default()}
		var out providerRefreshProviderResult
		rep := &reconcile.ProviderReport{
			Provider: reconcile.ProviderSolana,
			Coverage: reconcile.SnapshotCoverage{
				TransactionsPaginatedComplete: true,
				TransactionWindowSince:        &since,
				TransactionWindowUntil:        &until,
			},
		}

		advanced := w.advanceObservationWatermark(t.Context(), mid, reconcile.ProviderSolana, pspID, since, until, rep, &out)
		require.True(t, advanced)
		require.Equal(t, int32(1), stub.upsertCalls.Load())
		require.Equal(t, 0, out.ProviderErrors)
		require.Equal(t, 0, out.WatermarkErrors)
	})

	t.Run("rail without declared window coverage preserves watermark advancement", func(t *testing.T) {
		stub := &watermarkStubTx{}
		w := &ProviderRefreshWorker{DB: db.NewWithPgxTx(slog.Default(), stub), Log: slog.Default()}
		var out providerRefreshProviderResult
		rep := &reconcile.ProviderReport{
			Provider: reconcile.ProviderCCBill,
			Coverage: reconcile.SnapshotCoverage{},
		}

		advanced := w.advanceObservationWatermark(t.Context(), mid, reconcile.ProviderCCBill, pspID, since, until, rep, &out)
		require.True(t, advanced)
		require.Equal(t, int32(1), stub.upsertCalls.Load())
		require.Equal(t, 0, out.ProviderErrors)
	})
}
