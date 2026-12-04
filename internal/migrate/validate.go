package migrate

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	riverhelpers "github.com/open-rails/helpers/river"
	"github.com/open-rails/migratekit"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/config"
	postgresmigrations "github.com/open-rails/openrails/internal/migrate/postgres"
	"github.com/open-rails/openrails/internal/sqlschema"
)

// Validate checks OpenRails' and River's ledgers and writes nothing: every
// migration of the chain is recorded, by the same file and with the content
// this build carries, byte for byte, as Apply requires. A ledger that lacks
// one or records other content is ErrMigrationsRequired.
func Validate(ctx context.Context, pool *pgxpool.Pool, opts Options) (err error) {
	if pool == nil {
		return errors.New("openrails: validating migrations needs a Postgres pool")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	schema := opts.Schema
	if schema == "" {
		schema = sqlschema.Authored
	}
	chainFS := opts.Chain
	if chainFS == nil {
		chainFS = postgresmigrations.FS
	}
	chain, err := loadChain(chainFS, schema)
	if err != nil {
		return err
	}
	sqlDB := stdlib.OpenDBFromPool(pool)
	defer func() { err = errors.Join(err, sqlDB.Close()) }()
	m := migratekit.NewPostgres(sqlDB, config.MigratekitApp).WithSchema(schema)
	if err := m.ValidateAllApplied(ctx, chain); err != nil {
		return validationError(err)
	}
	applied, err := m.AppliedRecords(ctx)
	if err != nil {
		return validationError(err)
	}
	for _, migration := range chain {
		record := applied[migratekit.Prefix(migration.Name)]
		if record.Filename != "" && record.Filename != migration.Name {
			return validationError(fmt.Errorf("schema %q has migration %q where %q is required", schema, record.Filename, migration.Name))
		}
		if record.Digest != "" && record.Digest != migratekit.ContentDigest(migration.Content) {
			return validationError(fmt.Errorf("%w: schema %q applied %s with other content", migratekit.ErrMigrationEdited, schema, migration.Name))
		}
	}
	if opts.RiverSchema != "" {
		if err := riverhelpers.ValidateMigrations(ctx, pool, riverhelpers.MigrationOptions{Schema: opts.RiverSchema, Logger: opts.Logger}); err != nil {
			return validationError(err)
		}
	}
	return nil
}

// validationError is ErrMigrationsRequired, unless err is losing PostgreSQL,
// which is no evidence of a missing migration.
func validationError(err error) error {
	var network net.Error
	var connect *pgconn.ConnectError
	var postgres *pgconn.PgError
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || errors.As(err, &network) || errors.As(err, &connect) ||
		errors.As(err, &postgres) && (strings.HasPrefix(postgres.Code, "08") || strings.HasPrefix(postgres.Code, "53") || strings.HasPrefix(postgres.Code, "57")) {
		return fmt.Errorf("openrails: validate database migrations: %w", err)
	}
	return fmt.Errorf("%w; run openrails.Migrate before application startup: %w", billing.ErrMigrationsRequired, err)
}
