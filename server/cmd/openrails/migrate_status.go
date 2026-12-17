package main

import (
	"encoding/json"
	"errors"
	"fmt"

	"github.com/spf13/cobra"

	"github.com/open-rails/openrails/internal/config"
	"github.com/open-rails/openrails/internal/migrate"
	"github.com/open-rails/openrails/server/internal/hostconfig"
)

var errMigrationStatusDrift = errors.New("openrails migration status is not exact")

func newMigrateStatusCmd() *cobra.Command {
	var jsonOutput bool
	cmd := &cobra.Command{
		Use:   "status",
		Short: "Check only the OpenRails PostgreSQL migration ledger",
		Long:  "Reads only the OpenRails PostgreSQL migration ledger. Reports applied and pending migrations and exits non-zero if that ledger differs from the binary's chain. AuthKit, River and ClickHouse have separate ledgers.",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg := hostconfig.Engine(cmd.Context())
			pool, err := cliPool(cmd.Context())
			if err != nil {
				return err
			}
			status, err := migrate.PostgresStatus(cmd.Context(), pool, config.SchemaName(cfg))
			if err != nil {
				return fmt.Errorf("migration status failed: %w", err)
			}
			if jsonOutput {
				if err := json.NewEncoder(cmd.OutOrStdout()).Encode(status); err != nil {
					return fmt.Errorf("encode migration status: %w", err)
				}
			} else if _, err := fmt.Fprint(cmd.OutOrStdout(), status.Report()); err != nil {
				return fmt.Errorf("write migration status: %w", err)
			}
			if len(status.Pending) > 0 || len(status.Discrepancies) > 0 {
				cmd.Root().SilenceUsage = true
				return errMigrationStatusDrift
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "emit machine-readable JSON")
	return cmd
}
