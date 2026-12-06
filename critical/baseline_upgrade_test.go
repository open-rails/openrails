//go:build integration

package critical_test

import (
	"context"
	"io/fs"
	"log/slog"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/open-rails/migratekit"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/embedded"
	"github.com/open-rails/openrails/internal/eventstore"
	"github.com/open-rails/openrails/internal/migrate"
	postgresmigrations "github.com/open-rails/openrails/internal/migrate/postgres"
	"github.com/stretchr/testify/require"
)

// Both baselines are v0.290.0's and never change: every later build migrates
// a database they built in place.
func TestBaselineUpgrade(t *testing.T) {
	t.Run("OR-J04-S138/a-database-and-event-store-the-baselines-built-holding-failed-usage-upgrade-in-place-to-a-fresh-builds-schema", func(t *testing.T) {
		w := newWorld(t)
		ctx := t.Context()
		conn := w.deps.ClickHouse
		old, fresh := criticalSchema(), criticalSchema()
		t.Cleanup(func() {
			cleanup, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			for _, name := range []string{old, fresh} {
				_ = conn.Exec(cleanup, "DROP DATABASE IF EXISTS `"+name+"` SYNC")
				_, _ = w.pool.Exec(cleanup, "DROP SCHEMA IF EXISTS "+pgx.Identifier{name}.Sanitize()+", "+pgx.Identifier{name + "_river"}.Sanitize()+" CASCADE")
			}
		})
		baseline := func(chain fs.FS, name string) fs.FS {
			body, err := fs.ReadFile(chain, name)
			require.NoError(t, err)
			return fstest.MapFS{name: {Data: body}}
		}
		require.NoError(t, migrate.Apply(ctx, w.pool, migrate.Options{Schema: old, Chain: baseline(postgresmigrations.FS, "0001_schema.up.sql"), Logger: slog.New(slog.DiscardHandler)}))
		require.NoError(t, eventstore.Migrate(ctx, conn, old, eventstore.Options{Chain: baseline(eventstore.Chain(), "0001_usage.sql")}))

		// What v0.290.0 kept of failed usage: a failed event beside a
		// succeeded one, both with the invoker's type, and the units of grace
		// and cutoff windows beside an allowance's.
		merchant, customer := uuid.NewString(), uuid.NewString()
		for _, event := range []struct{ outcome, id string }{{"failed", "failed"}, {"succeeded", "kept"}} {
			require.NoError(t, conn.Exec(ctx, "INSERT INTO `"+old+"`.usage_events (merchant_id, event_id, customer_id, currency, event_type, invoker, invoker_type, outcome, source, id, occurred_at, admitted_at, period_starts_at) "+
				"VALUES (toUUID(?), generateUUIDv4(), toUUID(?), 'USD', 'chat', 'host', 'host', ?, 'api', ?, now64(6), now64(6), now64(6))", merchant, customer, event.outcome, event.id))
		}
		for _, key := range []string{"grace:USD:1000000:86400:0", "cutoff:USD:86400:host", "allowance:daily"} {
			require.NoError(t, conn.Exec(ctx, "INSERT INTO `"+old+"`.limit_usage (ingest_window, merchant_id, customer_id, limit_key, window_starts_at, window_ends_at, units) "+
				"VALUES (0, toUUID(?), toUUID(?), ?, now64(6), now64(6) + toIntervalDay(1), 5)", merchant, customer, key))
		}

		cfg := w.cfg
		cfg.Database.Schema, cfg.ClickHouse.Database = old, old
		engine, err := embedded.New(ctx, cfg, w.deps)
		require.NoError(t, err, "this build starts on what the baselines built, migrating both in place")
		t.Cleanup(func() { require.NoError(t, engine.Close(context.Background())) })
		require.NoError(t, embedded.Migrate(ctx, w.pool, billing.DatabaseConfig{Schema: fresh}))
		require.NoError(t, embedded.MigrateClickHouse(ctx, w.pool, conn, billing.ClickHouseConfig{Database: fresh, EventsKeptDays: cfg.ClickHouse.EventsKeptDays}))

		db := stdlib.OpenDBFromPool(w.pool)
		t.Cleanup(func() { _ = db.Close() })
		diff, err := migratekit.SchemaDiff(ctx, db, old, fresh)
		require.NoError(t, err)
		require.Empty(t, diff, "the upgraded schema is a fresh build's")
		require.Equal(t, storeSchema(t, conn, fresh), storeSchema(t, conn, old), "the upgraded store is a fresh build's")

		count := func(table, where string) (n uint64) {
			require.NoError(t, conn.QueryRow(ctx, "SELECT count() FROM `"+old+"`."+table+" WHERE "+where).Scan(&n))
			return n
		}
		require.Zero(t, count("usage_events", "id = 'failed'"), "failed events go before outcome loses their value")
		require.EqualValues(t, 1, count("usage_events", "id = 'kept'"))
		require.Zero(t, count("limit_usage", "startsWith(limit_key, 'grace:') OR startsWith(limit_key, 'cutoff:')"), "no TTL rule would drop them")
		require.EqualValues(t, 1, count("limit_usage", "limit_key = 'allowance:daily'"))
	})
}

// storeSchema is an event store's ledger and its tables' definitions, without
// its database's name or its identity.
func storeSchema(t *testing.T, conn driver.Conn, database string) []string {
	t.Helper()
	var out []string
	read := func(query string, args ...any) {
		rows, err := conn.Query(t.Context(), query, args...)
		require.NoError(t, err)
		defer rows.Close()
		for rows.Next() {
			var line string
			require.NoError(t, rows.Scan(&line))
			out = append(out, strings.ReplaceAll(line, database, "{database}"))
		}
		require.NoError(t, rows.Err())
	}
	read("SELECT concat(toString(version), ' ', name, ' ', checksum) FROM `" + database + "`.schema_migrations FINAL ORDER BY version")
	read("SELECT create_table_query FROM system.tables WHERE database = ? AND name != 'store' ORDER BY name", database)
	require.NotEmpty(t, out)
	return out
}
