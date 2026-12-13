//go:build integration

package incidents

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
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/migrate"
)

func testIncidentsPostgres(t *testing.T, prefix string) (*db.DB, string) {
	t.Helper()
	dsn := strings.TrimSpace(os.Getenv("OPENRAILS_CRITICAL_DSN"))
	if dsn == "" {
		t.Skip("OPENRAILS_CRITICAL_DSN is not set")
	}
	ctx := t.Context()
	rawPool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(rawPool.Close)

	schema := prefix + "_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:20]
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	require.NoError(t, migrate.Apply(ctx, rawPool, migrate.Options{Schema: schema, Logger: logger}))
	t.Cleanup(func() {
		_, _ = rawPool.Exec(context.Background(), fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", pgx.Identifier{schema}.Sanitize()))
	})

	database, err := db.NewWithPGXPool(logger, rawPool, schema)
	require.NoError(t, err)
	return database, schema
}

type capturedRecord struct {
	level slog.Level
	msg   string
	attrs map[string]any
}

type captureHandler struct {
	mu      sync.Mutex
	records []capturedRecord
}

func (h *captureHandler) Enabled(context.Context, slog.Level) bool { return true }
func (h *captureHandler) Handle(_ context.Context, r slog.Record) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	attrs := map[string]any{}
	r.Attrs(func(a slog.Attr) bool {
		attrs[a.Key] = a.Value.Any()
		return true
	})
	h.records = append(h.records, capturedRecord{level: r.Level, msg: r.Message, attrs: attrs})
	return nil
}
func (h *captureHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *captureHandler) WithGroup(string) slog.Handler      { return h }

