package main

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/open-rails/openrails/internal/subscriptionlog"
)

func newSubscriptionsCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:          "subscriptions",
		SilenceUsage: true,
		Short:        "Manage and repair subscription projections",
	}
	cmd.AddCommand(newSubscriptionsReprojectCmd())
	return cmd
}

// newSubscriptionsReprojectCmd deterministically reprojects every subscription
// shadow row and managed action for one merchant from primary-truth facts:
//
//	openrails subscriptions reproject --merchant NAME [--dry-run] [--json]
func newSubscriptionsReprojectCmd() *cobra.Command {
	var (
		merchantSlug string
		dryRun       bool
		jsonOut      bool
	)
	cmd := &cobra.Command{
		Use:          "reproject",
		SilenceUsage: true,
		Short:        "Deterministically reproject subscription shadow rows and managed actions for one merchant",
		Args:         cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			return runSubscriptionsReproject(c, merchantSlug, dryRun, jsonOut)
		},
	}
	cmd.Flags().StringVar(&merchantSlug, "merchant", "", "Merchant public name or id:<uuid> (required)")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "Compute shadow and action diffs without writing")
	cmd.Flags().BoolVar(&jsonOut, "json", false, "Emit JSON output instead of text")
	return cmd
}

type subscriptionsReprojectOutput struct {
	MerchantSlug string                                    `json:"merchant_slug"`
	Environment  string                                    `json:"environment,omitempty"`
	Summary      *subscriptionlog.ReprojectMerchantSummary `json:"summary"`
}

func runSubscriptionsReproject(cmd *cobra.Command, merchantSlug string, dryRun, jsonOut bool) error {
	trimmed := strings.TrimSpace(merchantSlug)
	if trimmed == "" {
		return fmt.Errorf("--merchant is required")
	}

	database, err := openCLIDB(cmd.Context())
	if err != nil {
		return err
	}
	defer func() { _ = database.Close() }()

	id, err := resolveCLIMerchant(cmd.Context(), database, trimmed)
	if err != nil {
		return err
	}
	slug := trimmed
	env := ""
	if m, merr := database.ReadGenDirectory().GetLiveMerchant(cmd.Context(), id.UUID()); merr == nil {
		slug = m.Slug
		env = m.Environment
	}

	now := time.Now().UTC()
	summary, err := subscriptionlog.ReprojectMerchant(cmd.Context(), database, id.UUID(), now, dryRun)
	if err != nil {
		return err
	}

	out := cmd.OutOrStdout()
	if jsonOut {
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		if err := enc.Encode(subscriptionsReprojectOutput{
			MerchantSlug: slug,
			Environment:  env,
			Summary:      summary,
		}); err != nil {
			return err
		}
	} else {
		if err := renderSubscriptionsReprojectSummary(out, slug, env, summary); err != nil {
			return err
		}
	}

	if summary.InvariantErrors > 0 {
		return fmt.Errorf("subscription reprojection FAILED with %d invariant error(s) out of %d checked subscription(s)", summary.InvariantErrors, summary.Checked)
	}
	return nil
}

func renderSubscriptionsReprojectSummary(out io.Writer, slug, env string, summary *subscriptionlog.ReprojectMerchantSummary) error {
	label := slug
	if label == "" {
		label = summary.MerchantID.String()
	}
	if env != "" {
		label += " (" + env + ")"
	}
	mode := ""
	if summary.DryRun {
		mode = " (DRY RUN)"
	}
	if _, err := fmt.Fprintf(out, "Subscription reprojection%s for %s at %s\n", mode, label, summary.CheckedAt.UTC().Format(time.RFC3339)); err != nil {
		return err
	}
	_, err := fmt.Fprintf(out, "Checked: %d  Changed: %d  Actions enqueued: %d  Actions superseded: %d  Invariant errors: %d\n",
		summary.Checked, summary.Changed, summary.ActionsEnqueued, summary.ActionsSuperseded, summary.InvariantErrors)
	return err
}
