package main

import (
	"fmt"
	"io"
	"log/slog"
	"strings"

	"github.com/spf13/cobra"

	"github.com/open-rails/openrails/internal/hosttools"
	"github.com/open-rails/openrails/server/internal/hostconfig"
)

// catalogApplyOptions selects the merchant; mutation intent, including any
// identity and precondition, is in the application document.
type catalogApplyOptions struct {
	merchant         string
	merchantManifest string
}

func newCatalogCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "catalog", Short: "Apply catalog documents"}
	cmd.AddCommand(newCatalogApplyCmd())
	return cmd
}

// newCatalogApplyCmd executes the same atomic batch as the merchant Client
// through trusted local operator authority, without starting an HTTP server.
func newCatalogApplyCmd() *cobra.Command {
	var opts catalogApplyOptions
	cmd := &cobra.Command{
		Use:   "apply FILE --merchant NAME",
		Short: "Apply one catalog document to an explicitly selected merchant",
		Long: "Makes the merchant's catalog the file: each object it declares matches its declaration, whole, and each " +
			"product and price key it does not declare is archived. Applying it again changes nothing. Prints the changes, " +
			"the objects that failed (the others still apply) and provider warnings. A merchant whose catalog source is the " +
			"dashboard refuses it. Starting OpenRails never applies a catalog.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runCatalogApply(cmd, strings.TrimSpace(args[0]), opts)
		},
	}
	flags := cmd.Flags()
	flags.StringVar(&opts.merchant, "merchant", "", "merchant name")
	flags.StringVar(&opts.merchantManifest, "merchant-manifest", "", "host-owned merchant credential snapshot (defaults to the conventional merchant manifest)")
	return cmd
}

func runCatalogApply(cmd *cobra.Command, file string, opts catalogApplyOptions) error {
	if file == "" {
		return fmt.Errorf("catalog file is required")
	}
	cfg := hostconfig.Engine(cmd.Context())
	manifest, err := cliMerchantManifest(opts.merchantManifest)
	if err != nil {
		return err
	}
	pool, vault, err := cliDeps(cmd.Context())
	if err != nil {
		return err
	}
	events, err := cliEventStore(cmd.Context())
	if err != nil {
		return err
	}
	receipt, err := hosttools.ApplyMerchantCatalog(cmd.Context(), slog.Default(), hosttools.CatalogApplyOptions{
		EventStore:       events,
		Config:           cfg,
		PGXPool:          pool,
		Vault:            vault,
		File:             file,
		Merchant:         opts.merchant,
		MerchantManifest: manifest,
	})
	if receipt != nil {
		if _, werr := io.WriteString(cmd.OutOrStdout(), receipt.String()); werr != nil {
			return fmt.Errorf("write catalog receipt (application committed): %w", werr)
		}
	}
	return err
}
