package embedded

import (
	"context"
	"errors"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/engine"
	"github.com/open-rails/openrails/internal/eventstore"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/migrate"
)

// Migrate prepares OpenRails' schema and River's tables in database's
// schemas, without constructing an engine: ahead of a deploy, after which
// New's own migration is a no-op under the same lock, or which a New with
// Database.SkipMigrations requires; it migrates whatever SkipMigrations says.
// pool reaches PostgreSQL directly, not through a transaction pooler: the
// migration holds session locks.
func Migrate(ctx context.Context, pool *pgxpool.Pool, database billing.DatabaseConfig) error {
	return engine.Migrate(ctx, pool, billing.Config{Database: database}.WithDefaults())
}

// MigrateClickHouse creates or upgrades the event store's database on conn,
// as New does with Deps.ClickHouse: run it beside Migrate. It holds a PostgreSQL
// advisory lock on a session dialed from pool's configuration while it
// migrates, so instances migrating together take turns; that configuration
// reaches PostgreSQL directly.
func MigrateClickHouse(ctx context.Context, pool *pgxpool.Pool, conn driver.Conn, clickhouse billing.ClickHouseConfig) error {
	if pool == nil {
		return errors.New("openrails: MigrateClickHouse requires a Postgres pool")
	}
	if conn == nil {
		return errors.New("openrails: MigrateClickHouse requires a ClickHouse connection")
	}
	cfg := billing.Config{ClickHouse: clickhouse}.WithDefaults()
	if err := config.ValidateClickHouse(cfg.ClickHouse); err != nil {
		return err
	}
	// MigrateClickHouse takes no Deps: it logs to slog.Default().
	database := config.ClickHouseDatabase(&cfg)
	return eventstore.Migrate(ctx, conn, database, eventstore.Options{
		Logger:         logx.New(nil),
		EventsKeptDays: config.EventsKeptDays(&cfg),
		Serialize:      migrate.ClickHouseLock(pool.Config(), database),
	})
}
