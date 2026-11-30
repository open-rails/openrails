package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"

	"github.com/spf13/cobra"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/accessreport"
	"github.com/open-rails/openrails/internal/app"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/server/internal/hostconfig"
)

// newMerchantAccessReportCmd reads every subscription holding access from
// its provider and prints what the provider says against what OpenRails
// records; it changes nothing but its proposals.
func newMerchantAccessReportCmd() *cobra.Command {
	var slug, format, verdict string
	var last bool
	cmd := &cobra.Command{
		Use:   "access-report --merchant NAME [--format table|json] [--verdict V] [--last]",
		Short: "Read every subscription holding access from its provider and sort it by the evidence (changes nothing)",
		Long: `Reads each subscription that holds access (live, unverified, or canceled with
its end ahead) from its provider with the verifier's paced, read-only reads: an
NMI schedule and its payments, a CCBill status read, a Stripe subscription; a
Solana or OpenRails-charged one from the payments on chain or recorded. It
writes nothing to a provider and changes no subscription.

Each subscription gets a verdict: current (the provider confirms its access),
ended (the provider ended it), conflict (the provider records less, and wins),
legacy_claim (only OpenRails' record, such as an import's, holds the access) or
unread (its PSP was not read: "unknown: no provider read"). Every end, and every
access the provider's record does not cover, is a proposal a person approves or
denies in the console's Ops > Pending actions. TOTALS count the MRR the
providers confirm and the MRR they do not, and the changes the proposals make.

The report replaces the merchant's last one, which the console shows; --last
prints that one without reading again.`,
		Args: cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			format = strings.ToLower(strings.TrimSpace(format))
			if format != "table" && format != "json" {
				return fmt.Errorf("invalid --format %q: want table or json", format)
			}
			report, lines, err := runMerchantAccessReport(c.Context(), hostconfig.Engine(c.Context()), slug, billing.AccessVerdict(strings.TrimSpace(verdict)), last)
			if err != nil {
				return err
			}
			if format == "json" {
				enc := json.NewEncoder(c.OutOrStdout())
				enc.SetIndent("", "  ")
				return enc.Encode(struct {
					Report billing.AccessReport       `json:"report"`
					Lines  []billing.AccessReportLine `json:"lines"`
				}{report, lines})
			}
			return accessreport.WriteTable(c.OutOrStdout(), report, lines)
		},
	}
	cmd.Flags().StringVar(&slug, "merchant", "", "Merchant public name or id:<uuid> (required)")
	cmd.Flags().StringVar(&format, "format", "table", "Output format: table, json")
	cmd.Flags().StringVar(&verdict, "verdict", "", "Print only lines of this verdict: current, ended, conflict, legacy_claim, unread")
	cmd.Flags().BoolVar(&last, "last", false, "Print the merchant's last report instead of reading again")
	return cmd
}

func runMerchantAccessReport(ctx context.Context, cfg *billing.Config, slug string, verdict billing.AccessVerdict, last bool) (billing.AccessReport, []billing.AccessReportLine, error) {
	if cfg == nil {
		return billing.AccessReport{}, nil, fmt.Errorf("config not loaded")
	}
	pool, vault, err := cliDeps(ctx)
	if err != nil {
		return billing.AccessReport{}, nil, err
	}
	application, err := app.BootstrapWithOptions(ctx, cfg, &app.BootstrapOptions{Logger: slog.Default(), PGXPool: pool, Vault: vault})
	if err != nil {
		return billing.AccessReport{}, nil, fmt.Errorf("bootstrap application: %w", err)
	}
	defer func() { _ = application.Close(context.Background()) }()
	// The reads arm the merchant's PSPs from its credentials.
	if err := application.Runtime.EnsureMerchantsService(ctx); err != nil {
		return billing.AccessReport{}, nil, fmt.Errorf("arm merchant credentials: %w", err)
	}
	mid, err := resolveCLIMerchant(ctx, application.Runtime.DB, slug)
	if err != nil {
		return billing.AccessReport{}, nil, err
	}
	reports := application.Runtime.AccessReports()
	var report billing.AccessReport
	var lines []billing.AccessReportLine
	err = application.Runtime.DB.RunInMerchantConn(merchant.WithID(ctx, mid), func(ctx context.Context) error {
		if !last {
			if _, err := reports.Create(ctx, cliActor()); err != nil {
				return err
			}
			id, err := reports.ID(ctx)
			if err != nil {
				return err
			}
			if _, err := reports.Run(ctx, id, 0); err != nil {
				return err
			}
		}
		var err error
		if report, err = reports.Get(ctx); err != nil {
			return err
		}
		params := billing.AccessReportLineListParams{PageRequest: billing.PageRequest{Limit: 100}, Verdict: verdict}
		for {
			page, err := reports.Lines(ctx, params)
			if err != nil {
				return err
			}
			lines = append(lines, page.Items...)
			if page.Next == "" {
				return nil
			}
			params.Cursor = page.Next
		}
	})
	return report, lines, err
}
