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

func TestCleanupExpiredDataWorkerDownstreamProgressUnderHotEventLog(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("OPENRAILS_CRITICAL_DSN"))
	if dsn == "" {
		t.Skip("OPENRAILS_CRITICAL_DSN is not set")
	}
	ctx := t.Context()
	rawPool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(rawPool.Close)

	schema := "cleanup_fair_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	require.NoError(t, migrate.Apply(ctx, rawPool, migrate.Options{Schema: schema, Logger: logger}))
	t.Cleanup(func() {
		_, _ = rawPool.Exec(context.Background(), fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", pgx.Identifier{schema}.Sanitize()))
	})

	database, err := db.NewWithPGXPool(logger, rawPool, schema)
	require.NoError(t, err)

	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	mid := billing.MerchantID(uuid.New())
	custID := uuid.New()
	pspID := uuid.New()
	tbl := func(name string) string { return pgx.Identifier{schema, name}.Sanitize() }

	_, err = rawPool.Exec(ctx, `INSERT INTO `+tbl("merchants")+` (id, slug, status, writes, destructive_armed) VALUES ($1, $2, 'active', 'full', true)`,
		mid.UUID(), "fair-"+mid.UUID().String()[:8])
	require.NoError(t, err)
	require.NoError(t, database.DataPool().MerchantTx(ctx, mid, func(ctx context.Context, tx pgx.Tx) error {
		return gen.New(tx).EnsureEventLogStream(ctx, mid.UUID())
	}))
	_, err = rawPool.Exec(ctx, `INSERT INTO `+tbl("customers")+` (merchant_id, id) VALUES ($1, $2)`, mid.UUID(), custID)
	require.NoError(t, err)
	_, err = rawPool.Exec(ctx, `INSERT INTO `+tbl("psps")+` (merchant_id, id, key, rail, environment, account_id) VALUES ($1, $2, 'nmi-1', 'nmi', 'test', 'gw-fair')`,
		mid.UUID(), pspID)
	require.NoError(t, err)

	// Seed 5 past-due unreserved active customer_discounts and 5 old operational actions (the last sweep).
	oldActionAt := now.Add(-120 * 24 * time.Hour)
	for i := range 5 {
		discID := uuid.New()
		_, err = rawPool.Exec(ctx, `INSERT INTO `+tbl("discounts")+` (merchant_id, id, name, kind, percent_bps, duration) VALUES ($1, $2, $3, 'percent', 1000, 'once')`,
			mid.UUID(), discID, fmt.Sprintf("Fair Promo %d", i))
		require.NoError(t, err)
		_, err = rawPool.Exec(ctx, `INSERT INTO `+tbl("customer_discounts")+`
			(merchant_id, id, customer_id, discount_id, status, source, expires_at, created_at, updated_at)
			VALUES ($1, $2, $3, $4, 'active', 'staff', $5, $6, $6)`,
			mid.UUID(), uuid.New(), custID, discID, now.Add(-time.Hour), now.Add(-24*time.Hour))
		require.NoError(t, err)

		actID := uuid.New()
		_, err = rawPool.Exec(ctx, `INSERT INTO `+tbl("actions")+`
			(id, merchant_id, rail, psp_id, intent_type, idempotency_key, status, next_attempt_at, origin, executed_at, created_at, updated_at)
			VALUES ($1, $2, 'nmi', $3, 'provider_cancel', $4, 'succeeded', $5, 'system', $5, $5, $5)`,
			actID, mid.UUID(), pspID, "fair:"+actID.String(), oldActionAt)
		require.NoError(t, err)
	}

	seq := 0
	seedHotExpiredEvents := func(n int) {
		t.Helper()
		require.NoError(t, database.DataPool().MerchantTx(ctx, mid, func(ctx context.Context, tx pgx.Tx) error {
			q := gen.New(tx)
			for range n {
				seq++
				if err := hostevents.Record(ctx, q, hostevents.Fact{
					MerchantID:  mid.UUID(),
					EventType:   string(billing.HostEventMandateRevoked),
					SubjectType: "mandate",
					SubjectID:   uuid.New(),
					OccurredAt:  now,
					Data:        []byte(`{}`),
					DedupeKey:   fmt.Sprintf("hot-%d", seq),
				}); err != nil {
					return err
				}
			}
			return nil
		}))
		eventsTbl := tbl("eventlog_events")
		_, err := rawPool.Exec(ctx, "ALTER TABLE "+eventsTbl+" DISABLE TRIGGER eventlog_immutable")
		require.NoError(t, err)
		_, err = rawPool.Exec(ctx,
			"UPDATE "+eventsTbl+" SET recorded_at = $1::timestamptz + (position * interval '1 second') WHERE merchant_id = $2",
			now.Add(-95*24*time.Hour), mid.UUID())
		require.NoError(t, err)
		_, err = rawPool.Exec(ctx, "ALTER TABLE "+eventsTbl+" ENABLE TRIGGER eventlog_immutable")
		require.NoError(t, err)
	}

	// RowBudget=34 across 17 sweeps gives each sweep a guaranteed initial floor of 2 rows per pass.
	worker := CleanupExpiredDataWorker{
		DB:        database,
		Clock:     clockwork.NewFakeClockAt(now),
		Config:    DefaultCleanupConfig(),
		RowBudget: 34,
		Log:       logger,
	}

	activeDiscounts := func() int {
		var n int
		require.NoError(t, rawPool.QueryRow(ctx, `SELECT count(*) FROM `+tbl("customer_discounts")+` WHERE merchant_id = $1 AND status = 'active'`, mid.UUID()).Scan(&n))
		return n
	}
	remainingActions := func() int {
		var n int
		require.NoError(t, rawPool.QueryRow(ctx, `SELECT count(*) FROM `+tbl("actions")+` WHERE merchant_id = $1`, mid.UUID()).Scan(&n))
		return n
	}

	// Continually replenish 50 expired event_log rows (> RowBudget=34) before every pass.
	// Downstream customer_discounts and actions (last sweep) must make steady progress
	// every pass and completely drain within 3 passes instead of being starved forever.
	for pass := 1; pass <= 3; pass++ {
		seedHotExpiredEvents(50)
		prevDisc := activeDiscounts()
		prevAct := remainingActions()
		next, err := worker.sweep(ctx, nil)
		require.NoError(t, err)
		require.Nil(t, next)
		if prevDisc > 0 {
			require.Less(t, activeDiscounts(), prevDisc, "pass %d must expire past-due customer_discounts despite hot event_log", pass)
		}
		if prevAct > 0 {
			require.Less(t, remainingActions(), prevAct, "pass %d must prune downstream actions despite hot event_log", pass)
		}
	}
	require.Zero(t, activeDiscounts(), "all past-due customer_discounts must finish expiring")
	require.Zero(t, remainingActions(), "all old operational actions must finish pruning")
}
