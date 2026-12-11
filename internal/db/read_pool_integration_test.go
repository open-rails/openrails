//go:build integration

package db_test

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"sync"
	"testing"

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

type recordingQueryTracer struct {
	mu      sync.Mutex
	queries []string
}

func (r *recordingQueryTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	r.mu.Lock()
	r.queries = append(r.queries, data.SQL)
	r.mu.Unlock()
	return ctx
}

func (r *recordingQueryTracer) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func (r *recordingQueryTracer) TraceBatchStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceBatchStartData) context.Context {
	return ctx
}

func (r *recordingQueryTracer) TraceBatchQuery(_ context.Context, _ *pgx.Conn, data pgx.TraceBatchQueryData) {
	r.mu.Lock()
	r.queries = append(r.queries, data.SQL)
	r.mu.Unlock()
}

func (r *recordingQueryTracer) TraceBatchEnd(context.Context, *pgx.Conn, pgx.TraceBatchEndData) {}

func (r *recordingQueryTracer) reset() {
	r.mu.Lock()
	r.queries = nil
	r.mu.Unlock()
}

func (r *recordingQueryTracer) snapshot() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]string, len(r.queries))
	copy(out, r.queries)
	return out
}

func testPostgresDSN(t *testing.T) string {
	t.Helper()
	for _, key := range []string{"OPENRAILS_TEST_DSN", "OPENRAILS_CRITICAL_DSN"} {
		if dsn := strings.TrimSpace(os.Getenv(key)); dsn != "" {
			return dsn
		}
	}
	t.Skip("OPENRAILS_TEST_DSN / OPENRAILS_CRITICAL_DSN is not set")
	return ""
}

func openTracedPool(t *testing.T, dsn string, readOnly bool) (*pgxpool.Pool, *recordingQueryTracer) {
	t.Helper()
	cfg, err := pgxpool.ParseConfig(dsn)
	require.NoError(t, err)
	if cfg.ConnConfig.RuntimeParams == nil {
		cfg.ConnConfig.RuntimeParams = map[string]string{}
	}
	cfg.ConnConfig.RuntimeParams["TimeZone"] = "UTC"
	if readOnly {
		cfg.ConnConfig.RuntimeParams["default_transaction_read_only"] = "on"
	}
	tracer := &recordingQueryTracer{}
	cfg.ConnConfig.Tracer = tracer
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	return pool, tracer
}

