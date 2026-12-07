package engine

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/migrate"
	netpostgres "github.com/open-rails/openrails/network/postgres"
)

// Migrate creates or upgrades through pool what New does first: OpenRails'
// tables in Config.Database.Schema and its River queue's beside them. It is for operator tooling and fixtures that
// prepare a schema without running the engine.
func Migrate(ctx context.Context, pool *pgxpool.Pool, cfg billing.Config) error {
	if pool == nil {
		return fmt.Errorf("openrails: Migrate requires a Postgres pool")
	}
	schema := config.SchemaName(&cfg)
	if !validIdentifier(schema) {
		return fmt.Errorf("openrails: invalid database schema %q", schema)
	}
	riverSchema := config.RiverSchemaName(&cfg)
	if err := validRiverSchema(riverSchema); err != nil {
		return err
	}
	if err := config.ValidateNetwork(cfg.Network, cfg.Database); err != nil {
		return fmt.Errorf("openrails: %w", err)
	}
	// Migrate takes no Deps: it logs to slog.Default().
	if err := migrate.Apply(ctx, pool, migrate.Options{Schema: schema, RiverSchema: riverSchema, Logger: logx.New(nil)}); err != nil {
		return err
	}
	if cfg.Network.Enabled {
		return netpostgres.Migrate(ctx, pool, config.NetworkSchemaName(&cfg))
	}
	return nil
}
