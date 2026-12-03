package main

import (
	"context"

	"github.com/spf13/cobra"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/db"
)

func withCLIDB(cmd *cobra.Command, run func(context.Context, *db.DB) error) error {
	ctx := cmd.Context()
	database, err := openCLIDB(ctx)
	if err != nil {
		return err
	}
	defer database.Close()
	return run(ctx, database)
}

// bindCLIRiverProducer binds an insert-only River client in the configured
// River schema: jobs a command commits wait there for the fleet.
func bindCLIRiverProducer(ctx context.Context, cfg *billing.Config, database *db.DB) error {
	return database.BindInsertOnlyRiver(ctx, config.RiverSchemaName(cfg))
}
