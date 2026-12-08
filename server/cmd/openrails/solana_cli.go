package main

import (
	"fmt"
	"log/slog"
	"strings"

	"github.com/spf13/cobra"

	"github.com/open-rails/openrails/internal/hosttools"
	"github.com/open-rails/openrails/server/internal/hostconfig"
)

func newSolanaCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "solana",
		Short: "Manage Solana recurring plans and puller rotation",
	}
	cmd.AddCommand(newSolanaSyncPullersCmd())
	return cmd
}

func newSolanaSyncPullersCmd() *cobra.Command {
	var merchant, merchantManifest string
	var dryRun bool

	cmd := &cobra.Command{
		Use:   "sync-pullers",
		Short: "Update on-chain Plan Pullers[4] whitelists via update_plan to match solana.crankers",
		Long: "Reads every active Solana subscription Plan PDA (sellable prices and plans backing non-ended " +
			"subscriptions) and submits an on-chain update_plan transaction signed by Plan.Owner whenever " +
			"its Pullers[4] whitelist differs from the deployment's effective solana.crankers list. " +
			"Existing subscriptions are preserved without disruption. Use --dry-run to inspect planned " +
			"changes without signing.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			h := hostconfig.FromContext(cmd.Context())
			if h == nil {
				return fmt.Errorf("config not loaded")
			}
			manifest, err := cliMerchantManifest(merchantManifest)
			if err != nil {
				return err
			}
			pool, vault, err := cliDeps(cmd.Context())
			if err != nil {
				return err
			}
			receipt, syncErr := hosttools.SyncSolanaPlanPullers(cmd.Context(), slog.Default(), hosttools.SolanaPullerSyncOptions{
				Config:               &h.Server.Engine,
				DeploymentConfigPins: h.Pinned,
				PGXPool:              pool,
				Vault:                vault,
				Merchant:             strings.TrimSpace(merchant),
				MerchantManifest:     manifest,
				DryRun:               dryRun,
			})
			if receipt != nil {
				if err := printJSON(cmd.OutOrStdout(), receipt); err != nil {
					return fmt.Errorf("write sync-pullers receipt: %w", err)
				}
			}
			return syncErr
		},
	}
	cmd.Flags().StringVar(&merchant, "merchant", "", "Merchant public name or id:<uuid> (omit to sync all active merchants)")
	cmd.Flags().StringVar(&merchantManifest, "merchant-manifest", "", "Host-owned merchant credential snapshot (defaults to the conventional merchant manifest)")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "Print planned on-chain Pullers[4] updates without signing or submitting transactions")
	return cmd
}
