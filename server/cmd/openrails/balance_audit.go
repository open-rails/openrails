package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"text/tabwriter"

	"github.com/google/uuid"
	"github.com/spf13/cobra"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/ledger"
)

// newBalanceAuditCmd recomputes every wallet grant's remaining units and every
// customer's balance and owed from their wallet transactions:
//
//	openrails balance-audit [--merchant=<slug|id>] [--format=table|json]
//
// Exits non-zero on any drift so it can be wired to alerting.
func newBalanceAuditCmd() *cobra.Command {
	var (
		merchantSlug string
		format       string
	)
	cmd := &cobra.Command{
		Use:          "balance-audit",
		SilenceUsage: true,
		Short:        "Verify wallets and receivables: each grant's remaining amount and each wallet against its transactions, each receivable against its usage invoices, and each usage line against its postings",
		Args:         cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			return runBalanceAudit(c, merchantSlug, format)
		},
	}
	cmd.Flags().StringVar(&merchantSlug, "merchant", "", "Merchant public name or id:<uuid> (default: every merchant)")
	cmd.Flags().StringVar(&format, "format", "table", "Output format: table, json")
	return cmd
}

type balanceAuditResult struct {
	MerchantID   uuid.UUID     `json:"merchant_id"`
	MerchantSlug string        `json:"merchant_slug"`
	Report       ledger.Report `json:"report"`
	Err          string        `json:"error,omitempty"`
}

func runBalanceAudit(cmd *cobra.Command, merchantSlug, format string) error {
	database, err := openCLIDB(cmd.Context())
	if err != nil {
		return err
	}
	defer func() { _ = database.Close() }()

	targets, err := balanceAuditTargets(cmd.Context(), database, merchantSlug)
	if err != nil {
		return err
	}
	results := make([]balanceAuditResult, 0, len(targets))
	drifted := 0
	for _, target := range targets {
		res := balanceAuditResult{MerchantID: target.id.UUID(), MerchantSlug: target.slug}
		ctx := merchant.WithID(cmd.Context(), target.id)
		runErr := database.RunInMerchantConn(ctx, func(ctx context.Context) error {
			// The connection is pinned to this merchant; the explicit id is
			// the predicate that scopes the check.
			rep, err := ledger.Audit(ctx, database.Qx(ctx), target.id.UUID())
			res.Report = rep
			return err
		})
		if runErr != nil {
			res.Err = runErr.Error()
		}
		if !res.Report.OK() || res.Err != "" {
			drifted++
		}
		results = append(results, res)
	}

	return writeBalanceAudit(cmd.OutOrStdout(), format, results, drifted)
}

func writeBalanceAudit(out io.Writer, format string, results []balanceAuditResult, drifted int) error {
	if strings.EqualFold(strings.TrimSpace(format), "json") {
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		if err := enc.Encode(map[string]any{"merchants": results, "unhealthy": drifted}); err != nil {
			return err
		}
	} else {
		w := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
		fmt.Fprintln(w, "MERCHANT\tGRANTS\tWALLETS\tRECEIVABLES\tUSAGE LINES\tDETAIL")
		for _, res := range results {
			detail := res.Err
			if detail == "" {
				var parts []string
				for _, d := range res.Report.Grants {
					parts = append(parts, d.String())
				}
				for _, d := range res.Report.Wallets {
					parts = append(parts, d.String())
				}
				for _, d := range res.Report.Receivables {
					parts = append(parts, d.String())
				}
				for _, d := range res.Report.Lines {
					parts = append(parts, d.String())
				}
				detail = strings.Join(parts, "; ")
			}
			fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\n", balanceAuditLabel(res), balanceAuditVerdict(len(res.Report.Grants)), balanceAuditVerdict(len(res.Report.Wallets)),
				balanceAuditVerdict(len(res.Report.Receivables)), balanceAuditVerdict(len(res.Report.Lines)), detail)
		}
		if err := w.Flush(); err != nil {
			return err
		}
		if drifted == 0 {
			_, err := fmt.Fprintf(out, "\nBalance integrity OK across %d merchant(s).\n", len(results))
			return err
		}
	}
	if drifted > 0 {
		return fmt.Errorf("balance integrity FAILED for %d of %d merchant(s)", drifted, len(results))
	}
	return nil
}

func balanceAuditVerdict(drifts int) string {
	if drifts == 0 {
		return "ok"
	}
	return fmt.Sprintf("FAIL(%d)", drifts)
}

func balanceAuditLabel(res balanceAuditResult) string {
	if res.MerchantSlug != "" {
		return res.MerchantSlug
	}
	return res.MerchantID.String()
}

type balanceAuditTarget struct {
	id   billing.MerchantID
	slug string
}

// balanceAuditTargets resolves the merchants to audit: one when --merchant is
// given, otherwise every merchant on file (an on-demand operator sweep, not a
// routine per-record job).
func balanceAuditTargets(ctx context.Context, database *db.DB, merchantSlug string) ([]balanceAuditTarget, error) {
	if strings.TrimSpace(merchantSlug) != "" {
		id, err := resolveCLIMerchant(ctx, database, merchantSlug)
		if err != nil {
			return nil, err
		}
		return []balanceAuditTarget{{id: id, slug: strings.TrimSpace(merchantSlug)}}, nil
	}
	rows, err := database.GenDirectory().ListAuditMerchants(ctx)
	if err != nil {
		return nil, fmt.Errorf("list merchants: %w", err)
	}
	out := make([]balanceAuditTarget, 0, len(rows))
	for _, row := range rows {
		out = append(out, balanceAuditTarget{id: billing.MerchantID(row.ID), slug: row.Slug})
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("no merchants on file")
	}
	return out, nil
}
