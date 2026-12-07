// Package postgres implements the PostgreSQL migrator and store for the opt-in
// OpenRails network sibling schema (<schema>_network).
package postgres

import (
	"context"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/open-rails/migratekit"
	"github.com/open-rails/openrails/network"
)

//go:embed migrations/*.up.sql
var embeddedMigrations embed.FS

// MigratekitApp identifies network schema migrations in migratekit's ledger.
const MigratekitApp string = "openrails_network"

const schemaPlaceholder = "{{schema}}"

// Migrate applies the embedded network schema migrations to schema (creating
// the schema if needed). An empty schema defaults to network.DefaultSchema.
func Migrate(ctx context.Context, pool *pgxpool.Pool, schema string) error {
	if pool == nil {
		return errors.New("network/postgres: migration pool is required")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	schema, list, err := loadMigrations(schema)
	if err != nil {
		return err
	}
	m, err := migratekit.NewPostgresFromPGXPool(pool, MigratekitApp)
	if err != nil {
		return fmt.Errorf("network/postgres: create migrator: %w", err)
	}
	defer m.Close()
	if err := m.WithSchema(schema).WithImmutableMigrations().ApplyMigrations(ctx, list); err != nil {
		return fmt.Errorf("network/postgres: apply migrations in schema %q: %w", schema, err)
	}
	return nil
}

// Validate checks with reads only that schema has every network migration
// applied with its exact content. It never creates the schema or applies DDL.
func Validate(ctx context.Context, pool *pgxpool.Pool, schema string) error {
	if pool == nil {
		return errors.New("network/postgres: validation pool is required")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	schema, list, err := loadMigrations(schema)
	if err != nil {
		return err
	}
	db := stdlib.OpenDBFromPool(pool)
	defer db.Close()
	m := migratekit.NewPostgres(db, MigratekitApp).WithSchema(schema)
	if err := m.ValidateAllApplied(ctx, list); err != nil {
		return fmt.Errorf("network/postgres: schema %q requires migration: %w", schema, err)
	}
	records, err := m.AppliedRecords(ctx)
	if err != nil {
		return fmt.Errorf("network/postgres: read migration records for schema %q: %w", schema, err)
	}
	for _, mig := range list {
		rec := records[migratekit.Prefix(mig.Name)]
		if rec.Filename != mig.Name || rec.Digest != migratekit.ContentDigest(mig.Content) {
			return fmt.Errorf("network/postgres: schema %q applied %s with different content: %w", schema, mig.Name, migratekit.ErrMigrationEdited)
		}
	}
	return nil
}

func normalizeSchema(schema string) (string, string, error) {
	if schema == "" {
		schema = network.DefaultSchema
	}
	if len(schema) > 63 || strings.TrimSpace(schema) != schema || strings.ContainsRune(schema, 0) {
		return "", "", fmt.Errorf("%w: invalid PostgreSQL schema name %q", network.ErrInvalid, schema)
	}
	return schema, pgx.Identifier{schema}.Sanitize(), nil
}

func loadMigrations(schema string) (string, []migratekit.Migration, error) {
	schema, quoted, err := normalizeSchema(schema)
	if err != nil {
		return "", nil, err
	}
	sub, err := fs.Sub(embeddedMigrations, "migrations")
	if err != nil {
		return "", nil, fmt.Errorf("network/postgres: open embedded migrations: %w", err)
	}
	list, err := migratekit.LoadFromFS(sub)
	if err != nil {
		return "", nil, fmt.Errorf("network/postgres: load migrations: %w", err)
	}
	for i := range list {
		list[i].Content = strings.ReplaceAll(list[i].Content, schemaPlaceholder, quoted)
	}
	return schema, list, nil
}
