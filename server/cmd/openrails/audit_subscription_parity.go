package main

import (
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/google/uuid"
	"github.com/spf13/cobra"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/causalgraph"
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

// newAuditSubscriptionExplainCmd renders read-only derived shadow state and the
// causal proof tree for a single subscription:
//
//	openrails audit subscription-explain --merchant NAME --subscription SUB_ID [--json]
func newAuditSubscriptionExplainCmd() *cobra.Command {
	var (
		merchantSlug string
		subIDRaw     string
		jsonOut      bool
	)
	cmd := &cobra.Command{
		Use:          "subscription-explain",
		SilenceUsage: true,
		Short:        "Inspect pure causal derivation state and proof tree for one subscription (read-only)",
		Args:         cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			return runAuditSubscriptionExplain(c, merchantSlug, subIDRaw, jsonOut)
		},
	}
	cmd.Flags().StringVar(&merchantSlug, "merchant", "", "Merchant public name or id:<uuid> (required)")
	cmd.Flags().StringVar(&subIDRaw, "subscription", "", "Subscription ID (sub_<uuid> or <uuid>, required)")
	cmd.Flags().BoolVar(&jsonOut, "json", false, "Emit JSON output instead of text")
	return cmd
}

type subscriptionExplainOutput struct {
	MerchantSlug   string                                 `json:"merchant_slug"`
	Environment    string                                 `json:"environment,omitempty"`
	SubscriptionID string                                 `json:"subscription_id"`
	CheckedAt      time.Time                              `json:"checked_at"`
	InvariantError string                                 `json:"invariant_error,omitempty"`
	Derived        subscriptionderive.DerivedSubscription `json:"derived"`
	Explanation    causalgraph.Explanation                `json:"explanation"`
}

func parseExplainSubscriptionID(raw string) (uuid.UUID, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return uuid.Nil, fmt.Errorf("--subscription is required")
	}
	if parsed, err := billing.ParseSubscriptionID(trimmed); err == nil {
		return parsed.UUID(), nil
	}
	if u, err := uuid.Parse(trimmed); err == nil && u != uuid.Nil {
		return u, nil
	}
	return uuid.Nil, fmt.Errorf("invalid --subscription %q: expected sub_<uuid> or <uuid>", raw)
}

func runAuditSubscriptionExplain(cmd *cobra.Command, merchantSlug, subIDRaw string, jsonOut bool) error {
	trimmedMerchant := strings.TrimSpace(merchantSlug)
	if trimmedMerchant == "" {
		return fmt.Errorf("--merchant is required")
	}
	subID, err := parseExplainSubscriptionID(subIDRaw)
	if err != nil {
		return err
	}

	database, err := openCLIDB(cmd.Context())
	if err != nil {
		return err
	}
	defer func() { _ = database.Close() }()

	merchantID, err := resolveCLIMerchant(cmd.Context(), database, trimmedMerchant)
	if err != nil {
		return err
	}
	slug := trimmedMerchant
	env := ""
	if m, merr := database.ReadGenDirectory().GetLiveMerchant(cmd.Context(), merchantID.UUID()); merr == nil {
		slug = m.Slug
		env = m.Environment
	}

	now := time.Now().UTC()
	derived, exp, err := subscriptionderive.ExplainSubscription(cmd.Context(), database, merchantID.UUID(), subID, now)
	if err != nil {
		return err
	}
	invErrStr := ""
	if invErr := subscriptionderive.ValidateDerivedInvariants(derived); invErr != nil {
		invErrStr = invErr.Error()
	}

	out := cmd.OutOrStdout()
	if jsonOut {
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		return enc.Encode(subscriptionExplainOutput{
			MerchantSlug:   slug,
			Environment:    env,
			SubscriptionID: billing.SubscriptionID(subID).String(),
			CheckedAt:      now,
			InvariantError: invErrStr,
			Derived:        derived,
			Explanation:    exp,
		})
	}
	return renderSubscriptionExplain(out, slug, env, subID, now, derived, exp, invErrStr)
}

func renderSubscriptionExplain(
	out io.Writer,
	slug, env string,
	subID uuid.UUID,
	now time.Time,
	d subscriptionderive.DerivedSubscription,
	exp causalgraph.Explanation,
	invErr string,
) error {
	label := slug
	if env != "" {
		label += " (" + env + ")"
	}
	fmt.Fprintf(out, "Subscription causal explanation for %s (%s) at %s\n\n",
		billing.SubscriptionID(subID).String(), label, now.UTC().Format(time.RFC3339))

	w := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
	fmt.Fprintf(w, "Rail:\t%s\n", d.Rail)
	fmt.Fprintf(w, "Collection Policy:\t%s\n", d.CollectionPolicy)
	fmt.Fprintf(w, "Rail Subscription:\t%s\n", explainOrDash(d.RailSubscriptionID))
	fmt.Fprintf(w, "Status:\t%s\n", d.Status)
	if d.DunningState != nil {
		fmt.Fprintf(w, "Dunning State:\t%s\n", *d.DunningState)
	}
	fmt.Fprintf(w, "Cancel At Period End:\t%t\n", d.CancelAtPeriodEnd)
	fmt.Fprintf(w, "Started At:\t%s\n", explainTimePtr(d.StartedAt))
	fmt.Fprintf(w, "Current Period Start:\t%s\n", explainTimePtr(d.CurrentPeriodStartsAt))
	fmt.Fprintf(w, "Current Period End:\t%s\n", explainTimePtr(d.CurrentPeriodEndsAt))
	fmt.Fprintf(w, "Canceled At:\t%s\n", explainTimePtr(d.CanceledAt))
	fmt.Fprintf(w, "Ended At:\t%s\n", explainTimePtr(d.EndedAt))
	if d.EndReason != nil {
		fmt.Fprintf(w, "End Reason:\t%s\n", *d.EndReason)
	} else {
		fmt.Fprintf(w, "End Reason:\t-\n")
	}
	fmt.Fprintf(w, "Provider Read At:\t%s\n", explainTimePtr(d.ProviderReadAt))
	fmt.Fprintf(w, "Deletion Scheduled At:\t%s\n", explainTimePtr(d.DeletionScheduledAt))
	fmt.Fprintf(w, "Unverified Risk:\t%t\n", d.UnverifiedRisk)
	if invErr != "" {
		fmt.Fprintf(w, "Invariant Error:\t%s\n", invErr)
	} else {
		fmt.Fprintf(w, "Invariants:\tok\n")
	}
	if err := w.Flush(); err != nil {
		return err
	}

	if len(d.DesiredIntents) > 0 {
		fmt.Fprintln(out, "\nDesired Intents:")
		for _, intent := range d.DesiredIntents {
			fmt.Fprintf(out, "  - %s key=%s due=%s reason=%s\n",
				intent.Kind, intent.IdempotencyKey, explainTimePtr(intent.DueAt), explainOrDash(intent.Reason))
		}
	}

	fmt.Fprintln(out, "\nCausal Proof Tree:")
	fmt.Fprintln(out, exp.Format())
	return nil
}

func explainTimePtr(t *time.Time) string {
	if t == nil {
		return "-"
	}
	return t.UTC().Format(time.RFC3339)
}

func explainOrDash(s string) string {
	if strings.TrimSpace(s) == "" {
		return "-"
	}
	return s
}
