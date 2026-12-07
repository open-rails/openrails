//go:build integration

package critical_test

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/billing/ops"
	"github.com/open-rails/openrails/embedded"
	"github.com/stretchr/testify/require"
)

// An operator who migrates as a deploy step starts OpenRails without
// migrating: the start only checks the ledgers.
func TestSkipMigrations(t *testing.T) {
	t.Run("OR-J04-S130/a-start-that-skips-migrations-serves-only-a-database-prepared-for-its-build-and-applies-nothing", func(t *testing.T) {
		w := newWorld(t)
		schema := criticalSchema()
		t.Cleanup(func() {
			_, err := w.pool.Exec(context.Background(), "DROP SCHEMA IF EXISTS "+pgx.Identifier{schema}.Sanitize()+", "+pgx.Identifier{schema + "_river"}.Sanitize()+" CASCADE")
			require.NoError(t, err)
		})
		migrating := w.cfg
		migrating.Database = billing.DatabaseConfig{Schema: schema}
		migrating.ClickHouse.Database = schema
		skipping := migrating
		skipping.Database.SkipMigrations = true
		deps := w.deps
		deps.ClickHouse = criticalClickHouse(t, schema)
		start := func(cfg embedded.Config) (*embedded.Engine, error) {
			engine, err := embedded.New(t.Context(), cfg, deps)
			if err == nil {
				t.Cleanup(func() { require.NoError(t, engine.Close(context.Background())) })
			}
			return engine, err
		}

		_, err := start(skipping)
		require.ErrorIs(t, err, billing.ErrMigrationsRequired)
		require.ErrorContains(t, err, "run embedded.Migrate before application startup")
		var created int
		require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT count(*) FROM pg_namespace WHERE nspname IN ($1, $2)", schema, schema+"_river").Scan(&created))
		require.Zero(t, created, "the refused start applies nothing")

		require.NoError(t, embedded.Migrate(t.Context(), w.pool, skipping.Database), "Migrate migrates whatever SkipMigrations says")
		_, err = start(skipping)
		require.ErrorIs(t, err, billing.ErrMigrationsRequired, "the event store's ledger is checked too")
		require.ErrorContains(t, err, "run embedded.MigrateClickHouse before application startup")

		normal, err := start(migrating)
		require.NoError(t, err, "a start that does not skip still migrates: the event store here")
		provisioned, err := declaredMerchant(normal, "alpha")
		require.NoError(t, err)

		before := migrationLedgers(t, w.pool, schema)
		skipped, err := start(skipping)
		require.NoError(t, err)
		require.NoError(t, skipped.Ready(t.Context()))
		served, err := declaredMerchant(skipped, "alpha")
		require.NoError(t, err)
		require.Equal(t, provisioned.MerchantID(), served.MerchantID(), "it serves the merchants the database holds")
		_, err = invoke[*ops.MerchantControls](t.Context(), served, "GetMerchantControls")
		require.NoError(t, err)
		require.Equal(t, before, migrationLedgers(t, w.pool, schema), "a start that skips migrations writes no ledger")

		_, err = w.pool.Exec(t.Context(), "UPDATE public.migrations SET content_sha256 = repeat('0', 64) WHERE app = 'openrails' AND schema = $1 AND sequence = 1", schema)
		require.NoError(t, err)
		_, err = start(skipping)
		require.ErrorIs(t, err, billing.ErrMigrationsRequired, "a migration recorded with another build's content is not this build's")
		require.ErrorContains(t, err, "0001_schema.up.sql")
	})

	t.Run("OR-J04-S131/a-server-that-skips-migrations-refuses-a-schema-migrate-up-has-not-prepared", func(t *testing.T) {
		w := newWorld(t)
		keys := staffKeys(t)
		skipping := map[string]any{
			"database":   map[string]any{"url": os.Getenv("OPENRAILS_CRITICAL_DSN"), "schema": w.schema, "skip_migrations": true},
			"clickhouse": map[string]string{"url": ""},
		}
		// OpenRails' schema is the world's; AuthKit's is not there yet.
		_, log, server := runServer(t, w, keys, skipping)
		eventually(t, func() bool { return strings.Contains(log.String(), "authkit: database migrations are required") }, 90*time.Second, 200*time.Millisecond,
			"the server's AuthKit only checks its schema: %s", log)
		require.Error(t, server.Wait(), "the refused start exits")
		var created int
		require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT count(*) FROM pg_namespace WHERE nspname = $1", w.schema+"_auth").Scan(&created))
		require.Zero(t, created, "the refused start applies nothing")

		out, err := hostCLICommand(t, w, skipping, "migrate", "up").CombinedOutput()
		require.NoError(t, err, "migrate up migrates whatever skip_migrations says: %s", out)
		_, log, _ = runServer(t, w, keys, skipping)
		eventually(t, func() bool { return strings.Contains(log.String(), "OpenRails background work running") }, 90*time.Second, 200*time.Millisecond,
			"a server that skips migrations serves the database migrate up prepared: %s", log)
	})
}

// migrationLedgers are OpenRails' and River's migration records for schema.
func migrationLedgers(t *testing.T, pool *pgxpool.Pool, schema string) []string {
	t.Helper()
	rows, err := pool.Query(t.Context(), `SELECT concat_ws(' ', sequence, filename, content_sha256, semantic_sha256, status, migrated_at) FROM public.migrations WHERE app = 'openrails' AND schema = $1
		UNION ALL SELECT concat_ws(' ', line, version, created_at) FROM `+pgx.Identifier{schema + "_river", "river_migration"}.Sanitize()+` ORDER BY 1`, schema)
	require.NoError(t, err)
	ledger, err := pgx.CollectRows(rows, pgx.RowTo[string])
	require.NoError(t, err)
	require.NotEmpty(t, ledger)
	return ledger
}