func TestDBReadPoolRoutingAndTxIsolation(t *testing.T) {
	dsn := testPostgresDSN(t)
	ctx := t.Context()

	primaryPool, primaryTracer := openTracedPool(t, dsn, false)
	readPool, readTracer := openTracedPool(t, dsn, true)

	schema := "read_pool_test_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	require.NoError(t, migrate.Apply(ctx, primaryPool, migrate.Options{Schema: schema, Logger: logger}))
	t.Cleanup(func() {
		_, _ = primaryPool.Exec(context.Background(), fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", pgx.Identifier{schema}.Sanitize()))
	})

	database, err := db.NewWithPGXPool(logger, primaryPool, schema)
	require.NoError(t, err)
	database.SetReadPool(readPool)

	mid := billing.MerchantID(uuid.New())
	_, err = database.DataPool().Exec(ctx, `INSERT INTO billing.merchants (id, slug, status) VALUES ($1, $2, 'active')`, mid.UUID(), "ro-"+mid.String()[:8])
	require.NoError(t, err)

	mctx := merchant.WithID(ctx, mid)
	scopedCtx, release, err := database.WithMerchantConn(mctx)
	require.NoError(t, err)
	defer release()

	t.Run("ReadGen and ReadDataPool route to readPool without set_config batching", func(t *testing.T) {
		primaryTracer.reset()
		readTracer.reset()

		require.NoError(t, database.AssertMerchantScope(scopedCtx, "read_test"))
		require.Empty(t, primaryTracer.snapshot(), "AssertMerchantScope must run in-process with zero queries")
		require.Empty(t, readTracer.snapshot(), "AssertMerchantScope must run in-process with zero queries")

		var txRO string
		err = database.ReadDataPool().QueryRow(scopedCtx, `SELECT current_setting('transaction_read_only')`).Scan(&txRO)
		require.NoError(t, err)
		require.Equal(t, "on", txRO)

		_, err = database.ReadGen(scopedCtx).GetMerchantDirectoryByID(scopedCtx, mid.UUID())
		require.NoError(t, err)

		_, err = database.ReadGenDirectory().GetMerchantDirectoryByID(ctx, mid.UUID())
		require.NoError(t, err)

		require.Empty(t, primaryTracer.snapshot(), "read helpers must not hit primary pool")
		readQueries := readTracer.snapshot()
		require.Len(t, readQueries, 3, "each read must execute as a single statement without set_config batching")
		for _, q := range readQueries {
			require.NotContains(t, q, "set_config", "normal reads must not run set_config: %s", q)
		}
	})

	t.Run("ReadOnlySnapshot and ReadMerchantTx route to readPool with single-RT tx options", func(t *testing.T) {
		primaryTracer.reset()
		readTracer.reset()

		err := database.ReadOnlySnapshot(scopedCtx, func(ctx context.Context, tx pgx.Tx) error {
			var ro, iso string
			if err := tx.QueryRow(ctx, `SELECT current_setting('transaction_read_only'), current_setting('transaction_isolation')`).Scan(&ro, &iso); err != nil {
				return err
			}
			require.Equal(t, "on", ro)
			require.Equal(t, "repeatable read", iso)
			return nil
		})
		require.NoError(t, err)

		err = database.ReadMerchantTx(scopedCtx, func(ctx context.Context, tx pgx.Tx) error {
			var ro string
			if err := tx.QueryRow(ctx, `SELECT current_setting('transaction_read_only')`).Scan(&ro); err != nil {
				return err
			}
			require.Equal(t, "on", ro)
			return nil
		})
		require.NoError(t, err)

		require.Empty(t, primaryTracer.snapshot(), "ReadOnlySnapshot and ReadMerchantTx must not hit primary pool")
		readQueries := readTracer.snapshot()
		require.NotEmpty(t, readQueries, "ReadOnlySnapshot and ReadMerchantTx must hit readPool")
		for _, q := range readQueries {
			require.NotContains(t, q, "set_config", "ReadOnlySnapshot/ReadMerchantTx must not run set_config: %s", q)
			require.NotContains(t, q, "SET TRANSACTION", "ReadOnlySnapshot/ReadMerchantTx must pass pgx.TxOptions to BEGIN: %s", q)
		}
	})

	t.Run("tx-scoped DB keeps all Read helpers inside primary transaction", func(t *testing.T) {
		uncommittedCustomer := uuid.New()
		err := database.MerchantTx(mctx, func(txCtx context.Context, tx pgx.Tx) error {
			txDB := database.NewWithPgxTx(tx)
			require.NoError(t, db.EnsureCustomerRowQ(txCtx, txDB.Gen(txCtx), mid.UUID(), uncommittedCustomer))

			readTracer.reset()

			// ReadGen must see the uncommitted row inside tx and never touch readPool.
			got, err := txDB.ReadGen(txCtx).GetCustomer(txCtx, gen.GetCustomerParams{MerchantID: mid.UUID(), ID: uncommittedCustomer})
			require.NoError(t, err)
			require.Equal(t, uncommittedCustomer, got.ID)

			// ReadOnlySnapshot and ReadMerchantTx on a tx-scoped DB must stay on tx.
			err = txDB.ReadOnlySnapshot(txCtx, func(ctx context.Context, inner pgx.Tx) error {
				row, err := gen.New(inner).GetCustomer(ctx, gen.GetCustomerParams{MerchantID: mid.UUID(), ID: uncommittedCustomer})
				require.NoError(t, err)
				require.Equal(t, uncommittedCustomer, row.ID)
				return nil
			})
			require.NoError(t, err)

			err = txDB.ReadMerchantTx(txCtx, func(ctx context.Context, inner pgx.Tx) error {
				row, err := gen.New(inner).GetCustomer(ctx, gen.GetCustomerParams{MerchantID: mid.UUID(), ID: uncommittedCustomer})
				require.NoError(t, err)
				require.Equal(t, uncommittedCustomer, row.ID)
				return nil
			})
			require.NoError(t, err)

			require.Empty(t, readTracer.snapshot(), "tx-scoped DB must never escape to readPool")
			return nil
		})
		require.NoError(t, err)
	})

	t.Run("nil readPool falls back to primary pool", func(t *testing.T) {
		fallbackDB, err := db.NewWithPGXPool(logger, primaryPool, schema)
		require.NoError(t, err)
		require.False(t, fallbackDB.HasReadPool())
		require.Same(t, primaryPool, fallbackDB.ReadPool())

		primaryTracer.reset()
		readTracer.reset()

		_, err = fallbackDB.ReadGenDirectory().GetMerchantDirectoryByID(ctx, mid.UUID())
		require.NoError(t, err)

		require.NotEmpty(t, primaryTracer.snapshot(), "fallback must hit primary pool")
		require.Empty(t, readTracer.snapshot(), "fallback must not touch unrelated read pool")
	})
}