func TestAntiMutingReopenAndWakeOnNewItems(t *testing.T) {
	database, _ := testIncidentsPostgres(t, "inc_antimute")
	ctx := t.Context()
	mid := billing.MerchantID(uuid.New())

	_, err := database.DataPool().Exec(ctx,
		`INSERT INTO billing.merchants (id, slug, status) VALUES ($1, $2, 'active')`,
		mid.UUID(), "inc-"+uuid.NewString()[:8])
	require.NoError(t, err)

	mctx := merchant.WithID(ctx, mid)
	require.NoError(t, database.RunInMerchantConn(mctx, func(ctx context.Context) error {
		q := database.Gen(ctx)

		// 1. Single-item (default key) incident dismissed and re-raised with no items stays dismissed.
		singleIn := Incident{
			Merchant: mid.UUID(),
			Type:     DriftTermsMismatch,
			Subject:  "sub-single-1",
			Action:   "original action",
			Evidence: []byte(`{"step":1}`),
		}
		single, err := Raise(ctx, q, singleIn)
		require.NoError(t, err)
		require.Equal(t, StateOpen, single.State)

		single, err = Close(ctx, q, mid.UUID(), single.ID, StateDismissed, "op@test", "expected terms")
		require.NoError(t, err)
		require.Equal(t, StateDismissed, single.State)

		singleAgain, err := Raise(ctx, q, Incident{
			Merchant: mid.UUID(),
			Type:     DriftTermsMismatch,
			Subject:  "sub-single-1",
			Action:   "updated action",
			Evidence: []byte(`{"step":2}`),
		})
		require.NoError(t, err)
		require.Equal(t, StateDismissed, singleAgain.State, "single-item default-key re-raise must stay dismissed")
		require.EqualValues(t, 1, singleAgain.Episode)
		require.NotNil(t, singleAgain.ResolvedAt)
		require.NotNil(t, singleAgain.ResolvedBy)
		require.Equal(t, "expected terms", *singleAgain.Reason)
		require.Equal(t, "original action", *singleAgain.Action)

		// 2. Multi-item rolled-up incident: same-key re-raise stays dismissed; brand-new unseen key reopens.
		rolledIn := Incident{
			Merchant: mid.UUID(),
			Type:     ProviderUnapplied,
			Subject:  "psp_read_unreadable",
			Action:   "initial unreadable",
			Evidence: []byte(`{"count":2}`),
		}
		rolled, err := Raise(ctx, q, rolledIn,
			Item{Key: "sub:1", Body: []byte(`{"sub":"1"}`)},
			Item{Key: "sub:2", Body: []byte(`{"sub":"2"}`)},
		)
		require.NoError(t, err)
		require.Equal(t, StateOpen, rolled.State)

		rolled, err = Close(ctx, q, mid.UUID(), rolled.ID, StateDismissed, "op@test", "known legacy failures")
		require.NoError(t, err)
		require.Equal(t, StateDismissed, rolled.State)

		// Same keys recurring -> stays dismissed.
		rolledSame, err := Raise(ctx, q, rolledIn, Item{Key: "sub:1", Body: []byte(`{"sub":"1"}`)})
		require.NoError(t, err)
		require.Equal(t, StateDismissed, rolledSame.State, "same-key re-raise must respect dismissal")
		require.EqualValues(t, 1, rolledSame.Episode)

		// Brand-new unseen open item -> MUST reopen with updated action/evidence/severity and cleared dismissal metadata.
		rolledReopened, err := Raise(ctx, q, Incident{
			Merchant: mid.UUID(),
			Type:     ProviderUnapplied,
			Subject:  "psp_read_unreadable",
			Severity: High,
			Action:   "new unreadable payment arrived",
			Evidence: []byte(`{"count":3}`),
		}, Item{Key: "sub:3", Body: []byte(`{"sub":"3"}`)})
		require.NoError(t, err)
		require.Equal(t, StateOpen, rolledReopened.State, "brand-new item must reopen dismissed rolled-up incident")
		require.EqualValues(t, 2, rolledReopened.Episode)
		require.Equal(t, string(High), rolledReopened.Severity)
		require.Nil(t, rolledReopened.ResolvedAt)
		require.Nil(t, rolledReopened.ResolvedBy)
		require.Nil(t, rolledReopened.Reason)
		require.NotNil(t, rolledReopened.Action)
		require.Equal(t, "new unreadable payment arrived", *rolledReopened.Action)
		require.JSONEq(t, `{"count":3}`, string(rolledReopened.Evidence))

		// 3. Open rolled-up incident with acknowledged_at + snoozed_until:
		//    - Same-key re-raise preserves ack and snooze.
		//    - Cleared-only unseen key preserves ack and snooze.
		//    - Brand-new unseen open key clears acknowledged_at, acknowledged_by, and snoozed_until without bumping episode.
		midPtr := mid.UUID()
		acked, err := q.AcknowledgeIncidents(ctx, gen.AcknowledgeIncidentsParams{
			Actor: "op@test", Ids: []uuid.UUID{rolledReopened.ID}, MerchantID: &midPtr,
		})
		require.NoError(t, err)
		require.Len(t, acked, 1)
		require.NotNil(t, acked[0].AcknowledgedAt)
		require.NotNil(t, acked[0].AcknowledgedBy)

		until := time.Now().UTC().Add(24 * time.Hour)
		snoozed, err := q.SnoozeIncidents(ctx, gen.SnoozeIncidentsParams{
			Until: &until, Ids: []uuid.UUID{rolledReopened.ID}, MerchantID: &midPtr,
		})
		require.NoError(t, err)
		require.Len(t, snoozed, 1)
		require.NotNil(t, snoozed[0].SnoozedUntil)

		// Re-raise with already-seen key -> stays acknowledged and snoozed.
		stillAcked, err := Raise(ctx, q, rolledIn, Item{Key: "sub:3", Body: []byte(`{"sub":"3"}`)})
		require.NoError(t, err)
		require.Equal(t, StateOpen, stillAcked.State)
		require.EqualValues(t, 2, stillAcked.Episode)
		require.NotNil(t, stillAcked.AcknowledgedAt, "same-key re-raise must not clear acknowledgement")
		require.NotNil(t, stillAcked.AcknowledgedBy)
		require.NotNil(t, stillAcked.SnoozedUntil, "same-key re-raise must not clear snooze")

		// Raise with cleared-only unseen item -> stays acknowledged and snoozed.
		stillAcked2, err := Raise(ctx, q, rolledIn, Item{Key: "sub:cleared", Cleared: true})
		require.NoError(t, err)
		require.NotNil(t, stillAcked2.AcknowledgedAt)
		require.NotNil(t, stillAcked2.SnoozedUntil)

		// Raise with brand-new unseen open item -> clears ack and snooze while preserving episode.
		woken, err := Raise(ctx, q, rolledIn, Item{Key: "sub:4", Body: []byte(`{"sub":"4"}`)})
		require.NoError(t, err)
		require.Equal(t, StateOpen, woken.State)
		require.EqualValues(t, 2, woken.Episode, "waking an open incident must not bump episode")
		require.Nil(t, woken.AcknowledgedAt, "brand-new item must clear acknowledged_at")
		require.Nil(t, woken.AcknowledgedBy, "brand-new item must clear acknowledged_by")
		require.Nil(t, woken.SnoozedUntil, "brand-new item must clear snoozed_until")
		return nil
	}))
}

