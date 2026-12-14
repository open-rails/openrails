package main

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/open-rails/openrails/internal/invariants"
)

// newAuditCmd runs read-only SQL invariant checks across one or every active
// merchant:
//
//	openrails audit [--merchant=<slug|id>] [--json] [--strict]
//
// Exits non-zero if any critical or high invariant fails (or any violation
// under --strict).
func newAuditCmd() *cobra.Command {
	var (
		merchantSlug string
		jsonOut      bool
		strict       bool
	)
	cmd := &cobra.Command{
		Use:          "audit",
		SilenceUsage: true,
		Short:        "Run read-only SQL billing invariant checks across one or every active merchant",
		Args:         cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			return runAudit(c, merchantSlug, jsonOut, strict)
		},
	}
	cmd.Flags().StringVar(&merchantSlug, "merchant", "", "Merchant public name or id:<uuid> (default: every active merchant)")
	cmd.Flags().BoolVar(&jsonOut, "json", false, "Emit JSON output instead of a table")
	cmd.Flags().BoolVar(&strict, "strict", false, "Exit non-zero on any invariant violation, including medium/low")
	cmd.AddCommand(newAuditSubscriptionParityCmd())
	cmd.AddCommand(newAuditSubscriptionExplainCmd())
	return cmd
}

type auditOutput struct {
	CheckedAt time.Time                   `json:"checked_at"`
	Strict    bool                        `json:"strict"`
	Merchants []invariants.MerchantReport `json:"merchants"`
	Failed    int                         `json:"failed"`
}

func runAudit(cmd *cobra.Command, merchantSlug string, jsonOut, strict bool) error {
	database, err := openCLIDB(cmd.Context())
	if err != nil {
		return err
	}
	defer func() { _ = database.Close() }()

	now := time.Now().UTC()
	auditor := invariants.NewAuditor(database)

	var reports []invariants.MerchantReport
	if trimmed := strings.TrimSpace(merchantSlug); trimmed != "" {
		id, err := resolveCLIMerchant(cmd.Context(), database, trimmed)
		if err != nil {
			return err
		}
		env := ""
		slug := trimmed
		if m, merr := database.ReadGenDirectory().GetLiveMerchant(cmd.Context(), id.UUID()); merr == nil {
			slug = m.Slug
			env = m.Environment
		}
		res, err := auditor.AuditMerchant(cmd.Context(), id.UUID(), now)
		if err != nil {
			return err
		}
		reports = []invariants.MerchantReport{{
			MerchantID:   id.UUID(),
			MerchantSlug: slug,
			Environment:  env,
			Results:      res,
		}}
	} else {
		reports, err = auditor.AuditAll(cmd.Context(), now)
		if err != nil {
			return err
		}
		if len(reports) == 0 {
			return fmt.Errorf("no active merchants on file")
		}
	}

	failed := 0
	for _, rep := range reports {
		if invariants.ShouldFail(rep.Results, strict) {
			failed++
		}
	}

	out := cmd.OutOrStdout()
	if jsonOut {
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		if err := enc.Encode(auditOutput{
			CheckedAt: now,
			Strict:    strict,
			Merchants: reports,
			Failed:    failed,
		}); err != nil {
			return err
		}
	} else {
		if err := renderAuditTable(out, reports); err != nil {
			return err
		}
	}

	if failed > 0 {
		return fmt.Errorf("invariant audit FAILED for %d of %d merchant(s)", failed, len(reports))
	}
	if !jsonOut {
		fmt.Fprintf(out, "\nInvariant audit OK across %d merchant(s).\n", len(reports))
	}
	return nil
}

func renderAuditTable(out io.Writer, reports []invariants.MerchantReport) error {
	w := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, "MERCHANT\tINVARIANT\tSEVERITY\tVIOLATIONS\tSAMPLE_IDS")
	for _, rep := range reports {
		label := rep.MerchantSlug
		if label == "" {
			label = rep.MerchantID.String()
		}
		if rep.Environment != "" {
			label += " (" + rep.Environment + ")"
		}
		for _, res := range rep.Results {
			samples := "-"
			if len(res.SampleIDs) > 0 {
				samples = strings.Join(res.SampleIDs, ", ")
			}
			fmt.Fprintf(w, "%s\t%s\t%s\t%d\t%s\n", label, res.Name, res.Severity, res.ViolationCount, samples)
		}
	}
	return w.Flush()
}
