package migrate

import (
	"context"
	"fmt"
	"io/fs"
	"log/slog"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/open-rails/migratekit"
	"github.com/open-rails/openrails/internal/config"
	postgresmigrations "github.com/open-rails/openrails/internal/migrate/postgres"
	"github.com/open-rails/openrails/internal/pgsession"
	"github.com/open-rails/openrails/internal/sqlschema"

	riverpgxv5 "github.com/riverqueue/river/riverdriver/riverpgxv5"
	"github.com/riverqueue/river/rivermigrate"
)

// Options selects what Apply migrates.
type Options struct {
	// Schema holds OpenRails' tables; empty is billing.
	Schema string
	// RiverSchema holds River's tables; empty migrates no River.
	RiverSchema string
	// Chain is the migration files; nil is this build's.
	Chain fs.FS
	// Logger receives the migrations' progress and migratekit's and River's
	// warnings; required.
	Logger *slog.Logger
}

// Apply creates or upgrades OpenRails' tables in Schema and River's tables
// in RiverSchema. The pool's role owns every
// object it creates. It is idempotent: concurrent callers serialize on
// advisory locks, and a migration already applied that Chain does not carry (a
// newer build's) is left as it is.
func Apply(ctx context.Context, pool *pgxpool.Pool, opts Options) error {
	if pool == nil {
		return fmt.Errorf("missing postgres pool")
	}
	logger := opts.Logger
	if logger == nil {
		return fmt.Errorf("migrate: a logger is required")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	schema := opts.Schema
	if schema == "" {
		schema = sqlschema.Authored
	}
	chain := opts.Chain
	if chain == nil {
		chain = postgresmigrations.FS
	}
	logger.InfoContext(ctx, "running OpenRails migrations", "schema", schema)
	migrations, err := loadChain(chain, schema)
	if err != nil {
		return err
	}
	// Own sessions, so the advisory lock never waits on the host pool.
	m, err := migratekit.NewPostgresFromPGXPool(pool, config.MigratekitApp)
	if err != nil {
		return fmt.Errorf("create OpenRails migrator: %w", err)
	}
	defer m.Close()
	// Released migrations never change: an applied migration whose file
	// differs from this build's by a byte is refused (ErrMigrationEdited) from
	// the ledger alone, before anything is applied.
	m.WithSchema(schema).WithImmutableMigrations().WithWarnFunc(func(d migratekit.Discrepancy) {
		logger.WarnContext(ctx, "migratekit: "+d.OneLine(), "kind", string(d.Kind), "migration", d.File, "key", d.Key)
	})
	if err := m.ApplyMigrations(ctx, migrations); err != nil {
		return fmt.Errorf("openrails: apply migrations: %w", err)
	}
	status, err := m.Status(ctx, migrations)
	if err != nil {
		return fmt.Errorf("openrails: migration status: %w", err)
	}
	contracts, others := newerMigrations(status.Applied, migrations)
	if len(contracts) > 0 {
		logger.WarnContext(ctx, "OpenRails schema has contract migrations from a newer build: this build runs only if it no longer uses what they removed", "schema", schema, "migrations", strings.Join(contracts, ", "))
	}
	if len(others) > 0 {
		logger.InfoContext(ctx, "OpenRails schema carries migrations from a newer build", "schema", schema, "migrations", strings.Join(others, ", "))
	}
	if opts.RiverSchema != "" {
		if err := applyRiver(ctx, logger, pool, opts.RiverSchema); err != nil {
			return fmt.Errorf("openrails: River migrations in %s: %w", opts.RiverSchema, err)
		}
	}
	logger.InfoContext(ctx, "OpenRails migrations applied", "schema", schema)
	return nil
}

// loadMigrations returns this build's migrations relocated to schema.
func loadMigrations(schema string) ([]migratekit.Migration, error) {
	return loadChain(postgresmigrations.FS, schema)
}

// loadChain returns chain's migrations relocated to schema.
func loadChain(chain fs.FS, schema string) ([]migratekit.Migration, error) {
	migrations, err := migratekit.LoadFromFS(chain)
	if err != nil {
		return nil, fmt.Errorf("openrails: load migrations: %w", err)
	}
	return rewriteMigrationsSchema(migrations, schema)
}

// applyRiver migrates River's tables in schema, serialized with AuthKit and
// riverhelpers on the lock they share.
func applyRiver(ctx context.Context, logger *slog.Logger, pool *pgxpool.Pool, schema string) error {
	return locked(ctx, pool.Config(), "river-migrations:"+schema, func() error {
		if _, err := pool.Exec(ctx, "CREATE SCHEMA IF NOT EXISTS "+pgx.Identifier{schema}.Sanitize()); err != nil {
			return err
		}
		// Always the declared namespace, even public: the caller's search_path
		// must not redirect River away from the schema locked.
		migrator, err := rivermigrate.New(riverpgxv5.New(pool), &rivermigrate.Config{Schema: schema, Logger: logger})
		if err != nil {
			return fmt.Errorf("create River migrator: %w", err)
		}
		res, err := migrator.Migrate(ctx, rivermigrate.DirectionUp, nil)
		if err != nil {
			return fmt.Errorf("run River migrations: %w", err)
		}
		if err := EnsureRiverHealthIndexes(ctx, pool, schema); err != nil {
			return fmt.Errorf("create River health indexes: %w", err)
		}
		logger.InfoContext(ctx, "River migrations applied", "schema", schema, "count", len(res.Versions))
		return nil
	})
}

// EnsureRiverHealthIndexes creates the partial indexes ReadHealth uses so
// periodic completion and billing-pass lookups never scan all completed rows
// in river_job. Idempotent; safe to run on existing schemas.
func EnsureRiverHealthIndexes(ctx context.Context, pool *pgxpool.Pool, schema string) error {
	jobs := pgx.Identifier{schema, "river_job"}.Sanitize()
	if _, err := pool.Exec(ctx, `CREATE INDEX IF NOT EXISTS openrails_river_job_kind_finalized_at_idx ON `+jobs+` (kind, finalized_at DESC) INCLUDE (state) WHERE state IN ('completed', 'discarded') AND finalized_at IS NOT NULL`); err != nil {
		return err
	}
	if _, err := pool.Exec(ctx, `CREATE INDEX IF NOT EXISTS openrails_river_job_billing_pass_created_at_idx ON `+jobs+` (created_at) WHERE kind = 'openrails.billing_pass'`); err != nil {
		return err
	}
	return nil
}

// ClickHouseLock serializes the event store's migration of a ClickHouse
// database across every process migrating it with this PostgreSQL database,
// as the PostgreSQL and River migrations are: replicas starting together
// take turns. session reaches PostgreSQL directly: a transaction pooler would
// leave the lock on a server connection it hands to someone else.
func ClickHouseLock(session *pgxpool.Config, database string) func(context.Context, func() error) error {
	return func(ctx context.Context, fn func() error) error {
		return locked(ctx, session, "openrails-clickhouse-migrations:"+database, fn)
	}
}

// locked runs fn holding key's advisory lock on a session of its own, dialed
// from session, so the lock never pins a connection of the caller's pool.
func locked(ctx context.Context, session *pgxpool.Config, key string, fn func() error) error {
	conn, err := pgsession.Dial(ctx, session)
	if err != nil {
		return fmt.Errorf("connect %s lock: %w", key, err)
	}
	defer func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = conn.Close(cleanupCtx)
	}()
	if _, err := conn.Exec(ctx, "SELECT pg_advisory_lock(hashtext(current_database()), hashtext($1))", key); err != nil { //openrails:session conn is a session dialed for the lock
		return fmt.Errorf("lock %s: %w", key, err)
	}
	return fn()
}