func TestOverflowEscalationOnItemCap(t *testing.T) {
	database, _ := testIncidentsPostgres(t, "inc_overflow")
	ctx := t.Context()
	mid := billing.MerchantID(uuid.New())

	_, err := database.DataPool().Exec(ctx,
		`INSERT INTO billing.merchants (id, slug, status) VALUES ($1, $2, 'active')`,
		mid.UUID(), "ovf-"+uuid.NewString()[:8])
	require.NoError(t, err)

	prevCap := itemCap
	prevLogger := overflowLogger
	handler := &captureHandler{}
	itemCap = 2
	overflowLogger = func() *slog.Logger { return slog.New(handler) }
	t.Cleanup(func() {
		itemCap = prevCap
		overflowLogger = prevLogger
	})

	mctx := merchant.WithID(ctx, mid)
	require.NoError(t, database.RunInMerchantConn(mctx, func(ctx context.Context) error {
		q := database.Gen(ctx)
		in := Incident{
			Merchant: mid.UUID(),
			Type:     ProviderUnapplied,
			Subject:  "overflow_bucket",
		}

		// Fill up to cap (2 items) -> 0 dropped, no overflow logs.
		row, err := Raise(ctx, q, in, Item{Key: "k1"}, Item{Key: "k2"})
		require.NoError(t, err)
		require.Zero(t, row.ItemsDropped)
		require.Empty(t, handler.records)

		// Exceed cap (0 -> 1): loud ERROR log + items_dropped == 1.
		row, err = Raise(ctx, q, in, Item{Key: "k3"})
		require.NoError(t, err)
		require.EqualValues(t, 1, row.ItemsDropped)
		require.Len(t, handler.records, 1)
		require.Equal(t, slog.LevelError, handler.records[0].level)
		require.Contains(t, handler.records[0].msg, "cap reached")
		require.EqualValues(t, int64(1), handler.records[0].attrs["items_dropped"])

		// Exceed cap again (1 -> 3): WARN log + items_dropped == 3.
		row, err = Raise(ctx, q, in, Item{Key: "k4"}, Item{Key: "k5"})
		require.NoError(t, err)
		require.EqualValues(t, 3, row.ItemsDropped)
		require.Len(t, handler.records, 2)
		require.Equal(t, slog.LevelWarn, handler.records[1].level)
		require.EqualValues(t, int64(3), handler.records[1].attrs["items_dropped"])

		// Verify DB row and API View expose items_dropped accurately.
		midPtr := mid.UUID()
		stored, err := q.GetIncident(ctx, gen.GetIncidentParams{ID: row.ID, MerchantID: &midPtr})
		require.NoError(t, err)
		require.EqualValues(t, 3, stored.ItemsDropped)
		views, err := Views(ctx, q, []gen.BillingIncident{stored}, time.Now().UTC())
		require.NoError(t, err)
		require.Len(t, views, 1)
		require.EqualValues(t, 2, views[0].OpenItems)
		require.EqualValues(t, 3, views[0].ItemsDropped)
		return nil
	}))
}
