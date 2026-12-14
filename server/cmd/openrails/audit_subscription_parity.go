package main

import (
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/subscriptionderive"
)

// newAuditSubscriptionParityCmd runs read-only shadow subscription derivation
// parity verification for one merchant:
//
//	openrails audit subscription-parity --merchant <slug-or-id> [--limit N] [--json]
func newAuditSubscriptionParityCmd() *cobra.Command {
	var (
		merchantSlug string
		limit        int
		jsonOut      bool
	)
	cmd := &cobra.Command{
		Use:          "subscription-parity",
		SilenceUsage: true,
		Short:        "Compare pure fact-derived subscription state against stored billing.subscriptions rows (read-only)",
		Args:         cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			return runAuditSubscriptionParity(c, merchantSlug, limit, jsonOut)
		},
	}
	cmd.Flags().StringVar(&merchantSlug, "merchant", "", "Merchant public name or id:<uuid> (required)")
	cmd.Flags().IntVar(&limit, "limit", 0, "Maximum number of subscriptions to evaluate (0 = all)")
	cmd.Flags().BoolVar(&jsonOut, "json", false, "Emit JSON output instead of tables")
	return cmd
}

type subscriptionParityOutput struct {
	MerchantSlug string                           `json:"merchant_slug"`
	Environment  string                           `json:"environment,omitempty"`
	Report       *subscriptionderive.ParityReport `json:"report"`
}

func runAuditSubscriptionParity(cmd *cobra.Command, merchantSlug string, limit int, jsonOut bool) error {
	trimmed := strings.TrimSpace(merchantSlug)
	if trimmed == "" {
		return fmt.Errorf("--merchant is required")
	}
	if limit < 0 {
		return fmt.Errorf("--limit must be >= 0")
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
	report, err := subscriptionderive.CheckMerchantParity(cmd.Context(), database, id.UUID(), now, limit)
	if err != nil {
		return err
	}

	out := cmd.OutOrStdout()
	if jsonOut {
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		return enc.Encode(subscriptionParityOutput{
			MerchantSlug: slug,
			Environment:  env,
			Report:       report,
		})
	}
	return renderSubscriptionParityReport(out, slug, env, report)
}

func renderSubscriptionParityReport(out io.Writer, slug, env string, rep *subscriptionderive.ParityReport) error {
	label := slug
	if label == "" {
		label = rep.MerchantID.String()
	}
	if env != "" {
		label += " (" + env + ")"
	}
	fmt.Fprintf(out, "Subscription parity check for %s at %s\n", label, rep.CheckedAt.UTC().Format(time.RFC3339))
	fmt.Fprintf(out, "Checked: %d  Matched: %d  Mismatched: %d  Invariant errors: %d\n",
		rep.Checked, rep.Matched, rep.Mismatched, rep.InvariantErrors)

	if len(rep.Categories) == 0 {
		fmt.Fprintln(out, "\nAll checked subscriptions match pure derivation.")
		return nil
	}

	cats := make([]string, 0, len(rep.Categories))
	for c := range rep.Categories {
		cats = append(cats, c)
	}
	slices.Sort(cats)

	fmt.Fprintln(out)
	w := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, "CATEGORY\tCOUNT\tSAMPLE_SUBSCRIPTIONS")
	for _, cat := range cats {
		sum := rep.Categories[cat]
		ids := make([]string, 0, len(sum.Samples))
		for _, s := range sum.Samples {
			ids = append(ids, billing.SubscriptionID(s.SubscriptionID).String())
		}
		fmt.Fprintf(w, "%s\t%d\t%s\n", sum.Category, sum.Count, strings.Join(ids, ", "))
	}
	if err := w.Flush(); err != nil {
		return err
	}

	fmt.Fprintln(out)
	sw := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
	fmt.Fprintln(sw, "CATEGORY\tSUBSCRIPTION\tRAIL\tPOLICY\tFIELD\tSTORED\tDERIVED\tDETAIL")
	for _, cat := range cats {
		sum := rep.Categories[cat]
		for _, s := range sum.Samples {
			detail := s.Detail
			if detail == "" {
				detail = "-"
			}
			fmt.Fprintf(sw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
				cat,
				billing.SubscriptionID(s.SubscriptionID).String(),
				s.Rail,
				s.Policy,
				s.Field,
				s.Stored,
				s.Derived,
				detail,
			)
		}
	}
	return sw.Flush()
}
