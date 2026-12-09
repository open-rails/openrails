//go:build integration

package solana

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
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/migrate"
)

func TestSolanaPayWatchUpdatesAreLeaseGuarded(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("OPENRAILS_CRITICAL_DSN"))
	if dsn == "" {
		t.Skip("OPENRAILS_CRITICAL_DSN is not set")
	}
	ctx := t.Context()
	rawPool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(rawPool.Close)

	schema := "solana_lease_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:20]
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	require.NoError(t, migrate.Apply(ctx, rawPool, migrate.Options{Schema: schema, Logger: logger}))
	t.Cleanup(func() {
		_, _ = rawPool.Exec(context.Background(), fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", pgx.Identifier{schema}.Sanitize()))
	})

	database, err := db.NewWithPGXPool(logger, rawPool, schema)
	require.NoError(t, err)

	mid := billing.MerchantID(uuid.New())
	pspID := uuid.New()
	custID := uuid.New()
	invID := uuid.New()
	colID := uuid.New()
	t0 := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	deadline := t0.Add(15 * time.Minute)
	const ref = "Ref1111111111111111111111111111111111111111"

	_, err = database.DataPool().Exec(ctx, `INSERT INTO billing.merchants (id, slug, status) VALUES ($1, $2, 'active')`, mid.UUID(), "sol-"+uuid.NewString()[:8])
	require.NoError(t, err)

	mctx := merchant.WithID(ctx, mid)
	err = database.MerchantTx(mctx, func(ctx context.Context, tx pgx.Tx) error {
		q := gen.New(tx)
		_, err := q.RegisterPSP(ctx, gen.RegisterPSPParams{ID: pspID, MerchantID: mid.UUID(), Key: "solana", Rail: "solana", Environment: "devnet", AccountID: "So11111111111111111111111111111111111111112"})
		require.NoError(t, err)
		_, err = tx.Exec(ctx, `INSERT INTO `+schema+`.customers (merchant_id, id) VALUES ($1, $2)`, mid.UUID(), custID)
		require.NoError(t, err)
		_, err = tx.Exec(ctx, `INSERT INTO `+schema+`.invoices (merchant_id, id, customer_id, origin, status, number, finalized_at, currency, subtotal, total, payment_status, collection_method)
			VALUES ($1, $2, $3, 'checkout', 'open', 1, $4, 'USD', 1000000, 1000000, 'requires_action', 'charge_automatically')`,
			mid.UUID(), invID, custID, t0)
		require.NoError(t, err)
		_, err = tx.Exec(ctx, `INSERT INTO `+schema+`.payment_collections (merchant_id, id, rail, collection_type, psp_id, customer_id, invoice_id, amount, currency, reference, status, next_attempt_at, expires_at)
			VALUES ($1, $2, 'solana', 'solana_pay', $3, $4, $5, 1000000, 'USD', $6, 'requires_action', $7, $8)`,
			mid.UUID(), colID, pspID, custID, invID, ref, t0, deadline)
		require.NoError(t, err)
		return StartWatch(ctx, database.NewWithPgxTx(tx), ReferencePurchase, colID, ref, deadline, t0)
	})
	require.NoError(t, err)

	// Pod A claims the watch at t0 on the database clock.
	claimedA, err := ClaimDue(ctx, database, t0, pollLease, pollBatch)
	require.NoError(t, err)
	require.Len(t, claimedA, 1)
	require.NotNil(t, claimedA[0].LeaseExpiresAt)
	leaseA := *claimedA[0].LeaseExpiresAt

	// Skewed Pod B whose clock is +3m ahead must NOT seize Pod A's live DB lease.
	tB := t0.Add(3 * time.Minute)
	skewedB, err := ClaimDue(ctx, database, tB, pollLease, pollBatch)
	require.NoError(t, err)
	require.Empty(t, skewedB, "skewed replica +3m ahead must not seize a live watch lease")

	// Skewed Pod B's untilNext must wait for Pod A's remaining DB lease instead of spinning.
	pollerB := NewSolanaPayPoller(database, nil, clockwork.NewFakeClockAt(tB))
	waitB, ok := pollerB.untilNext(ctx)
	require.True(t, ok)
	require.Greater(t, waitB, 30*time.Second, "untilNext must reflect the remaining DB lease even when app clock is +3m ahead")

	// WakeWatch (customer confirm) must not disturb Pod A's live DB lease.
	err = database.RunInMerchantConn(mctx, func(ctx context.Context) error {
		return WakeWatch(ctx, database.Gen(ctx), mid.UUID(), colID, tB)
	})
	require.NoError(t, err)
	err = database.RunInMerchantConn(mctx, func(ctx context.Context) error {
		cur, err := database.Gen(ctx).GetCollection(ctx, gen.GetCollectionParams{MerchantID: mid.UUID(), ID: colID})
		require.NoError(t, err)
		require.NotNil(t, cur.LeaseExpiresAt)
		require.True(t, cur.LeaseExpiresAt.Equal(leaseA), "WakeWatch must leave an active poller lease intact")
		return nil
	})
	require.NoError(t, err)

	// Once Pod A's lease lapses on the database clock, Pod B claims the watch.
	_, err = database.Pool().Exec(ctx,
		`UPDATE `+schema+`.payment_collections SET lease_expires_at = now() - interval '1 second' WHERE merchant_id = $1 AND id = $2`,
		mid.UUID(), colID)
	require.NoError(t, err)
	claimedB, err := ClaimDue(ctx, database, tB, pollLease, pollBatch)
	require.NoError(t, err)
	require.Len(t, claimedB, 1)
	require.NotNil(t, claimedB[0].LeaseExpiresAt)
	leaseB := *claimedB[0].LeaseExpiresAt
	require.False(t, leaseB.Equal(leaseA))

	// Pod B advances the scan cursor under its active leaseB.
	err = database.RunInMerchantConn(mctx, func(ctx context.Context) error {
		require.NoError(t, SaveScan(ctx, database, colID, leaseB, "sig_newer", []string{"cursor_b"}, "below_b"))

		// Slow Pod A tries to clobber scan cursor, release lease on shutdown,
		// reschedule, and end the watch using its expired leaseA.
		require.NoError(t, SaveScan(ctx, database, colID, leaseA, "sig_stale", []string{"cursor_a"}, "below_a"))
		require.NoError(t, ScheduleWatch(ctx, database.Gen(ctx), mid.UUID(), colID, leaseA, tB))
		ended, err := EndWatch(ctx, database.Gen(ctx), mid.UUID(), colID, leaseA, tB)
		require.NoError(t, err)
		require.False(t, ended, "expired lease must not end another replica's watch")

		// Slow Pod A attempting abandon with expired leaseA must not raise an incident.
		poller := NewSolanaPayPoller(database, nil, clockwork.NewFakeClockAt(tB))
		w, err := WatchOf(claimedA[0])
		require.NoError(t, err)
		require.NoError(t, poller.abandon(ctx, mid, w, pspID, leaseA, "read_failing", tB))

		// Verify Pod B's lease and newer cursor remain completely intact.
		current, err := database.Gen(ctx).GetCollection(ctx, gen.GetCollectionParams{MerchantID: mid.UUID(), ID: colID})
		require.NoError(t, err)
		require.NotNil(t, current.LeaseExpiresAt)
		require.True(t, current.LeaseExpiresAt.Equal(leaseB), "Pod B's active lease must not be broken by stale Pod A")
		gotWatch, err := WatchOf(current)
		require.NoError(t, err)
		require.Equal(t, "sig_newer", gotWatch.SeenUntil)
		require.Equal(t, []string{"cursor_b"}, gotWatch.ScanStack)
		require.Equal(t, "below_b", gotWatch.ScanBelow)
		require.False(t, gotWatch.EndsAt.IsZero(), "watch must still be active")

		var incCount int
		require.NoError(t, database.Pool().QueryRow(ctx,
			`SELECT count(*) FROM `+schema+`.incidents WHERE merchant_id = $1 AND type = $2`,
			mid.UUID(), incidents.OperationUnsettled).Scan(&incCount))
		require.Zero(t, incCount, "expired lease abandon must not raise OperationUnsettled")

		// Pod B ends the watch under its active leaseB; second EndWatch returns false.
		ended, err = EndWatch(ctx, database.Gen(ctx), mid.UUID(), colID, leaseB, tB)
		require.NoError(t, err)
		require.True(t, ended)
		ended, err = EndWatch(ctx, database.Gen(ctx), mid.UUID(), colID, leaseB, tB)
		require.NoError(t, err)
		require.False(t, ended, "already-ended watch must return 0 rows")
		return nil
	})
	require.NoError(t, err)
}
