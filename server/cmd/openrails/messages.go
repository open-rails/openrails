package main

import (
	"fmt"
	"log/slog"
	"os"
	"time"

	"github.com/spf13/cobra"

	"github.com/open-rails/openrails/internal/hosttools"
	"github.com/open-rails/openrails/server/internal/hostconfig"
)

func newMessagesCmd() *cobra.Command {
	var merchantSlug, since, until string
	var statuses []string
	var apply bool
	cmd := &cobra.Command{Use: "messages", Short: "Manage customer messages"}
	resend := &cobra.Command{
		Use: "resend", Short: "Requeue failed, queued or stale sending messages; dry run by default",
		Args: cobra.NoArgs, SilenceUsage: true,
		RunE: func(c *cobra.Command, _ []string) error {
			from, err := time.Parse(time.RFC3339, since)
			if err != nil {
				return fmt.Errorf("--since must be RFC3339: %w", err)
			}
			to, err := time.Parse(time.RFC3339, until)
			if err != nil {
				return fmt.Errorf("--until must be RFC3339: %w", err)
			}
			cfg := hostconfig.Engine(c.Context())
			mid, err := resolveConfiguredCLIMerchant(c.Context(), cfg, merchantSlug)
			if err != nil {
				return err
			}
			pool, _, err := cliDeps(c.Context())
			if err != nil {
				return err
			}
			return hosttools.ResendMessages(c.Context(), slog.Default(), hosttools.ResendMessagesOptions{
				Config: cfg, PGXPool: pool, MerchantID: mid, Statuses: statuses,
				Since: from, Until: to, Apply: apply, Out: os.Stdout,
			})
		},
	}
	resend.Flags().StringVar(&merchantSlug, "merchant", "", "Merchant public name or id:<uuid> (required)")
	resend.Flags().StringSliceVar(&statuses, "status", []string{"failed"}, "Statuses to resend: failed,queued,sending")
	resend.Flags().StringVar(&since, "since", "", "Message creation window start, inclusive (RFC3339, required)")
	resend.Flags().StringVar(&until, "until", "", "Message creation window end, exclusive (RFC3339, required)")
	resend.Flags().BoolVar(&apply, "apply", false, "Requeue the messages (default: dry run)")
	cmd.AddCommand(resend)
	return cmd
}
