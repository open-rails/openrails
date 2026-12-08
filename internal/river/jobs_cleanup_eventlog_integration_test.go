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
	"github.com/jonboulle/clockwork"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/eventlog"
	"github.com/open-rails/openrails/internal/hostevents"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/migrate"
)

func TestCleanupExpiredDataWorkerPrunesEventLogPerMerchant(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("OPENRAILS_CRITICAL_DSN"))
	if dsn == "" {
		t.Skip("OPENRAILS_CRITICAL_DSN is not set")
	}
	ctx := t.Context()
	rawPool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(rawPool.Close)

	schema := "cleanup_eventlog_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	require.NoError(t, migrate.Apply(ctx, rawPool, migrate.Options{Schema: schema, Logger: logger}))
	t.Cleanup(func() {
		_, _ = rawPool.Exec(context.Background(), fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", pgx.Identifier{schema}.Sanitize()))
	})

	database, err := db.NewWithPGXPool(logger, rawPool, schema)
	require.NoError(t, err)

	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	m1 := billing.MerchantID(uuid.New())
	m2 := billing.MerchantID(uuid.New())
	mClean := billing.MerchantID(uuid.New())

	for i, mid := range []billing.MerchantID{m1, m2, mClean} {
		_, err = database.DataPool().Exec(ctx,
			`INSERT INTO billing.merchants (id, slug, status, writes, destructive_armed) VALUES ($1, $2, 'active', 'full', true)`,
			mid.UUID(), fmt.Sprintf("cln-%d-%s", i, uuid.NewString()[:6]))
		require.NoError(t, err)
		require.NoError(t, database.DataPool().MerchantTx(ctx, mid, func(ctx context.Context, tx pgx.Tx) error {
			return gen.New(tx).EnsureEventLogStream(ctx, mid.UUID())
		}))
	}

	seedEvents := func(mid billing.MerchantID, expiredCount, freshCount int) {
		t.Helper()
		require.NoError(t, database.DataPool().MerchantTx(ctx, mid, func(ctx context.Context, tx pgx.Tx) error {
			q := gen.New(tx)
			for i := range expiredCount {
				if err := hostevents.Record(ctx, q, hostevents.Fact{
					MerchantID:  mid.UUID(),
					EventType:   string(billing.HostEventMandateRevoked),
					SubjectType: "mandate",
					SubjectID:   uuid.New(),
					OccurredAt:  now,
					Data:        []byte(`{}`),
					DedupeKey:   fmt.Sprintf("exp-%s-%d", mid, i),
				}); err != nil {
					return err
				}
			}
			for i := range freshCount {
				if err := hostevents.Record(ctx, q, hostevents.Fact{
					MerchantID:  mid.UUID(),
					EventType:   string(billing.HostEventMandateRevoked),
					SubjectType: "mandate",
					SubjectID:   uuid.New(),
					OccurredAt:  now,
					Data:        []byte(`{}`),
					DedupeKey:   fmt.Sprintf("fresh-%s-%d", mid, i),
				}); err != nil {
					return err
				}
			}
			return nil
		}))
		if expiredCount > 0 {
			eventsTbl := pgx.Identifier{schema, "eventlog_events"}.Sanitize()
			_, err := rawPool.Exec(ctx, "ALTER TABLE "+eventsTbl+" DISABLE TRIGGER eventlog_immutable")
			require.NoError(t, err)
			_, err = rawPool.Exec(ctx,
				"UPDATE "+eventsTbl+" SET recorded_at = $1::timestamptz + (position * interval '1 second') WHERE merchant_id = $2 AND position <= $3",
				now.Add(-95*24*time.Hour), mid.UUID(), expiredCount)
			require.NoError(t, err)
			_, err = rawPool.Exec(ctx, "ALTER TABLE "+eventsTbl+" ENABLE TRIGGER eventlog_immutable")
			require.NoError(t, err)
		}
	}

	seedEvents(m1, 5, 1)
	seedEvents(m2, 5, 1)
	seedEvents(mClean, 0, 2)

	countEvents := func(mid billing.MerchantID) int {
		t.Helper()
		var n int
		eventsTbl := pgx.Identifier{schema, "eventlog_events"}.Sanitize()
		require.NoError(t, rawPool.QueryRow(ctx, "SELECT count(*) FROM "+eventsTbl+" WHERE merchant_id = $1", mid.UUID()).Scan(&n))
		return n
	}

	worker := CleanupExpiredDataWorker{
		DB:        database,
		Clock:     clockwork.NewFakeClockAt(now),
		Config:    DefaultCleanupConfig(),
		RowBudget: 3,
		Log:       logger,
	}

	// Pass 1: each merchant with expired events gets its own RowBudget (3 rows each),
	// so 6 total expired events are pruned across m1 and m2 in one pass.
	next, err := worker.sweep(ctx, nil)
	require.NoError(t, err)
	require.Nil(t, next)
	require.Equal(t, 3, countEvents(m1))
	require.Equal(t, 3, countEvents(m2))
	require.Equal(t, 2, countEvents(mClean))

	for _, mid := range []billing.MerchantID{m1, m2} {
		stream, err := database.GenDirectory().GetEventLogStream(ctx, mid.UUID())
		require.NoError(t, err)
		require.Equal(t, int64(3), stream.PrunedThrough)
	}

	// Pass 2 drains the remaining 2 expired rows per merchant and preserves fresh rows.
	next, err = worker.sweep(ctx, nil)
	require.NoError(t, err)
	require.Nil(t, next)
	require.Equal(t, 1, countEvents(m1))
	require.Equal(t, 1, countEvents(m2))
	require.Equal(t, 2, countEvents(mClean))

	for _, mid := range []billing.MerchantID{m1, m2} {
		stream, err := database.GenDirectory().GetEventLogStream(ctx, mid.UUID())
		require.NoError(t, err)
		require.Equal(t, int64(5), stream.PrunedThrough)
	}

	// A merchant with zero expired events returns immediately without acquiring
	// LockEventLogStream, even while another transaction holds its stream lock.
	heldTx, err := rawPool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = heldTx.Rollback(context.Background()) }()
	_, err = heldTx.Exec(ctx, "SELECT 1 FROM "+pgx.Identifier{schema, "eventlog_streams"}.Sanitize()+" WHERE merchant_id = $1 FOR UPDATE", mClean.UUID())
	require.NoError(t, err)

	mCleanCtx := merchant.WithID(ctx, mClean)
	var pruned int64
	require.NoError(t, database.MerchantTx(mCleanCtx, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		pruned, err = eventlog.PruneMerchantTx(ctx, gen.New(tx), mClean.UUID(), now, 100)
		return err
	}))
	require.Zero(t, pruned)
}
