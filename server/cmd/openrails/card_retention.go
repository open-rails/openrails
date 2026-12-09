package main

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/modules/payments"
)

func newCardRetentionCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "card-retention",
		Short: "Inspect automated vault dead-card retention candidates",
	}
	var slug, asOfRaw string
	preview := &cobra.Command{
		Use:   "preview --merchant NAME",
		Short: "Print due and blocked dead-card retention counts by class without writing anything",
		Long: "Runs the exact read-only evaluator used by the hourly openrails.card_retention sweep " +
			"for one merchant and prints due and blocked counts by class (closed, compromised, expired, " +
			"superseded) without modifying any database or vault state.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			asOf := time.Now().UTC()
			if raw := strings.TrimSpace(asOfRaw); raw != "" {
				parsed, err := time.Parse(time.RFC3339, raw)
				if err != nil {
					return fmt.Errorf("--as-of must be RFC 3339: %w", err)
				}
				asOf = parsed.UTC()
			}
			return withCLIDB(cmd, func(ctx context.Context, database *db.DB) error {
				mid, err := resolveCLIMerchant(ctx, database, slug)
				if err != nil {
					return err
				}
				report, err := payments.PreviewCardRetention(ctx, database, mid, asOf)
				if err != nil {
					return err
				}
				return printJSON(cmd.OutOrStdout(), report)
			})
		},
	}
	preview.Flags().StringVar(&slug, "merchant", "", "merchant public name or id:<uuid> (required)")
	preview.Flags().StringVar(&asOfRaw, "as-of", "", "evaluate as of this RFC 3339 UTC timestamp (default: now)")
	cmd.AddCommand(preview)
	return cmd
}
